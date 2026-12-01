package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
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
	"github.com/altshiftab/utils_go/pkg/errors/types/nil_error"
	"github.com/altshiftab/utils_go/pkg/http/types/fetch_config"
	"github.com/altshiftab/utils_go/pkg/http/types/fetch_config/retry_config"
	"github.com/altshiftab/utils_go/pkg/log/error_logger"
	"github.com/altshiftab/utils_go/pkg/oauth2/types/transport"
)

const (
	defaultVoice        = "en-US-Chirp3-HD-Orus"
	defaultLanguageCode = "en-US"
	defaultConcurrency  = 8
	defaultGap          = "2s"

	// requestTimeout bounds one attempt at synthesizing a chunk, which takes Chirp 3 HD a while for a full one.
	requestTimeout = 3 * time.Minute
	// chunkTimeout bounds all the attempts at a chunk together.
	chunkTimeout = 10 * time.Minute
	// tokenTimeout bounds a request for a token, which the token endpoint answers at once or not at all.
	tokenTimeout = 30 * time.Second
	// retryBaseDelay is the first wait before an attempt is made again, doubling with each one after it.
	retryBaseDelay = 2 * time.Second
)

type options struct {
	textFile     os.File
	sectionsFile os.File
	outPath      string
	chaptersPath string
	gap          string
	voice        string
	languageCode string
	concurrency  int

	// chaptersGiven and gapGiven say whether --chapters and --gap were given at all, as distinct from holding their
	// defaults; noteGiven sets them from the options below once the arguments are parsed.
	chaptersGiven  bool
	gapGiven       bool
	chaptersOption option.Option
	gapOption      option.Option
}

// noteGiven records whether the options that only --sections takes were given.
func noteGiven(parser *argument_parser.Parser, opts *options) {
	opts.chaptersGiven = parser.Given(opts.chaptersOption)
	opts.gapGiven = parser.Given(opts.gapOption)
}

// given says whether a file option was given, and so opened.
func given(file *os.File) bool {
	return *file != os.File{}
}

func newParser(opts *options) *argument_parser.Parser {
	textOption := option.NewFileOption('t', "text", "The path of a file of text.", false, &opts.textFile)
	sectionsOption := option.NewFileOption(
		's',
		"sections",
		`The path of a JSON file of sections, {"title": …, "sections": [{"title": …, "text": …}, …]}, each of which becomes a chapter of the MP3.`,
		false,
		&opts.sectionsFile,
	)

	opts.chaptersOption = option.WithMetavar(
		option.NewStringOption(
			0,
			"chapters",
			"The path of a JSON file to write the chapters to, their times in seconds. Only with --sections.",
			false,
			&opts.chaptersPath,
		),
		"FILE",
	)
	opts.gapOption = option.WithMetavar(
		option.WithDefault(
			option.NewStringOption(0, "gap", "The silence between sections, as a Go duration, at most a minute. Only with --sections.", false, &opts.gap),
			defaultGap,
		),
		"DURATION",
	)

	return &argument_parser.Parser{
		ExclusiveGroups: []*argument_parser.ExclusiveGroup{
			{Options: []option.Option{textOption, sectionsOption}, Required: true},
		},
		Options: []option.Option{
			textOption,
			sectionsOption,
			option.WithMetavar(
				option.NewStringOption(
					'o',
					"out",
					"The path of the MP3 file to write, which is replaced only once all of the text is synthesized.",
					true,
					&opts.outPath,
				),
				"FILE",
			),
			opts.chaptersOption,
			opts.gapOption,
			option.WithDefault(
				option.NewStringOption('v', "voice", "The voice to use.", false, &opts.voice),
				defaultVoice,
			),
			option.WithDefault(
				option.NewStringOption('l', "language-code", "The language code of the voice.", false, &opts.languageCode),
				defaultLanguageCode,
			),
			option.WithDefault(
				option.NewIntOption('c', "concurrency", "The most chunks to synthesize at once.", false, &opts.concurrency),
				strconv.Itoa(defaultConcurrency),
			),
		},
	}
}

// prepare reads the text into chunks and makes the output ready, so that nothing is synthesized, and paid for, by a
// run that could not finish.
func prepare(textFile *os.File, outPath string) (*output, []string, error) {
	out, err := prepareOutput(textFile, outPath)
	if err != nil {
		return nil, nil, fmt.Errorf("prepare output: %w", err)
	}

	chunks, err := readChunks(textFile)
	if err != nil {
		return nil, nil, errors.Join(err, out.discard())
	}

	return out, chunks, nil
}

func readChunks(textFile *os.File) ([]string, error) {
	textBytes, err := io.ReadAll(textFile)
	if err != nil {
		return nil, altshiftErrors.NewWithTrace(fmt.Errorf("io read all: %w", err))
	}
	if !utf8.Valid(textBytes) {
		return nil, altshiftErrors.NewWithTrace(
			fmt.Errorf("%w: the text is not utf-8", altshiftErrors.ErrValidationError),
		)
	}

	chunks := chunkText(string(textBytes), maxChunkBytes)
	if len(chunks) == 0 {
		return nil, altshiftErrors.NewWithTrace(empty_error.New("text"))
	}

	return chunks, nil
}

// synthesize synthesizes the chunks and writes their audio, in order, to the output.
func synthesize(
	ctx context.Context,
	client speechSynthesizer,
	chunks []string,
	out audioWriter,
	voice string,
	languageCode string,
	concurrency int,
) error {
	audio, err := synthesizeChunks(ctx, client, chunks, voice, languageCode, concurrency, chunkTimeout)
	if err != nil {
		return fmt.Errorf("synthesize chunks: %w", err)
	}

	if err := out.commit(ctx, audio); err != nil {
		return fmt.Errorf("output commit: %w", err)
	}

	return nil
}

// clientSettings are the limits a client works within.
type clientSettings struct {
	// retry says which failed requests to make again, and how long to wait first.
	retry *retry_config.Config
	// tokenTimeout bounds a request for a token.
	tokenTimeout time.Duration
	// requestTimeout bounds one attempt at a request.
	requestTimeout time.Duration
}

// newClientSettings tries again a request refused for exceeding the per-minute quota, or failing on Google's side or on
// the way there, but not one whose credential the token endpoint refused, which every attempt would meet alike.
func newClientSettings(retryBaseDelay time.Duration, tokenTimeout time.Duration, requestTimeout time.Duration) *clientSettings {
	return &clientSettings{
		retry: retry_config.New(
			retry_config.WithCount(5),
			retry_config.WithBaseDelay(retryBaseDelay),
			retry_config.WithMaximumWaitTime(90*time.Second),
			retry_config.WithResponseChecker(google_api.RetryResponseChecker),
		),
		tokenTimeout:   tokenTimeout,
		requestTimeout: requestTimeout,
	}
}

// newClient makes a Text-to-Speech client on the application default credentials that gcpClient finds.
func newClient(
	ctx context.Context,
	gcpClient *altshiftGcp.Client,
	settings *clientSettings,
	options ...text_to_speech_config.Option,
) (*text_to_speech.Client, error) {
	if gcpClient == nil {
		return nil, altshiftErrors.NewWithTrace(nil_error.New("gcp client"))
	}
	if settings == nil {
		return nil, altshiftErrors.NewWithTrace(nil_error.New("client settings"))
	}

	source, err := gcpClient.FindDefaultCredentials(
		ctx,
		[]string{text_to_speech.Scope},
		fetch_config.WithHttpClient(&http.Client{Timeout: settings.tokenTimeout}),
	)
	if err != nil {
		return nil, fmt.Errorf("find default credentials: %w", err)
	}

	// A credential that cannot be refreshed (one awaiting reauthentication, say) is better found out before anything
	// is sent.
	if _, err := source.Token(); err != nil {
		return nil, fmt.Errorf("token: %w", err)
	}

	return text_to_speech.NewClient(
		append(
			[]text_to_speech_config.Option{
				text_to_speech_config.WithFetchOptions(
					fetch_config.WithHttpClient(&http.Client{Transport: &transport.Transport{Source: source}, Timeout: settings.requestTimeout}),
					fetch_config.WithRetryConfig(settings.retry),
				),
			},
			options...,
		)...,
	), nil
}

// synthesizeThroughCache synthesizes the chunks into the output through a cache in cacheDir, so that a run that fails
// partway pays, when run again, only for what it did not synthesize; once the output holds it all, the run's entries
// are removed. A cache that cannot be had (no cacheDir, or one that cannot be made) costs only that: the run goes on
// without one.
func synthesizeThroughCache(
	ctx context.Context,
	client speechSynthesizer,
	cacheDir string,
	chunks []string,
	out audioWriter,
	voice string,
	languageCode string,
	concurrency int,
) error {
	var cache *chunkCache
	synthesizer := client
	if cacheDir != "" {
		if err := pruneCache(cacheDir, cacheMaxAge, time.Now()); err != nil {
			slog.WarnContext(ctx, fmt.Sprintf("Could not prune the cache: %v", err))
		}

		var err error
		if cache, err = newChunkCache(client, cacheDir); err != nil {
			slog.WarnContext(ctx, fmt.Sprintf("Synthesizing without a cache: %v", err))
			cache = nil
		} else {
			synthesizer = cache
		}
	}

	if err := synthesize(ctx, synthesizer, chunks, out, voice, languageCode, concurrency); err != nil {
		return fmt.Errorf("synthesize: %w", err)
	}

	if cache != nil {
		if err := cache.forget(); err != nil {
			slog.WarnContext(ctx, fmt.Sprintf("Could not remove the cached audio: %v", err))
		}
	}

	return nil
}

// prepareRun makes ready the output and the chunks of whichever input was given.
func prepareRun(opts *options) (audioWriter, []string, error) {
	if !given(&opts.sectionsFile) {
		if opts.chaptersGiven || opts.gapGiven {
			return nil, nil, altshiftErrors.NewWithTrace(
				fmt.Errorf("%w: --chapters and --gap need --sections", altshiftErrors.ErrValidationError),
			)
		}
		out, chunks, err := prepare(&opts.textFile, opts.outPath)
		if err != nil {
			return nil, nil, fmt.Errorf("prepare: %w", err)
		}
		return out, chunks, nil
	}

	if opts.chaptersGiven && opts.chaptersPath == "" {
		return nil, nil, altshiftErrors.NewWithTrace(empty_error.New("chapters path"))
	}

	gap, err := time.ParseDuration(opts.gap)
	if err != nil {
		return nil, nil, altshiftErrors.NewWithTrace(
			fmt.Errorf("%w: the gap: time parse duration: %w", altshiftErrors.ErrParseError, err),
			opts.gap,
		)
	}

	b, chunks, err := prepareBook(&opts.sectionsFile, opts.outPath, opts.chaptersPath, gap)
	if err != nil {
		return nil, nil, fmt.Errorf("prepare book: %w", err)
	}
	return b, chunks, nil
}

func run(ctx context.Context, opts *options) error {
	out, chunks, err := prepareRun(opts)
	if err != nil {
		return fmt.Errorf("prepare run: %w", err)
	}
	defer func() {
		if err := out.discard(); err != nil {
			slog.ErrorContext(ctx, fmt.Sprintf("An error occurred when discarding the output: %v", err))
		}
	}()

	slog.InfoContext(ctx, fmt.Sprintf("Created %d chunks.", len(chunks)))

	client, err := newClient(ctx, altshiftGcp.NewClient(), newClientSettings(retryBaseDelay, tokenTimeout, requestTimeout))
	if err != nil {
		return fmt.Errorf("new client: %w", err)
	}

	cacheDir, err := defaultCacheDir()
	if err != nil {
		slog.WarnContext(ctx, fmt.Sprintf("Synthesizing without a cache: %v", err))
		cacheDir = ""
	}

	if err := synthesizeThroughCache(ctx, client, cacheDir, chunks, out, opts.voice, opts.languageCode, opts.concurrency); err != nil {
		return fmt.Errorf("synthesize through cache: %w", err)
	}

	return nil
}

func main() {
	logger := error_logger.New(slog.NewJSONHandler(os.Stderr, nil))
	slog.SetDefault(logger.Logger)

	var opts options
	argumentParser := newParser(&opts)
	if err := argumentParser.Validate(); err != nil {
		logger.FatalWithExitingMessage("An error occurred when validating the argument parser.", err)
	}
	argumentParser.ParseOrExit()
	noteGiven(argumentParser, &opts)

	// Ctrl-C cancels the requests in flight and leaves the output as it was; a second one ends the program at once.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	go func() {
		<-ctx.Done()
		stop()
	}()

	err := run(ctx, &opts)
	stop()

	for _, file := range []*os.File{&opts.textFile, &opts.sectionsFile} {
		if !given(file) {
			continue
		}
		if closeErr := file.Close(); closeErr != nil {
			logger.Error("An error occurred when closing the input file.", closeErr)
		}
	}

	if err != nil {
		logger.FatalWithExitingMessage("An error occurred when synthesizing the text.", err)
	}
}
