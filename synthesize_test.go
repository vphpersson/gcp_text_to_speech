package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/altshiftab/utils_go/pkg/cloud/gcp/text_to_speech"
	altshiftErrors "github.com/altshiftab/utils_go/pkg/errors"
	"github.com/altshiftab/utils_go/pkg/errors/types/empty_error"
	"github.com/altshiftab/utils_go/pkg/errors/types/nil_error"
	"github.com/altshiftab/utils_go/pkg/http/types/fetch_config"
)

var errSynthesis = errors.New("synthesis refused")

// fakeSynthesizer speaks a chunk as "<chunk>", so that the audio says which chunk it is of, and records the requests
// it is given and how many it was given at once.
type fakeSynthesizer struct {
	mu          sync.Mutex
	inFlight    int
	maxInFlight int
	requests    []*text_to_speech.SynthesizeSpeechRequest
	// completed are the chunks synthesized, in the order they finished.
	completed []string

	// delay holds each call open, so that calls made at once overlap.
	delay time.Duration
	// failOn is a chunk refused.
	failOn string
	// failWhenInFlight holds the refusal back until that many requests are in flight.
	failWhenInFlight int
	// silent gives no audio.
	silent bool
	// onCall is called at the start of each call.
	onCall func()
}

func (f *fakeSynthesizer) SynthesizeSpeech(
	ctx context.Context,
	request *text_to_speech.SynthesizeSpeechRequest,
	_ ...fetch_config.Option,
) ([]byte, error) {
	// As the real client does: a cancelled request is never sent.
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	f.mu.Lock()
	f.inFlight++
	f.maxInFlight = max(f.maxInFlight, f.inFlight)
	f.requests = append(f.requests, request)
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.inFlight--
		f.mu.Unlock()
	}()

	if f.onCall != nil {
		f.onCall()
	}

	text := request.Input.Text
	if text == f.failOn {
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			f.mu.Lock()
			inFlight := f.inFlight
			f.mu.Unlock()
			if inFlight >= f.failWhenInFlight {
				break
			}
		}
		return nil, errSynthesis
	}
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if f.silent {
		return nil, nil
	}

	f.mu.Lock()
	f.completed = append(f.completed, text)
	f.mu.Unlock()
	return []byte("<" + text + ">"), nil
}

func letters(n int) []string {
	chunks := make([]string, n)
	for i := range chunks {
		chunks[i] = fmt.Sprintf("chunk %d", i)
	}
	return chunks
}

func spoken(chunks []string) [][]byte {
	audio := make([][]byte, len(chunks))
	for i, chunk := range chunks {
		audio[i] = []byte("<" + chunk + ">")
	}
	return audio
}

func TestSynthesizeChunks(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name        string
		chunks      []string
		concurrency int
		client      *fakeSynthesizer
		expected    [][]byte
		// wantIs is the sentinel the error must wrap; wantEmpty asks for an empty error.
		wantIs    error
		wantEmpty bool
	}{
		{name: "no chunks", chunks: nil, concurrency: 2, client: &fakeSynthesizer{}, expected: nil},
		{name: "one chunk", chunks: []string{"Hello."}, concurrency: 2, client: &fakeSynthesizer{}, expected: spoken([]string{"Hello."})},
		{
			name:        "many chunks, in order",
			chunks:      letters(12),
			concurrency: 3,
			client:      &fakeSynthesizer{delay: 5 * time.Millisecond},
			expected:    spoken(letters(12)),
		},
		{
			name:        "a chunk refused",
			chunks:      letters(6),
			concurrency: 2,
			client:      &fakeSynthesizer{failOn: "chunk 3"},
			wantIs:      errSynthesis,
		},
		{name: "a chunk without audio", chunks: letters(2), concurrency: 1, client: &fakeSynthesizer{silent: true}, wantEmpty: true},
		{name: "no concurrency", chunks: letters(2), concurrency: 0, client: &fakeSynthesizer{}, wantIs: altshiftErrors.ErrValidationError},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			var got [][]byte
			var err error
			synctest.Test(t, func(*testing.T) {
				got, err = synthesizeChunks(context.Background(), testCase.client, testCase.chunks, "en-US-Chirp3-HD-Orus", "en-US", testCase.concurrency, time.Minute)
			})
			switch {
			case testCase.wantEmpty:
				if _, ok := errors.AsType[*empty_error.Error](err); !ok {
					t.Fatalf("err = %v, want an empty error", err)
				}
			case testCase.wantIs != nil:
				if !errors.Is(err, testCase.wantIs) {
					t.Fatalf("err = %v, want %v", err, testCase.wantIs)
				}
			case err != nil:
				t.Fatalf("unexpected error: %v", err)
			}
			if !slices.EqualFunc(got, testCase.expected, slices.Equal) {
				t.Errorf("audio = %q, want %q", got, testCase.expected)
			}

			if testCase.concurrency > 0 && testCase.client.maxInFlight > testCase.concurrency {
				t.Errorf("%d requests at once, more than the concurrency of %d", testCase.client.maxInFlight, testCase.concurrency)
			}
		})
	}
}

func TestSynthesizeChunks_Request(t *testing.T) {
	t.Parallel()

	client := &fakeSynthesizer{}
	if _, err := synthesizeChunks(context.Background(), client, []string{"Hello."}, "sv-SE-Chirp3-HD-Achird", "sv-SE", 1, time.Minute); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(client.requests) != 1 {
		t.Fatalf("%d requests, want 1", len(client.requests))
	}
	request := client.requests[0]
	if request.Input.Text != "Hello." ||
		request.Voice.Name != "sv-SE-Chirp3-HD-Achird" ||
		request.Voice.LanguageCode != "sv-SE" ||
		request.AudioConfig.AudioEncoding != text_to_speech.AudioEncodingMp3 {
		t.Errorf("request = %+v %+v %+v", request.Input, request.Voice, request.AudioConfig)
	}
}

func TestSynthesizeChunks_InvalidArguments(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name         string
		client       speechSynthesizer
		voice        string
		languageCode string
	}{
		{name: "no client", client: nil, voice: "v", languageCode: "en-US"},
		{name: "no voice", client: &fakeSynthesizer{}, voice: "", languageCode: "en-US"},
		{name: "no language code", client: &fakeSynthesizer{}, voice: "v", languageCode: ""},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			_, err := synthesizeChunks(context.Background(), testCase.client, []string{"Hello."}, testCase.voice, testCase.languageCode, 1, time.Minute)
			_, isNil := errors.AsType[*nil_error.Error](err)
			_, isEmpty := errors.AsType[*empty_error.Error](err)
			if !isNil && !isEmpty {
				t.Errorf("err = %v, want a nil or empty error", err)
			}
		})
	}
}

func TestSynthesizeChunks_Cancelled(t *testing.T) {
	t.Parallel()

	t.Run("before it starts", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		client := &fakeSynthesizer{}
		if _, err := synthesizeChunks(ctx, client, letters(3), "v", "en-US", 1, time.Minute); !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want context.Canceled", err)
		}
		if len(client.requests) != 0 {
			t.Errorf("%d requests made", len(client.requests))
		}
	})

	// Cancelled while the chunks are being started, by the first one, which itself succeeds: the chunks never started
	// fail nothing that Wait reports, and must not pass for synthesized.
	t.Run("while it runs", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var once sync.Once
		client := &fakeSynthesizer{onCall: func() { once.Do(cancel) }}

		audio, err := synthesizeChunks(ctx, client, letters(5), "v", "en-US", 1, time.Minute)
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want context.Canceled", err)
		}
		if audio != nil {
			t.Errorf("audio = %q, want none", audio)
		}
	})
}

func TestSynthesizeChunks_ChunkTimeout(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name         string
		chunkTimeout time.Duration
		wantIs       error
	}{
		{name: "a chunk taking longer", chunkTimeout: time.Minute, wantIs: context.DeadlineExceeded},
		{name: "no timeout", chunkTimeout: 0, wantIs: altshiftErrors.ErrValidationError},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				client := &fakeSynthesizer{delay: time.Hour}
				start := time.Now()
				_, err := synthesizeChunks(context.Background(), client, letters(2), "v", "en-US", 2, testCase.chunkTimeout)
				if !errors.Is(err, testCase.wantIs) {
					t.Errorf("err = %v, want %v", err, testCase.wantIs)
				}
				if elapsed := time.Since(start); elapsed > time.Minute {
					t.Errorf("took %s", elapsed)
				}
			})
		})
	}
}

// TestSynthesizeChunks_FailureCancelsTheRest checks that a chunk refused cancels the chunks in flight beside it and
// starts no more. It runs in a synctest bubble, so the requests' delays take no real time and their order is settled.
func TestSynthesizeChunks_FailureCancelsTheRest(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		// Chunk 1 is refused once chunks 0 and 2 are in flight beside it; they would take a minute.
		client := &fakeSynthesizer{failOn: "chunk 1", failWhenInFlight: 3, delay: time.Minute}
		start := time.Now()
		_, err := synthesizeChunks(context.Background(), client, letters(10), "v", "en-US", 3, time.Hour)
		if !errors.Is(err, errSynthesis) {
			t.Fatalf("err = %v, want %v", err, errSynthesis)
		}

		client.mu.Lock()
		defer client.mu.Unlock()
		if len(client.completed) != 0 {
			t.Errorf("completed %q, want the chunks in flight cancelled", client.completed)
		}
		if len(client.requests) != 3 {
			t.Errorf("%d requests made, want the 3 started before the refusal", len(client.requests))
		}
		if elapsed := time.Since(start); elapsed >= time.Minute {
			t.Errorf("took %s: the chunks in flight were waited for", elapsed)
		}
	})
}
