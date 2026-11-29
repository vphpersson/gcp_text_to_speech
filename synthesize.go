package main

import (
	"context"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/altshiftab/utils_go/pkg/cloud/gcp/text_to_speech"
	altshiftErrors "github.com/altshiftab/utils_go/pkg/errors"
	"github.com/altshiftab/utils_go/pkg/errors/types/empty_error"
	"github.com/altshiftab/utils_go/pkg/errors/types/nil_error"
	"github.com/altshiftab/utils_go/pkg/http/types/fetch_config"
	"golang.org/x/sync/errgroup"
)

type speechSynthesizer interface {
	SynthesizeSpeech(ctx context.Context, request *text_to_speech.SynthesizeSpeechRequest, options ...fetch_config.Option) ([]byte, error)
}

// synthesizeChunks synthesizes each chunk as MP3, at most concurrency at a time, and returns their audio in the chunks'
// order. Any chunk failing fails them all, the audio of the others being of no use without it. A chunk has
// chunkTimeout for all its attempts together.
func synthesizeChunks(
	ctx context.Context,
	client speechSynthesizer,
	chunks []string,
	voice string,
	languageCode string,
	concurrency int,
	chunkTimeout time.Duration,
) ([][]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if client == nil {
		return nil, altshiftErrors.NewWithTrace(nil_error.New("client"))
	}
	if voice == "" {
		return nil, altshiftErrors.NewWithTrace(empty_error.New("voice"))
	}
	if languageCode == "" {
		return nil, altshiftErrors.NewWithTrace(empty_error.New("language code"))
	}
	if concurrency < 1 {
		return nil, altshiftErrors.NewWithTrace(
			fmt.Errorf("%w: the concurrency is %d, and must be at least 1", altshiftErrors.ErrValidationError, concurrency),
		)
	}

	if chunkTimeout <= 0 {
		return nil, altshiftErrors.NewWithTrace(
			fmt.Errorf("%w: the chunk timeout is %s, and must be positive", altshiftErrors.ErrValidationError, chunkTimeout),
		)
	}

	if len(chunks) == 0 {
		return nil, nil
	}

	audio := make([][]byte, len(chunks))

	// After a failure no chunk more is started, but those in flight are let finish rather than cancelled: Google bills
	// them either way, and a cache keeps them for the run that follows.
	var failed atomic.Bool
	var errGroup errgroup.Group
	errGroup.SetLimit(concurrency)

	for i, chunk := range chunks {
		if failed.Load() || ctx.Err() != nil {
			break
		}

		errGroup.Go(
			func() error {
				// Started after a failure, when Go was waiting for a free slot.
				if failed.Load() {
					return nil
				}

				request := &text_to_speech.SynthesizeSpeechRequest{
					Input:       &text_to_speech.SynthesisInput{Text: chunk},
					Voice:       &text_to_speech.VoiceSelectionParams{LanguageCode: languageCode, Name: voice},
					AudioConfig: &text_to_speech.AudioConfig{AudioEncoding: text_to_speech.AudioEncodingMp3},
				}

				chunkCtx, cancel := context.WithTimeout(ctx, chunkTimeout)
				defer cancel()

				content, err := client.SynthesizeSpeech(chunkCtx, request)
				if err != nil {
					failed.Store(true)
					return altshiftErrors.New(
						fmt.Errorf("text to speech synthesize speech: %w", err),
						i+1, chunk, languageCode, voice,
					)
				}
				if len(content) == 0 {
					failed.Store(true)
					return altshiftErrors.NewWithTrace(empty_error.New("audio content"), i+1, chunk)
				}

				audio[i] = content

				slog.InfoContext(ctx, fmt.Sprintf("Synthesized chunk %d of %d.", i+1, len(chunks)))

				return nil
			},
		)
	}

	if err := errGroup.Wait(); err != nil {
		return nil, fmt.Errorf("err group wait: %w", err)
	}

	// A cancellation that stopped the loop before every chunk was started fails none of those started, so Wait does
	// not report it.
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	return audio, nil
}
