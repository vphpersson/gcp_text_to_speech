package main

import (
	"context"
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
