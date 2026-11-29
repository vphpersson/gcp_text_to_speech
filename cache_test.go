package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/altshiftab/utils_go/pkg/cloud/gcp/text_to_speech"
)

func cacheEntries(t *testing.T, dir string) []string {
	t.Helper()

	var names []string
	for _, name := range dirEntries(t, dir) {
		if filepath.Ext(name) == cacheSuffix {
			names = append(names, name)
		}
	}
	return names
}

// TestChunkCache runs a text twice: the first run refused partway, the second not. The second pays only for what the
// first did not synthesize, and once its output holds everything, nothing is left in the cache.
func TestChunkCache(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	chunks := letters(6)

	first := &fakeSynthesizer{failOn: "chunk 3"}
	firstCache, err := newChunkCache(first, dir)
	if err != nil {
		t.Fatalf("new chunk cache: %v", err)
	}
	if _, err := synthesizeChunks(context.Background(), firstCache, chunks, "v", "en-US", 1, time.Minute); !errors.Is(err, errSynthesis) {
		t.Fatalf("err = %v, want %v", err, errSynthesis)
	}
	if got := len(cacheEntries(t, dir)); got != 3 {
		t.Fatalf("%d chunks cached, want the 3 synthesized before the refusal", got)
	}

	second := &fakeSynthesizer{}
	secondCache, err := newChunkCache(second, dir)
	if err != nil {
		t.Fatalf("new chunk cache: %v", err)
	}
	audio, err := synthesizeChunks(context.Background(), secondCache, chunks, "v", "en-US", 2, time.Minute)
	if err != nil {
		t.Fatalf("second run: %v", err)
	}
	if !slices.EqualFunc(audio, spoken(chunks), slices.Equal) {
		t.Errorf("audio = %q, want %q", audio, spoken(chunks))
	}

	var asked []string
	for _, request := range second.requests {
		asked = append(asked, request.Input.Text)
	}
	slices.Sort(asked)
	if !slices.Equal(asked, []string{"chunk 3", "chunk 4", "chunk 5"}) {
		t.Errorf("the second run asked for %q, want only what the first did not synthesize", asked)
	}

	if err := secondCache.forget(); err != nil {
		t.Fatalf("forget: %v", err)
	}
	if names := dirEntries(t, dir); len(names) != 0 {
		t.Errorf("the cache holds %q after forget", names)
	}
}

func TestChunkCache_Key(t *testing.T) {
	t.Parallel()

	request := func(text string, voice string) *text_to_speech.SynthesizeSpeechRequest {
		return &text_to_speech.SynthesizeSpeechRequest{
			Input:       &text_to_speech.SynthesisInput{Text: text},
			Voice:       &text_to_speech.VoiceSelectionParams{LanguageCode: "en-US", Name: voice},
			AudioConfig: &text_to_speech.AudioConfig{AudioEncoding: text_to_speech.AudioEncodingMp3},
		}
	}

	testCases := []struct {
		name    string
		other   *text_to_speech.SynthesizeSpeechRequest
		wantHit bool
	}{
		{name: "the same request", other: request("Hello.", "voice-a"), wantHit: true},
		{name: "another voice", other: request("Hello.", "voice-b"), wantHit: false},
		{name: "another text", other: request("Hello!", "voice-a"), wantHit: false},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			client := &fakeSynthesizer{}
			cache, err := newChunkCache(client, t.TempDir())
			if err != nil {
				t.Fatalf("new chunk cache: %v", err)
			}
			if _, err := cache.SynthesizeSpeech(context.Background(), request("Hello.", "voice-a")); err != nil {
				t.Fatalf("first: %v", err)
			}
			if _, err := cache.SynthesizeSpeech(context.Background(), testCase.other); err != nil {
				t.Fatalf("second: %v", err)
			}

			if hit := len(client.requests) == 1; hit != testCase.wantHit {
				t.Errorf("%d requests made, want a hit: %v", len(client.requests), testCase.wantHit)
			}
		})
	}
}

func TestChunkCache_Unwritable(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory all the same")
	}

	dir := t.TempDir()
	client := &fakeSynthesizer{}
	cache, err := newChunkCache(client, dir)
	if err != nil {
		t.Fatalf("new chunk cache: %v", err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	// A cache that cannot be written costs only a request; the audio comes back all the same.
	audio, err := synthesizeChunks(context.Background(), cache, letters(2), "v", "en-US", 1, time.Minute)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !slices.EqualFunc(audio, spoken(letters(2)), slices.Equal) {
		t.Errorf("audio = %q", audio)
	}
}

func TestNewChunkCache_Invalid(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name  string
		inner speechSynthesizer
		dir   string
	}{
		{name: "no synthesizer", inner: nil, dir: t.TempDir()},
		{name: "no directory", inner: &fakeSynthesizer{}, dir: ""},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			if _, err := newChunkCache(testCase.inner, testCase.dir); err == nil {
				t.Error("expected an error")
			}
		})
	}
}

func TestPruneCache(t *testing.T) {
	t.Parallel()

	now := time.Now()
	old := now.Add(-2 * cacheMaxAge)

	testCases := []struct {
		name     string
		file     string
		modTime  time.Time
		wantKept bool
	}{
		{name: "an old entry", file: "a" + cacheSuffix, modTime: old, wantKept: false},
		{name: "a recent entry", file: "b" + cacheSuffix, modTime: now, wantKept: true},
		{name: "an old temporary file", file: ".c.tmp", modTime: old, wantKept: false},
		{name: "an old file of another kind", file: "notes.txt", modTime: old, wantKept: true},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			path := filepath.Join(dir, testCase.file)
			writeFile(t, path, "audio")
			if err := os.Chtimes(path, testCase.modTime, testCase.modTime); err != nil {
				t.Fatalf("chtimes: %v", err)
			}

			if err := pruneCache(dir, cacheMaxAge, now); err != nil {
				t.Fatalf("prune: %v", err)
			}
			if _, err := os.Stat(path); (err == nil) != testCase.wantKept {
				t.Errorf("kept = %v, want %v", err == nil, testCase.wantKept)
			}
		})
	}

	if err := pruneCache(filepath.Join(t.TempDir(), "missing"), cacheMaxAge, now); err != nil {
		t.Errorf("a cache directory not made yet: %v", err)
	}
}

// TestChunkCache_UntrustedEntries checks that an entry that cannot be trusted (left short by a crash, emptied,
// damaged, or written before entries carried a checksum) is synthesized again rather than served.
func TestChunkCache_UntrustedEntries(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name  string
		spoil func(entry []byte) []byte
	}{
		{name: "cut short", spoil: func(entry []byte) []byte { return entry[:len(entry)/2] }},
		{name: "empty", spoil: func([]byte) []byte { return nil }},
		{name: "damaged", spoil: func(entry []byte) []byte { entry[0] ^= 0xff; return entry }},
		{name: "without a checksum", spoil: func([]byte) []byte { return []byte("<chunk 0>") }},
		{name: "a checksum of no audio", spoil: func([]byte) []byte { sum := sha256.Sum256(nil); return sum[:] }},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			first, err := newChunkCache(&fakeSynthesizer{}, dir)
			if err != nil {
				t.Fatalf("new chunk cache: %v", err)
			}
			if _, err := synthesizeChunks(context.Background(), first, letters(1), "v", "en-US", 1, time.Minute); err != nil {
				t.Fatalf("first run: %v", err)
			}
			names := cacheEntries(t, dir)
			if len(names) != 1 {
				t.Fatalf("%d entries, want 1", len(names))
			}
			path := filepath.Join(dir, names[0])
			entry, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			if err := os.WriteFile(path, testCase.spoil(entry), 0o600); err != nil {
				t.Fatalf("write: %v", err)
			}

			client := &fakeSynthesizer{}
			second, err := newChunkCache(client, dir)
			if err != nil {
				t.Fatalf("new chunk cache: %v", err)
			}
			audio, err := synthesizeChunks(context.Background(), second, letters(1), "v", "en-US", 1, time.Minute)
			if err != nil {
				t.Fatalf("second run: %v", err)
			}
			if !slices.EqualFunc(audio, spoken(letters(1)), slices.Equal) {
				t.Errorf("audio = %q, want %q", audio, spoken(letters(1)))
			}
			if len(client.requests) != 1 {
				t.Errorf("%d requests made, want the entry synthesized again", len(client.requests))
			}
		})
	}
}

// TestChunkCache_ForgetsOnlyItsOwn checks that forget leaves the entries of other runs, such as one that failed and is
// yet to be run again.
func TestChunkCache_ForgetsOnlyItsOwn(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	failed, err := newChunkCache(&fakeSynthesizer{failOn: "other 1"}, dir)
	if err != nil {
		t.Fatalf("new chunk cache: %v", err)
	}
	if _, err := synthesizeChunks(context.Background(), failed, []string{"other 0", "other 1"}, "v", "en-US", 1, time.Minute); err == nil {
		t.Fatal("expected the other run to fail")
	}
	others := cacheEntries(t, dir)
	if len(others) != 1 {
		t.Fatalf("%d entries from the other run, want 1", len(others))
	}

	cache, err := newChunkCache(&fakeSynthesizer{}, dir)
	if err != nil {
		t.Fatalf("new chunk cache: %v", err)
	}
	if _, err := synthesizeChunks(context.Background(), cache, letters(3), "v", "en-US", 2, time.Minute); err != nil {
		t.Fatalf("run: %v", err)
	}
	if err := cache.forget(); err != nil {
		t.Fatalf("forget: %v", err)
	}

	if got := cacheEntries(t, dir); !slices.Equal(got, others) {
		t.Errorf("the cache holds %q, want only the other run's %q", got, others)
	}
}
