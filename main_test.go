package main

import (
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	argumentParserErrors "github.com/altshiftab/utils_go/pkg/cli/argument_parser/errors"
	altshiftGcp "github.com/altshiftab/utils_go/pkg/cloud/gcp"
	"github.com/altshiftab/utils_go/pkg/cloud/gcp/text_to_speech"
	"github.com/altshiftab/utils_go/pkg/cloud/gcp/text_to_speech/text_to_speech_config"
	altshiftErrors "github.com/altshiftab/utils_go/pkg/errors"
	"github.com/altshiftab/utils_go/pkg/errors/types/empty_error"
)

func TestPrepare(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		text     string
		sameFile bool
		expected []string
		// wantIs is the sentinel the error must wrap; wantEmpty asks for an empty error.
		wantIs    error
		wantEmpty bool
	}{
		{name: "a text", text: "One. Two.", expected: []string{"One. Two."}},
		{name: "an empty text", text: "", wantEmpty: true},
		{name: "a text of only spaces", text: " \n\n\t", wantEmpty: true},
		{name: "a text that is not utf-8", text: "caf\xe9", wantIs: altshiftErrors.ErrValidationError},
		{name: "the text file as the output", text: "Hello.", sameFile: true, wantIs: altshiftErrors.ErrValidationError},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			textPath := filepath.Join(dir, "in.txt")
			writeFile(t, textPath, testCase.text)
			outPath := filepath.Join(dir, "out.mp3")
			writeFile(t, outPath, "old audio")
			if testCase.sameFile {
				outPath = textPath
			}

			out, chunks, err := prepare(openFile(t, textPath), outPath)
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
			if !slices.Equal(chunks, testCase.expected) {
				t.Errorf("chunks = %q, want %q", chunks, testCase.expected)
			}
			if err := out.discard(); err != nil {
				t.Errorf("discard: %v", err)
			}

			// Whatever happened, nothing of either file changed, and no temporary file was left.
			if got := readFile(t, textPath); got != testCase.text {
				t.Errorf("the text file now holds %q", got)
			}
			if got := readFile(t, filepath.Join(dir, "out.mp3")); got != "old audio" {
				t.Errorf("the output file now holds %q", got)
			}
			if names := dirEntries(t, dir); !slices.Equal(names, []string{"in.txt", "out.mp3"}) {
				t.Errorf("the directory holds %q", names)
			}
		})
	}
}

func TestSynthesize(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		client   *fakeSynthesizer
		expected string
		wantErr  bool
	}{
		{name: "every chunk synthesized", client: &fakeSynthesizer{}, expected: "<One.><Two.>"},
		{name: "a chunk refused", client: &fakeSynthesizer{failOn: "Two."}, expected: "old audio", wantErr: true},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "in.txt"), "One. Two.")
			path := filepath.Join(dir, "out.mp3")
			writeFile(t, path, "old audio")

			out, err := prepareOutput(openFile(t, filepath.Join(dir, "in.txt")), path)
			if err != nil {
				t.Fatalf("prepare output: %v", err)
			}

			err = synthesize(context.Background(), testCase.client, []string{"One.", "Two."}, out, "v", "en-US", 2)
			if (err != nil) != testCase.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, testCase.wantErr)
			}
			if err := out.discard(); err != nil {
				t.Errorf("discard: %v", err)
			}

			if got := readFile(t, path); got != testCase.expected {
				t.Errorf("the output file holds %q, want %q", got, testCase.expected)
			}
			if names := dirEntries(t, dir); !slices.Equal(names, []string{"in.txt", "out.mp3"}) {
				t.Errorf("the directory holds %q", names)
			}
		})
	}
}

func TestParser(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	textPath := filepath.Join(dir, "in.txt")
	writeFile(t, textPath, "Hello.")

	testCases := []struct {
		name     string
		args     []string
		expected options
		wantHelp bool
		wantErr  bool
	}{
		{
			name:     "the defaults",
			args:     []string{"-t", textPath, "-o", "out.mp3"},
			expected: options{outPath: "out.mp3", voice: defaultVoice, languageCode: defaultLanguageCode, concurrency: defaultConcurrency},
		},
		{
			name:     "everything given",
			args:     []string{"--text", textPath, "--out=out.mp3", "-v", "sv-SE-Chirp3-HD-Achird", "-l", "sv-SE", "-c3"},
			expected: options{outPath: "out.mp3", voice: "sv-SE-Chirp3-HD-Achird", languageCode: "sv-SE", concurrency: 3},
		},
		{name: "help", args: []string{"--help"}, wantHelp: true},
		{name: "no output", args: []string{"-t", textPath}, wantErr: true},
		{name: "a text file that does not exist", args: []string{"-t", filepath.Join(dir, "missing.txt"), "-o", "out.mp3"}, wantErr: true},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			var opts options
			parser := newParser(&opts)
			parser.Output = io.Discard
			if err := parser.Validate(); err != nil {
				t.Fatalf("validate: %v", err)
			}

			err := parser.ParseArgs(testCase.args)
			switch {
			case testCase.wantHelp:
				if !errors.Is(err, argumentParserErrors.ErrHelp) {
					t.Errorf("err = %v, want a request for help", err)
				}
				return
			case testCase.wantErr:
				if err == nil {
					t.Error("expected an error")
				}
				return
			case err != nil:
				t.Fatalf("unexpected error: %v", err)
			}
			t.Cleanup(func() { _ = opts.textFile.Close() })

			if opts.outPath != testCase.expected.outPath ||
				opts.voice != testCase.expected.voice ||
				opts.languageCode != testCase.expected.languageCode ||
				opts.concurrency != testCase.expected.concurrency {
				t.Errorf("options = %+v, want %+v", opts, testCase.expected)
			}
			if opts.textFile.Name() != textPath {
				t.Errorf("text file = %q, want %q", opts.textFile.Name(), textPath)
			}
		})
	}
}

// googleServers stands in for Google's token endpoint and Text-to-Speech, refusing or answering as told.
type googleServers struct {
	mu sync.Mutex
	// tokenStatuses are the statuses the token endpoint answers with, one per request, the last repeated.
	tokenStatuses []int
	// ttsStatuses are the same for Text-to-Speech.
	ttsStatuses   []int
	tokenRequests int
	ttsRequests   int
	// headers are those of the last Text-to-Speech request.
	headers http.Header

	token *httptest.Server
	tts   *httptest.Server
}

func nextStatus(statuses []int, request int) int {
	return statuses[min(request, len(statuses)-1)]
}

func newGoogleServers(t *testing.T, tokenStatuses []int, ttsStatuses []int) *googleServers {
	t.Helper()

	servers := &googleServers{tokenStatuses: tokenStatuses, ttsStatuses: ttsStatuses}
	servers.token = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		servers.mu.Lock()
		status := nextStatus(servers.tokenStatuses, servers.tokenRequests)
		servers.tokenRequests++
		servers.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status == http.StatusOK {
			// Expiring at once, so that every request refreshes it.
			_, _ = w.Write([]byte(`{"access_token":"test-token","expires_in":1,"token_type":"Bearer"}`))
			return
		}
		_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"reauth related error (invalid_rapt)"}`))
	}))
	t.Cleanup(servers.token.Close)

	servers.tts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		servers.mu.Lock()
		status := nextStatus(servers.ttsStatuses, servers.ttsRequests)
		servers.ttsRequests++
		servers.headers = r.Header.Clone()
		servers.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status == http.StatusOK {
			_, _ = w.Write([]byte(`{"audioContent":"` + base64.StdEncoding.EncodeToString([]byte("audio")) + `"}`))
			return
		}
		_, _ = w.Write([]byte(`{"error":{"code":` + strconv.Itoa(status) + `,"message":"refused for the test"}}`))
	}))
	t.Cleanup(servers.tts.Close)

	return servers
}

// TestNewClient runs newClient on a user credential naming a quota project, against stand-ins for Google. It sets
// GOOGLE_APPLICATION_CREDENTIALS, so it does not run in parallel.
func TestNewClient(t *testing.T) {
	testCases := []struct {
		name          string
		tokenStatuses []int
		ttsStatuses   []int
		// wantClientErr asks for newClient itself to fail.
		wantClientErr bool
		wantErr       bool
		tokenRequests int
		ttsRequests   int
	}{
		{
			name:          "synthesized",
			tokenStatuses: []int{http.StatusOK},
			ttsStatuses:   []int{http.StatusOK},
			tokenRequests: 2,
			ttsRequests:   1,
		},
		{
			name:          "refused for the quota, then synthesized",
			tokenStatuses: []int{http.StatusOK},
			ttsStatuses:   []int{http.StatusTooManyRequests, http.StatusOK},
			tokenRequests: 3,
			ttsRequests:   2,
		},
		{
			// Found out before anything is sent.
			name:          "a credential refused at the start",
			tokenStatuses: []int{http.StatusBadRequest},
			wantClientErr: true,
			tokenRequests: 1,
		},
		{
			// Refused again on every attempt: not tried again.
			name:          "a credential refused later",
			tokenStatuses: []int{http.StatusOK, http.StatusBadRequest},
			ttsStatuses:   []int{http.StatusOK},
			wantErr:       true,
			tokenRequests: 2,
		},
		{
			name:          "a voice refused",
			tokenStatuses: []int{http.StatusOK},
			ttsStatuses:   []int{http.StatusBadRequest},
			wantErr:       true,
			tokenRequests: 2,
			ttsRequests:   1,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			servers := newGoogleServers(t, testCase.tokenStatuses, testCase.ttsStatuses)

			credentials, err := json.Marshal(map[string]string{
				"type":             "authorized_user",
				"client_id":        "client-id",
				"client_secret":    "client-secret",
				"refresh_token":    "refresh-token",
				"quota_project_id": "example-project",
			})
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			credentialsPath := filepath.Join(t.TempDir(), "adc.json")
			if err := os.WriteFile(credentialsPath, credentials, 0o600); err != nil {
				t.Fatalf("write: %v", err)
			}
			t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", credentialsPath)

			ttsUrl, err := url.Parse(servers.tts.URL)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}

			client, err := newClient(
				context.Background(),
				altshiftGcp.NewClientWithUrls(&url.URL{Scheme: "http", Host: "metadata.invalid"}, servers.token.URL),
				newClientSettings(time.Millisecond, 5*time.Second, 5*time.Second),
				text_to_speech_config.WithBaseUrl(ttsUrl),
			)
			if testCase.wantClientErr {
				if err == nil {
					t.Fatal("expected newClient to fail")
				}
			} else {
				if err != nil {
					t.Fatalf("new client: %v", err)
				}

				_, err = client.SynthesizeSpeech(context.Background(), &text_to_speech.SynthesizeSpeechRequest{
					Input:       &text_to_speech.SynthesisInput{Text: "Hello."},
					Voice:       &text_to_speech.VoiceSelectionParams{LanguageCode: "en-US", Name: defaultVoice},
					AudioConfig: &text_to_speech.AudioConfig{AudioEncoding: text_to_speech.AudioEncodingMp3},
				})
				if (err != nil) != testCase.wantErr {
					t.Fatalf("err = %v, wantErr %v", err, testCase.wantErr)
				}
			}

			servers.mu.Lock()
			defer servers.mu.Unlock()
			if servers.tokenRequests != testCase.tokenRequests || servers.ttsRequests != testCase.ttsRequests {
				t.Errorf("%d token and %d synthesis requests, want %d and %d",
					servers.tokenRequests, servers.ttsRequests, testCase.tokenRequests, testCase.ttsRequests)
			}
			if servers.ttsRequests > 0 {
				if got := servers.headers.Get("X-Goog-User-Project"); got != "example-project" {
					t.Errorf("x-goog-user-project = %q, want the credential's quota project", got)
				}
				if got := servers.headers.Get("Authorization"); got != "Bearer test-token" {
					t.Errorf("authorization = %q", got)
				}
			}
			if testCase.name == "a voice refused" && (err == nil || !strings.Contains(err.Error(), "refused for the test")) {
				t.Errorf("err = %v, want Google's reason in it", err)
			}
		})
	}
}

// TestNewClient_StalledTokenEndpoint checks that a token endpoint that takes the request and never answers fails the
// run within the token timeout, rather than holding it forever.
func TestNewClient_StalledTokenEndpoint(t *testing.T) {
	// Released before the server is closed, which waits for its handlers: the request's body is not read, so the
	// server does not see the client give up.
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })

	credentials := `{"type":"authorized_user","client_id":"client-id","client_secret":"client-secret","refresh_token":"refresh-token"}` //nolint:gosec // G101: made-up credentials for a stand-in token endpoint.
	credentialsPath := filepath.Join(t.TempDir(), "adc.json")
	if err := os.WriteFile(credentialsPath, []byte(credentials), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", credentialsPath)

	start := time.Now()
	_, err := newClient(
		context.Background(),
		altshiftGcp.NewClientWithUrls(&url.URL{Scheme: "http", Host: "metadata.invalid"}, server.URL),
		newClientSettings(time.Millisecond, 100*time.Millisecond, time.Minute),
	)
	if err == nil {
		t.Fatal("expected an error")
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Errorf("took %s to give up", elapsed)
	}
}

// TestSynthesizeThroughCache checks what is left in the cache after a run: nothing once the output holds the audio,
// and what was synthesized when the run failed, at synthesis or at the output; and that a run without a cache goes on.
func TestSynthesizeThroughCache(t *testing.T) {
	t.Parallel()

	chunks := letters(4)

	testCases := []struct {
		name string
		// cacheDir returns the cache directory to give, in dir.
		cacheDir func(t *testing.T, dir string) string
		client   *fakeSynthesizer
		// spoil makes the output's commit fail.
		spoil       func(t *testing.T, out *output)
		wantErr     bool
		wantEntries int
	}{
		{
			name:     "synthesized",
			cacheDir: func(_ *testing.T, dir string) string { return filepath.Join(dir, "cache") },
			client:   &fakeSynthesizer{},
		},
		{
			name:        "a chunk refused",
			cacheDir:    func(_ *testing.T, dir string) string { return filepath.Join(dir, "cache") },
			client:      &fakeSynthesizer{failOn: "chunk 2"},
			wantErr:     true,
			wantEntries: 2,
		},
		{
			name:     "the output failing",
			cacheDir: func(_ *testing.T, dir string) string { return filepath.Join(dir, "cache") },
			client:   &fakeSynthesizer{},
			spoil: func(t *testing.T, out *output) {
				if err := os.Remove(out.path); err != nil {
					t.Fatalf("remove: %v", err)
				}
				if err := os.Mkdir(out.path, 0o700); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
				writeFile(t, filepath.Join(out.path, "kept"), "kept")
			},
			wantErr:     true,
			wantEntries: 4,
		},
		{
			name:     "no cache",
			cacheDir: func(*testing.T, string) string { return "" },
			client:   &fakeSynthesizer{},
		},
		{
			name: "a cache that cannot be made",
			cacheDir: func(t *testing.T, dir string) string {
				writeFile(t, filepath.Join(dir, "not-a-directory"), "")
				return filepath.Join(dir, "not-a-directory", "cache")
			},
			client: &fakeSynthesizer{},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "in.txt"), "Hello.")
			path := filepath.Join(dir, "out.mp3")
			writeFile(t, path, "old audio")
			cacheDir := testCase.cacheDir(t, dir)

			out, err := prepareOutput(openFile(t, filepath.Join(dir, "in.txt")), path)
			if err != nil {
				t.Fatalf("prepare output: %v", err)
			}
			t.Cleanup(func() { _ = out.discard() })
			if testCase.spoil != nil {
				testCase.spoil(t, out)
			}

			err = synthesizeThroughCache(context.Background(), testCase.client, cacheDir, chunks, out, "v", "en-US", 1)
			if (err != nil) != testCase.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, testCase.wantErr)
			}

			if !testCase.wantErr {
				if got, want := readFile(t, path), "<chunk 0><chunk 1><chunk 2><chunk 3>"; got != want {
					t.Errorf("the output holds %q, want %q", got, want)
				}
			}
			if info, err := os.Stat(cacheDir); err == nil && info.IsDir() {
				if got := len(cacheEntries(t, cacheDir)); got != testCase.wantEntries {
					t.Errorf("%d entries left in the cache, want %d", got, testCase.wantEntries)
				}
			} else if testCase.wantEntries != 0 {
				t.Errorf("no cache, want %d entries in it", testCase.wantEntries)
			}
		})
	}
}
