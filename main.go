package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"time"
	"unicode/utf8"

	argument_parser "github.com/altshiftab/utils_go/pkg/cli/argument_parser"
	"github.com/altshiftab/utils_go/pkg/cli/argument_parser/option"
	altshiftGcp "github.com/altshiftab/utils_go/pkg/cloud/gcp"
	"github.com/altshiftab/utils_go/pkg/cloud/gcp/text_to_speech"
	"github.com/altshiftab/utils_go/pkg/cloud/gcp/text_to_speech/text_to_speech_config"
	"github.com/altshiftab/utils_go/pkg/cloud/google_api"
	altshiftErrors "github.com/altshiftab/utils_go/pkg/errors"
	"github.com/altshiftab/utils_go/pkg/errors/types/empty_error"
	"github.com/altshiftab/utils_go/pkg/http/types/fetch_config"
	"github.com/altshiftab/utils_go/pkg/http/types/fetch_config/retry_config"
	"github.com/altshiftab/utils_go/pkg/log/error_logger"
	"github.com/altshiftab/utils_go/pkg/oauth2/types/transport"
)

const (
	defaultVoice        = "en-US-Chirp3-HD-Orus"
	defaultLanguageCode = "en-US"
	defaultConcurrency  = 8

	// requestTimeout bounds one attempt at a request; a full chunk takes Chirp 3 HD a while to speak.
	requestTimeout = 5 * time.Minute
)

// prepare settles the path to write the audio to and reads the text into chunks, so that nothing is synthesized, and
// paid for, by a run that could not finish.
func prepare(textFile *os.File, outPath string) (string, []string, error) {
	path, err := outputPath(textFile, outPath)
	if err != nil {
		return "", nil, fmt.Errorf("output path: %w", err)
	}

	textBytes, err := io.ReadAll(textFile)
	if err != nil {
		return "", nil, altshiftErrors.NewWithTrace(fmt.Errorf("io read all: %w", err))
	}
	if !utf8.Valid(textBytes) {
		return "", nil, altshiftErrors.NewWithTrace(
			fmt.Errorf("%w: the text is not utf-8", altshiftErrors.ErrValidationError),
		)
	}

	chunks := chunkText(string(textBytes), maxChunkBytes, maxSentenceBytes)
	if len(chunks) == 0 {
		return "", nil, altshiftErrors.NewWithTrace(empty_error.New("text"))
	}

	return path, chunks, nil
}

// synthesize synthesizes the chunks and writes their audio, in order, to path.
func synthesize(
	ctx context.Context,
	client speechSynthesizer,
	chunks []string,
	path string,
	voice string,
	languageCode string,
	concurrency int,
) error {
	audio, err := synthesizeChunks(ctx, client, chunks, voice, languageCode, concurrency)
	if err != nil {
		return fmt.Errorf("synthesize chunks: %w", err)
	}

	if err := writeAudio(path, audio); err != nil {
		return fmt.Errorf("write audio: %w", err)
	}

	return nil
}

// newClient makes a Text-to-Speech client on the application default credentials. A request refused for exceeding
// the per-minute quota, or failing on Google's side, is tried again after a while, rather than failing the run.
func newClient(ctx context.Context) (*text_to_speech.Client, error) {
	source, err := altshiftGcp.NewClient().FindDefaultCredentials(ctx, []string{text_to_speech.Scope})
	if err != nil {
		return nil, fmt.Errorf("find default credentials: %w", err)
	}

	// A credential that cannot be refreshed (a lapsed reauthentication, say) fails every request alike, and the
	// transport reports that as the network failing, which is retried: try it once, before anything is sent.
	if _, err := source.Token(); err != nil {
		return nil, fmt.Errorf("token: %w", err)
	}

	return text_to_speech.NewClient(
		text_to_speech_config.WithFetchOptions(
			fetch_config.WithHttpClient(&http.Client{Transport: &transport.Transport{Source: source}, Timeout: requestTimeout}),
			fetch_config.WithRetryConfig(
				retry_config.New(
					retry_config.WithCount(6),
					retry_config.WithBaseDelay(2*time.Second),
					retry_config.WithMaximumWaitTime(90*time.Second),
					retry_config.WithResponseChecker(google_api.RetryResponseChecker),
				),
			),
		),
	), nil
}

func main() {
	logger := error_logger.New(slog.NewJSONHandler(os.Stderr, nil))
	slog.SetDefault(logger.Logger)

	var textFile os.File
	var outPath string
	var voice string
	var languageCode string
	var concurrency int

	argumentParser := argument_parser.Parser{
		Options: []option.Option{
			option.NewFileOption(
				't',
				"text",
				"The path of a file of text.",
				true,
				&textFile,
			),
			option.WithMetavar(
				option.NewStringOption(
					'o',
					"out",
					"The path of the MP3 file to write, which is replaced only once all of the text is synthesized.",
					true,
					&outPath,
				),
				"FILE",
			),
			option.WithDefault(
				option.NewStringOption('v', "voice", "The voice to use.", false, &voice),
				defaultVoice,
			),
			option.WithDefault(
				option.NewStringOption('l', "language-code", "The language code of the voice.", false, &languageCode),
				defaultLanguageCode,
			),
			option.WithDefault(
				option.NewIntOption('c', "concurrency", "The most chunks to synthesize at once.", false, &concurrency),
				strconv.Itoa(defaultConcurrency),
			),
		},
	}

	if err := argumentParser.Validate(); err != nil {
		logger.FatalWithExitingMessage("An error occurred when validating the argument parser.", err)
	}
	argumentParser.ParseOrExit()

	defer func() {
		if err := textFile.Close(); err != nil {
			logger.Error("An error occurred when closing the text file.", err)
		}
	}()

	path, chunks, err := prepare(&textFile, outPath)
	if err != nil {
		logger.FatalWithExitingMessage("An error occurred when preparing the text.", err)
	}

	logger.Info(fmt.Sprintf("Created %d chunks.", len(chunks)))

	ctx := context.Background()

	client, err := newClient(ctx)
	if err != nil {
		logger.FatalWithExitingMessage("An error occurred when making the text to speech client.", err)
	}

	if err := synthesize(ctx, client, chunks, path, voice, languageCode, concurrency); err != nil {
		logger.FatalWithExitingMessage("An error occurred when synthesizing the text.", err)
	}
}
