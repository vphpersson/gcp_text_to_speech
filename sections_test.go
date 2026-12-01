package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/altshiftab/utils_go/pkg/cloud/gcp/text_to_speech"
	altshiftErrors "github.com/altshiftab/utils_go/pkg/errors"
	"github.com/altshiftab/utils_go/pkg/errors/types/empty_error"
	"github.com/altshiftab/utils_go/pkg/errors/types/nil_error"
	"github.com/altshiftab/utils_go/pkg/http/types/fetch_config"

	"github.com/vphpersson/gcp_text_to_speech/pkg/mp3"
)

// googleFrameHeader is the header of Google's MP3 frames: 96 bytes and 24 ms each.
const googleFrameHeader uint32 = 0xfff344c4

// mp3Frames makes count frames in Google's format.
func mp3Frames(count int) []byte {
	var data []byte
	for range count {
		frame := make([]byte, 96)
		binary.BigEndian.PutUint32(frame, googleFrameHeader)
		data = append(data, frame...)
	}
	return data
}

// mp3Synthesizer answers each request with a frame of audio for every ten bytes of its text, and one more.
type mp3Synthesizer struct{}

func (mp3Synthesizer) SynthesizeSpeech(
	_ context.Context,
	request *text_to_speech.SynthesizeSpeechRequest,
	_ ...fetch_config.Option,
) ([]byte, error) {
	return mp3Frames(len(request.Input.Text)/10 + 1), nil
}

func sectionsJSON(t *testing.T, doc any) string {
	t.Helper()

	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("json marshal: %v", err)
	}
	return string(data)
}

func TestReadDocument(t *testing.T) {
	t.Parallel()

	tooMany := make([]map[string]string, 256)
	for i := range tooMany {
		tooMany[i] = map[string]string{"title": "t", "text": "x"}
	}

	testCases := []struct {
		name     string
		content  string
		expected *document
		// wantIs is the sentinel the error must wrap; wantEmpty and wantNil ask for an empty or a nil error.
		wantIs    error
		wantEmpty bool
		wantNil   bool
	}{
		{
			name:    "a title and sections",
			content: `{"title": "Book", "sections": [{"title": "One", "text": "First."}, {"title": "Two", "text": "Second."}]}`,
			expected: &document{
				Title:    "Book",
				Sections: []*section{{Title: "One", Text: "First."}, {Title: "Two", Text: "Second."}},
			},
		},
		{
			name:     "no title",
			content:  `{"sections": [{"title": "One", "text": "First."}]}`,
			expected: &document{Sections: []*section{{Title: "One", Text: "First."}}},
		},
		{name: "a misspelt member", content: `{"sections": [{"title": "One", "txt": "First."}]}`, wantIs: altshiftErrors.ErrParseError},
		{name: "not JSON", content: `sections: One`, wantIs: altshiftErrors.ErrParseError},
		{name: "text that is not utf-8", content: "{\"sections\": [{\"title\": \"caf\xe9\", \"text\": \"x\"}]}", wantIs: altshiftErrors.ErrParseError},
		{name: "no sections", content: `{"sections": []}`, wantEmpty: true},
		{name: "no sections member", content: `{"title": "Book"}`, wantEmpty: true},
		{name: "a null section", content: `{"sections": [null]}`, wantNil: true},
		{name: "a section without a title", content: `{"sections": [{"title": " ", "text": "First."}]}`, wantEmpty: true},
		{name: "a title with a NUL", content: `{"title": "Bo\u0000ok", "sections": [{"title": "One", "text": "x"}]}`, wantIs: altshiftErrors.ErrValidationError},
		{name: "a section title with a NUL", content: `{"sections": [{"title": "O\u0000ne", "text": "x"}]}`, wantIs: altshiftErrors.ErrValidationError},
		{name: "more sections than chapters", content: sectionsJSON(t, map[string]any{"sections": tooMany}), wantIs: altshiftErrors.ErrValidationError},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "sections.json")
			writeFile(t, path, testCase.content)

			doc, err := readDocument(openFile(t, path))
			switch {
			case testCase.wantEmpty:
				if _, ok := errors.AsType[*empty_error.Error](err); !ok {
					t.Fatalf("err = %v, want an empty error", err)
				}
				return
			case testCase.wantNil:
				if _, ok := errors.AsType[*nil_error.Error](err); !ok {
					t.Fatalf("err = %v, want a nil error", err)
				}
				return
			case testCase.wantIs != nil:
				if !errors.Is(err, testCase.wantIs) {
					t.Fatalf("err = %v, want %v", err, testCase.wantIs)
				}
				return
			case err != nil:
				t.Fatalf("unexpected error: %v", err)
			}

			if doc.Title != testCase.expected.Title || len(doc.Sections) != len(testCase.expected.Sections) {
				t.Fatalf("document = %+v, want %+v", doc, testCase.expected)
			}
			for i, s := range doc.Sections {
				if *s != *testCase.expected.Sections[i] {
					t.Errorf("section %d = %+v, want %+v", i+1, *s, *testCase.expected.Sections[i])
				}
			}
		})
	}
}

func TestPrepareBook(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("A sentence of some length. ", 60)
	twoSections := `{"sections": [{"title": "One", "text": "One. Two."}, {"title": "Two", "text": "Three."}]}`

	testCases := []struct {
		name    string
		content string
		gap     time.Duration
		// chapters names the chapters file: "" for none, "out" for the output file, "link" for a link to it.
		chapters       string
		sectionsAsOut  bool
		expectedChunks []string
		expectedRanges [][2]int
		// wantIs is the sentinel the error must wrap; wantEmpty asks for an empty error.
		wantIs    error
		wantEmpty bool
	}{
		{
			name:           "two sections",
			content:        twoSections,
			gap:            time.Second,
			chapters:       "chapters.json",
			expectedChunks: []string{"One. Two.", "Three."},
			expectedRanges: [][2]int{{0, 1}, {1, 2}},
		},
		{
			name:           "a section of several chunks",
			content:        `{"sections": [{"title": "Short", "text": "Short."}, {"title": "Long", "text": "` + long + `"}]}`,
			expectedChunks: append([]string{"Short."}, chunkText(long, maxChunkBytes)...),
			expectedRanges: [][2]int{{0, 1}, {1, 1 + len(chunkText(long, maxChunkBytes))}},
		},
		{name: "a section without text", content: `{"sections": [{"title": "One", "text": " \n"}]}`, wantEmpty: true},
		{name: "a negative gap", content: twoSections, gap: -time.Second, wantIs: altshiftErrors.ErrValidationError},
		{name: "a gap over a minute", content: twoSections, gap: maxGap + time.Millisecond, wantIs: altshiftErrors.ErrValidationError},
		{name: "the chapters file as the output", content: twoSections, chapters: "out", wantIs: altshiftErrors.ErrValidationError},
		{name: "the chapters file a link to the output", content: twoSections, chapters: "link", wantIs: altshiftErrors.ErrValidationError},
		{name: "the sections file as the output", content: twoSections, sectionsAsOut: true, wantIs: altshiftErrors.ErrValidationError},
		{name: "the sections file as the chapters file", content: twoSections, chapters: "sections.json", wantIs: altshiftErrors.ErrValidationError},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			sectionsPath := filepath.Join(dir, "sections.json")
			writeFile(t, sectionsPath, testCase.content)
			outPath := filepath.Join(dir, "out.mp3")
			writeFile(t, outPath, "old audio")
			wantEntries := []string{"out.mp3", "sections.json"}
			if testCase.sectionsAsOut {
				outPath = sectionsPath
			}

			chaptersPath := ""
			switch testCase.chapters {
			case "":
			case "out":
				chaptersPath = outPath
			case "link":
				chaptersPath = filepath.Join(dir, "link")
				if err := os.Symlink("out.mp3", chaptersPath); err != nil {
					t.Fatalf("symlink: %v", err)
				}
				wantEntries = []string{"link", "out.mp3", "sections.json"}
			default:
				chaptersPath = filepath.Join(dir, testCase.chapters)
			}

			b, chunks, err := prepareBook(openFile(t, sectionsPath), outPath, chaptersPath, testCase.gap)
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
			default:
				if !slices.Equal(chunks, testCase.expectedChunks) {
					t.Errorf("chunks = %q, want %q", chunks, testCase.expectedChunks)
				}
				if !slices.Equal(b.ranges, testCase.expectedRanges) {
					t.Errorf("ranges = %v, want %v", b.ranges, testCase.expectedRanges)
				}
				if (b.chapters != nil) != (chaptersPath != "") {
					t.Errorf("a chapters output: %v, want %v", b.chapters != nil, chaptersPath != "")
				}
			}
			if err := b.discard(); err != nil {
				t.Errorf("discard: %v", err)
			}

			// Whatever happened, nothing was written, and no temporary file was left.
			if got := readFile(t, filepath.Join(dir, "out.mp3")); got != "old audio" {
				t.Errorf("the output file now holds %q", got)
			}
			if names := dirEntries(t, dir); !slices.Equal(names, wantEntries) {
				t.Errorf("the directory holds %q, want %q", names, wantEntries)
			}
		})
	}
}

// prepareTestBook prepares a book of the sections in dir, writing chapters too if withChapters.
func prepareTestBook(t *testing.T, dir string, content string, gap time.Duration, withChapters bool) (*book, []string) {
	t.Helper()

	sectionsPath := filepath.Join(dir, "sections.json")
	writeFile(t, sectionsPath, content)
	writeFile(t, filepath.Join(dir, "out.mp3"), "old audio")
	chaptersPath := ""
	if withChapters {
		chaptersPath = filepath.Join(dir, "chapters.json")
	}

	b, chunks, err := prepareBook(openFile(t, sectionsPath), filepath.Join(dir, "out.mp3"), chaptersPath, gap)
	if err != nil {
		t.Fatalf("prepare book: %v", err)
	}
	t.Cleanup(func() { _ = b.discard() })
	return b, chunks
}

func TestBookCommit(t *testing.T) {
	t.Parallel()

	content := `{"title": "Book", "sections": [{"title": "One", "text": "First."}, {"title": "Two", "text": "Second."}]}`

	testCases := []struct {
		name         string
		audio        [][]byte
		gap          time.Duration
		withChapters bool
		// spoil makes the book fail at commit; cancel cancels the context first.
		spoil  func(t *testing.T, b *book)
		cancel bool
		// expectedFrames is how many audio frames the MP3 holds; expected is its chapters.
		expectedFrames int
		expected       *chapterList
		wantErr        bool
	}{
		{
			name:           "with a gap and chapters",
			audio:          [][]byte{mp3Frames(5), mp3Frames(3)},
			gap:            48 * time.Millisecond,
			withChapters:   true,
			expectedFrames: 10,
			expected: &chapterList{
				Duration: 0.24,
				Chapters: []*chapterEntry{{Title: "One", Start: 0, End: 0.12}, {Title: "Two", Start: 0.168, End: 0.24}},
			},
		},
		{
			name:           "without a gap or chapters",
			audio:          [][]byte{mp3Frames(5), mp3Frames(3)},
			expectedFrames: 8,
		},
		{name: "audio that is not MP3", audio: [][]byte{mp3Frames(5), []byte("audio")}, withChapters: true, wantErr: true},
		{name: "too few chunks of audio", audio: [][]byte{mp3Frames(5)}, withChapters: true, wantErr: true},
		{
			name:         "the chapters failing to be written",
			audio:        [][]byte{mp3Frames(5), mp3Frames(3)},
			withChapters: true,
			spoil: func(t *testing.T, b *book) {
				if err := b.chapters.file.Close(); err != nil {
					t.Fatalf("close: %v", err)
				}
			},
			wantErr: true,
		},
		{
			name:         "the MP3 failing to be written",
			audio:        [][]byte{mp3Frames(5), mp3Frames(3)},
			withChapters: true,
			spoil: func(t *testing.T, b *book) {
				if err := b.audio.file.Close(); err != nil {
					t.Fatalf("close: %v", err)
				}
			},
			wantErr: true,
		},
		{name: "cancelled", audio: [][]byte{mp3Frames(5), mp3Frames(3)}, withChapters: true, cancel: true, wantErr: true},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			chaptersPath := filepath.Join(dir, "chapters.json")
			wantEntries := []string{"out.mp3", "sections.json"}
			if testCase.withChapters {
				// A previous run's chapters, which a failed run must not leave beside a new MP3, nor replace.
				writeFile(t, chaptersPath, "old chapters")
				wantEntries = []string{"chapters.json", "out.mp3", "sections.json"}
			}
			b, _ := prepareTestBook(t, dir, content, testCase.gap, testCase.withChapters)
			if testCase.spoil != nil {
				testCase.spoil(t, b)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if testCase.cancel {
				cancel()
			}

			err := b.commit(ctx, testCase.audio)
			if (err != nil) != testCase.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, testCase.wantErr)
			}

			if testCase.wantErr {
				if got := readFile(t, filepath.Join(dir, "out.mp3")); got != "old audio" {
					t.Errorf("the output file now holds %q", got)
				}
				if testCase.withChapters {
					if got := readFile(t, chaptersPath); got != "old chapters" {
						t.Errorf("the chapters file now holds %q", got)
					}
				}
				if names := dirEntries(t, dir); !slices.Equal(names, wantEntries) {
					t.Errorf("the directory holds %q, want %q", names, wantEntries)
				}
				return
			}

			data := []byte(readFile(t, filepath.Join(dir, "out.mp3")))
			if !bytes.HasPrefix(data, []byte("ID3")) {
				t.Errorf("the MP3 has no ID3 tag")
			}
			frames, err := mp3.Frames(data)
			if err != nil {
				t.Fatalf("frames: %v", err)
			}
			if len(frames) != testCase.expectedFrames {
				t.Errorf("%d frames, want %d", len(frames), testCase.expectedFrames)
			}
			if names := dirEntries(t, dir); !slices.Equal(names, wantEntries) {
				t.Errorf("the directory holds %q, want %q", names, wantEntries)
			}

			if !testCase.withChapters {
				return
			}
			var got chapterList
			if err := json.Unmarshal([]byte(readFile(t, chaptersPath)), &got); err != nil {
				t.Fatalf("json unmarshal: %v", err)
			}
			if got.Duration != testCase.expected.Duration || len(got.Chapters) != len(testCase.expected.Chapters) {
				t.Fatalf("chapters = %+v, want %+v", got, *testCase.expected)
			}
			for i, chapter := range got.Chapters {
				if *chapter != *testCase.expected.Chapters[i] {
					t.Errorf("chapter %d = %+v, want %+v", i+1, *chapter, *testCase.expected.Chapters[i])
				}
			}
		})
	}
}

func TestSameDestination(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	realDir := filepath.Join(dir, "real")
	if err := os.Mkdir(realDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Symlink("real", filepath.Join(dir, "alias")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	writeFile(t, filepath.Join(realDir, "a.mp3"), "a")
	writeFile(t, filepath.Join(realDir, "b.mp3"), "b")
	if err := os.Link(filepath.Join(realDir, "a.mp3"), filepath.Join(dir, "hard.mp3")); err != nil {
		t.Fatalf("link: %v", err)
	}
	if err := os.Symlink("real/a.mp3", filepath.Join(dir, "soft.mp3")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	testCases := []struct {
		name     string
		a        string
		b        string
		expected bool
	}{
		{name: "one path, not there yet", a: filepath.Join(realDir, "x.mp3"), b: filepath.Join(realDir, "x.mp3"), expected: true},
		{name: "through a linked directory, not there yet", a: filepath.Join(realDir, "x.mp3"), b: filepath.Join(dir, "alias", "x.mp3"), expected: true},
		{name: "through a linked directory, below a directory not there yet", a: filepath.Join(realDir, "new", "x.mp3"), b: filepath.Join(dir, "alias", "new", "x.mp3"), expected: true},
		{name: "two files not there yet", a: filepath.Join(realDir, "x.mp3"), b: filepath.Join(realDir, "y.mp3"), expected: false},
		{name: "a file and a hard link to it", a: filepath.Join(realDir, "a.mp3"), b: filepath.Join(dir, "hard.mp3"), expected: true},
		{name: "a file and a symbolic link to it", a: filepath.Join(realDir, "a.mp3"), b: filepath.Join(dir, "soft.mp3"), expected: true},
		{name: "a file and itself through a linked directory", a: filepath.Join(realDir, "a.mp3"), b: filepath.Join(dir, "alias", "a.mp3"), expected: true},
		{name: "two files", a: filepath.Join(realDir, "a.mp3"), b: filepath.Join(realDir, "b.mp3"), expected: false},
		{name: "a file and one not there yet", a: filepath.Join(realDir, "a.mp3"), b: filepath.Join(realDir, "x.mp3"), expected: false},
		{name: "standard output by two names", a: "/dev/stdout", b: "/dev/fd/1", expected: true},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			same, err := sameDestination(testCase.a, testCase.b)
			if err != nil {
				t.Fatalf("same destination: %v", err)
			}
			if same != testCase.expected {
				t.Errorf("same = %v, want %v", same, testCase.expected)
			}
		})
	}
}

// TestSynthesizeThroughCache_Book runs a book through synthesis: each section's chunks become its chapter.
func TestSynthesizeThroughCache_Book(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("A sentence of some length. ", 60)
	content := sectionsJSON(t, map[string]any{"sections": []map[string]string{
		{"title": "Short", "text": "Short."},
		{"title": "Long", "text": long},
	}})

	dir := t.TempDir()
	b, chunks := prepareTestBook(t, dir, content, time.Second, true)

	if err := synthesizeThroughCache(context.Background(), mp3Synthesizer{}, "", chunks, b, "v", "en-US", 2); err != nil {
		t.Fatalf("synthesize through cache: %v", err)
	}

	// Each chunk gives a frame per ten bytes and one more; a second's gap is 42 frames.
	shortFrames := len("Short.")/10 + 1
	longFrames := 0
	for _, chunk := range chunks[1:] {
		longFrames += len(chunk)/10 + 1
	}
	frame := 24 * time.Millisecond

	var got chapterList
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(dir, "chapters.json"))), &got); err != nil {
		t.Fatalf("json unmarshal: %v", err)
	}
	expected := []*chapterEntry{
		{Title: "Short", Start: 0, End: seconds(time.Duration(shortFrames) * frame)},
		{Title: "Long", Start: seconds(time.Duration(shortFrames+42) * frame), End: seconds(time.Duration(shortFrames+42+longFrames) * frame)},
	}
	if len(got.Chapters) != len(expected) {
		t.Fatalf("%d chapters, want %d", len(got.Chapters), len(expected))
	}
	for i, chapter := range got.Chapters {
		if *chapter != *expected[i] {
			t.Errorf("chapter %d = %+v, want %+v", i+1, *chapter, *expected[i])
		}
	}
	if len(chunks) < 3 {
		t.Errorf("the long section made %d chunks; the test wants several", len(chunks)-1)
	}
}

func TestPrepareRun(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		sections bool
		// chapters is the chapters file's name, chaptersGiven and gapGiven whether the options were given.
		chapters      string
		chaptersGiven bool
		gap           string
		gapGiven      bool
		// wantIs is the sentinel the error must wrap; wantEmpty asks for an empty error.
		wantIs    error
		wantEmpty bool
	}{
		{name: "a text", gap: defaultGap},
		{name: "sections", sections: true, chapters: "chapters.json", chaptersGiven: true, gap: "1.5s", gapGiven: true},
		{name: "sections with the default gap", sections: true, gap: defaultGap},
		{name: "chapters without sections", chapters: "chapters.json", chaptersGiven: true, gap: defaultGap, wantIs: altshiftErrors.ErrValidationError},
		{name: "an empty chapters path without sections", chaptersGiven: true, gap: defaultGap, wantIs: altshiftErrors.ErrValidationError},
		{name: "a gap without sections", gap: "5s", gapGiven: true, wantIs: altshiftErrors.ErrValidationError},
		{name: "an empty chapters path", sections: true, chaptersGiven: true, gap: defaultGap, wantEmpty: true},
		{name: "a gap that is not a duration", sections: true, gap: "two seconds", gapGiven: true, wantIs: altshiftErrors.ErrParseError},
		{name: "a negative gap", sections: true, gap: "-1s", gapGiven: true, wantIs: altshiftErrors.ErrValidationError},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			opts := &options{
				outPath:       filepath.Join(dir, "out.mp3"),
				gap:           testCase.gap,
				chaptersGiven: testCase.chaptersGiven,
				gapGiven:      testCase.gapGiven,
			}
			if testCase.sections {
				path := filepath.Join(dir, "sections.json")
				writeFile(t, path, `{"sections": [{"title": "One", "text": "First."}]}`)
				opts.sectionsFile = *openFile(t, path)
			} else {
				path := filepath.Join(dir, "in.txt")
				writeFile(t, path, "First.")
				opts.textFile = *openFile(t, path)
			}
			if testCase.chapters != "" {
				opts.chaptersPath = filepath.Join(dir, testCase.chapters)
			}

			out, chunks, err := prepareRun(opts)
			switch {
			case testCase.wantEmpty:
				if _, ok := errors.AsType[*empty_error.Error](err); !ok {
					t.Fatalf("err = %v, want an empty error", err)
				}
				return
			case testCase.wantIs != nil:
				if !errors.Is(err, testCase.wantIs) {
					t.Fatalf("err = %v, want %v", err, testCase.wantIs)
				}
				return
			case err != nil:
				t.Fatalf("unexpected error: %v", err)
			}
			t.Cleanup(func() { _ = out.discard() })

			if !slices.Equal(chunks, []string{"First."}) {
				t.Errorf("chunks = %q", chunks)
			}
			if _, isBook := out.(*book); isBook != testCase.sections {
				t.Errorf("a book: %v, want %v", isBook, testCase.sections)
			}
		})
	}
}

func TestParser_Sections(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	sectionsPath := filepath.Join(dir, "sections.json")
	writeFile(t, sectionsPath, `{"sections": []}`)
	textPath := filepath.Join(dir, "in.txt")
	writeFile(t, textPath, "Hello.")

	testCases := []struct {
		name     string
		args     []string
		chapters string
		gap      string
		// given says that --chapters and --gap were given.
		given   bool
		wantErr bool
	}{
		{name: "the defaults", args: []string{"-s", sectionsPath, "-o", "out.mp3"}, gap: defaultGap},
		{
			name:     "everything given",
			args:     []string{"--sections", sectionsPath, "-o", "out.mp3", "--chapters", "chapters.json", "--gap=500ms"},
			chapters: "chapters.json",
			gap:      "500ms",
			given:    true,
		},
		{
			name:  "the defaults given",
			args:  []string{"-s", sectionsPath, "-o", "out.mp3", "--chapters=", "--gap", defaultGap},
			gap:   defaultGap,
			given: true,
		},
		{name: "text and sections", args: []string{"-t", textPath, "-s", sectionsPath, "-o", "out.mp3"}, wantErr: true},
		{name: "neither text nor sections", args: []string{"-o", "out.mp3"}, wantErr: true},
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
			for _, file := range []*os.File{&opts.textFile, &opts.sectionsFile} {
				if given(file) {
					t.Cleanup(func() { _ = file.Close() })
				}
			}
			if (err != nil) != testCase.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, testCase.wantErr)
			}
			if testCase.wantErr {
				return
			}

			if !given(&opts.sectionsFile) || given(&opts.textFile) {
				t.Fatalf("sections given: %v, text given: %v", given(&opts.sectionsFile), given(&opts.textFile))
			}
			if opts.sectionsFile.Name() != sectionsPath {
				t.Errorf("sections file = %q, want %q", opts.sectionsFile.Name(), sectionsPath)
			}
			if opts.chaptersPath != testCase.chapters || opts.gap != testCase.gap {
				t.Errorf("chapters = %q, gap = %q; want %q, %q", opts.chaptersPath, opts.gap, testCase.chapters, testCase.gap)
			}
			noteGiven(parser, &opts)
			if opts.chaptersGiven != testCase.given || opts.gapGiven != testCase.given {
				t.Errorf("chapters given %v, gap given %v; want %v", opts.chaptersGiven, opts.gapGiven, testCase.given)
			}
		})
	}
}

// TestBookCommit_ChapterTitles checks that the tag names each chapter by its section's title.
func TestBookCommit_ChapterTitles(t *testing.T) {
	t.Parallel()

	titles := []string{"Preface", "Thucydides’ Beliefs"}
	sections := make([]map[string]string, len(titles))
	for i, title := range titles {
		sections[i] = map[string]string{"title": title, "text": "Text " + strconv.Itoa(i) + "."}
	}

	dir := t.TempDir()
	b, _ := prepareTestBook(t, dir, sectionsJSON(t, map[string]any{"sections": sections}), 0, false)
	if err := b.commit(context.Background(), [][]byte{mp3Frames(1), mp3Frames(1)}); err != nil {
		t.Fatalf("commit: %v", err)
	}

	data := readFile(t, filepath.Join(dir, "out.mp3"))
	for _, title := range titles {
		if !strings.Contains(data, "TIT2") || !strings.Contains(data, title) {
			t.Errorf("the tag does not name %q", title)
		}
	}
}
