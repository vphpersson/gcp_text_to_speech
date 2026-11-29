package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/altshiftab/utils_go/pkg/cloud/gcp/text_to_speech"
	altshiftErrors "github.com/altshiftab/utils_go/pkg/errors"
	"github.com/altshiftab/utils_go/pkg/errors/types/empty_error"
	"github.com/altshiftab/utils_go/pkg/errors/types/nil_error"
	"github.com/altshiftab/utils_go/pkg/http/types/fetch_config"
)

const (
	// cacheMaxAge is how long the audio of a run that never finished is kept for one that might.
	cacheMaxAge = 30 * 24 * time.Hour
	// cacheSuffix names the files of the cache.
	cacheSuffix = ".audio"
)

// chunkCache keeps the audio of each chunk synthesized, by the request it answers, so that a run that fails partway
// does not pay again, when run again, for what it synthesized: Google bills a chunk whether or not the run it is part
// of ends well. A run's entries are removed once its output holds them.
type chunkCache struct {
	inner speechSynthesizer
	dir   string

	mu sync.Mutex
	// used are the entries this run read or wrote.
	used map[string]struct{}
}

// defaultCacheDir is the cache's directory under the user's cache directory ($XDG_CACHE_HOME, or ~/.cache).
func defaultCacheDir() (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return "", altshiftErrors.NewWithTrace(fmt.Errorf("os user cache dir: %w", err))
	}
	return filepath.Join(base, "gcp_text_to_speech"), nil
}

func newChunkCache(inner speechSynthesizer, dir string) (*chunkCache, error) {
	if inner == nil {
		return nil, altshiftErrors.NewWithTrace(nil_error.New("synthesizer"))
	}
	if dir == "" {
		return nil, altshiftErrors.NewWithTrace(empty_error.New("cache directory"))
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, altshiftErrors.NewWithTrace(fmt.Errorf("os mkdir all: %w", err), dir)
	}

	return &chunkCache{inner: inner, dir: dir, used: make(map[string]struct{})}, nil
}

// entryPath is where the audio answering request is kept: named by a hash of the whole request, text, voice and audio
// config alike, so that nothing but the same request is answered from it.
func (cache *chunkCache) entryPath(request *text_to_speech.SynthesizeSpeechRequest) (string, error) {
	data, err := json.Marshal(request)
	if err != nil {
		return "", altshiftErrors.NewWithTrace(fmt.Errorf("json marshal (request): %w", err))
	}
	sum := sha256.Sum256(data)
	return filepath.Join(cache.dir, hex.EncodeToString(sum[:])+cacheSuffix), nil
}

func (cache *chunkCache) remember(path string) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	cache.used[path] = struct{}{}
}

// store writes the audio, followed by its sha256, through a temporary file synced and renamed into place, so that a
// run reading the entry never reads part of it, and one left short by a crash is known for what it is.
func (cache *chunkCache) store(path string, audio []byte) error {
	file, err := os.CreateTemp(cache.dir, ".*.tmp")
	if err != nil {
		return altshiftErrors.NewWithTrace(fmt.Errorf("os create temp: %w", err), cache.dir)
	}
	temporaryPath := file.Name()

	remove := func() error {
		if err := os.Remove(temporaryPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return altshiftErrors.NewWithTrace(fmt.Errorf("os remove: %w", err), temporaryPath)
		}
		return nil
	}

	sum := sha256.Sum256(audio)
	_, writeErr := file.Write(append(slices.Clip(audio), sum[:]...))
	syncErr := file.Sync()
	closeErr := file.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return errors.Join(altshiftErrors.NewWithTrace(fmt.Errorf("file write: %w", err), temporaryPath), remove())
	}

	if err := os.Rename(temporaryPath, path); err != nil {
		return errors.Join(altshiftErrors.NewWithTrace(fmt.Errorf("os rename: %w", err), temporaryPath, path), remove())
	}

	return nil
}

// load returns the audio an entry holds, or false when it holds none that can be trusted: missing, empty, or not
// ending in the sha256 of what comes before.
func load(path string) ([]byte, bool, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, altshiftErrors.NewWithTrace(fmt.Errorf("os read file: %w", err), path)
	}

	if len(data) <= sha256.Size {
		return nil, false, nil
	}
	audio, sum := data[:len(data)-sha256.Size], data[len(data)-sha256.Size:]
	if want := sha256.Sum256(audio); string(sum) != string(want[:]) {
		return nil, false, nil
	}

	return audio, true, nil
}

// SynthesizeSpeech answers a request from the cache when it can, and otherwise asks the synthesizer and keeps its
// answer. A cache that cannot be read or written costs only a request.
func (cache *chunkCache) SynthesizeSpeech(
	ctx context.Context,
	request *text_to_speech.SynthesizeSpeechRequest,
	options ...fetch_config.Option,
) ([]byte, error) {
	path, err := cache.entryPath(request)
	if err != nil {
		return nil, fmt.Errorf("entry path: %w", err)
	}

	audio, ok, err := load(path)
	if err != nil {
		slog.WarnContext(ctx, fmt.Sprintf("Could not read the cached audio: %v", err))
	}
	if ok {
		cache.remember(path)
		return audio, nil
	}

	audio, err = cache.inner.SynthesizeSpeech(ctx, request, options...)
	if err != nil {
		return nil, err
	}

	if len(audio) > 0 {
		if err := cache.store(path, audio); err != nil {
			slog.WarnContext(ctx, fmt.Sprintf("Could not cache the audio of a chunk: %v", err))
		} else {
			cache.remember(path)
		}
	}

	return audio, nil
}

// forget removes the entries this run read or wrote, which its output now holds.
func (cache *chunkCache) forget() error {
	cache.mu.Lock()
	defer cache.mu.Unlock()

	var errs []error
	for path := range cache.used {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, altshiftErrors.NewWithTrace(fmt.Errorf("os remove: %w", err), path))
		}
	}
	clear(cache.used)

	return errors.Join(errs...)
}

// pruneCache removes the entries in dir, and temporary files left beside them, older than maxAge: what runs that never
// finished left behind.
func pruneCache(dir string, maxAge time.Duration, now time.Time) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return altshiftErrors.NewWithTrace(fmt.Errorf("os read dir: %w", err), dir)
	}

	var errs []error
	for _, entry := range entries {
		name := entry.Name()
		if !entry.Type().IsRegular() || (!strings.HasSuffix(name, cacheSuffix) && !strings.HasSuffix(name, ".tmp")) {
			continue
		}

		info, err := entry.Info()
		if err != nil {
			continue
		}
		if now.Sub(info.ModTime()) <= maxAge {
			continue
		}

		path := filepath.Join(dir, name)
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, altshiftErrors.NewWithTrace(fmt.Errorf("os remove: %w", err), path))
		}
	}

	return errors.Join(errs...)
}
