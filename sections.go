package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	altshiftErrors "github.com/altshiftab/utils_go/pkg/errors"
	"github.com/altshiftab/utils_go/pkg/errors/types/empty_error"
	"github.com/altshiftab/utils_go/pkg/errors/types/nil_error"

	"github.com/vphpersson/gcp_text_to_speech/pkg/id3"
	"github.com/vphpersson/gcp_text_to_speech/pkg/mp3"
)

// maxGap is the longest silence between sections: a pause, not a way of making a file of silence.
const maxGap = time.Minute

// document is what --sections reads: a text in sections, each of which becomes a chapter of the MP3.
type document struct {
	// Title is the title of the whole, written to the MP3's tag.
	Title    string     `json:"title,omitzero"`
	Sections []*section `json:"sections"`
}

type section struct {
	Title string `json:"title"`
	Text  string `json:"text"`
}

// chapterEntry is a chapter as --chapters writes it, its times in seconds.
type chapterEntry struct {
	Title string  `json:"title"`
	Start float64 `json:"start"`
	End   float64 `json:"end"`
}

// chapterList is what --chapters writes: the chapters of the MP3, and its length, in seconds.
type chapterList struct {
	Duration float64         `json:"duration"`
	Chapters []*chapterEntry `json:"chapters"`
}

// audioWriter puts the synthesized audio, given in the chunks' order, where it goes.
type audioWriter interface {
	commit(ctx context.Context, audio [][]byte) error
	discard() error
}

// readDocument reads the sections, refusing members it does not know (a misspelt "text" would otherwise be an empty
// one) and any section without a title or text.
func readDocument(file *os.File) (*document, error) {
	if file == nil {
		return nil, altshiftErrors.NewWithTrace(nil_error.New("sections file"))
	}

	var doc document
	if err := json.UnmarshalRead(file, &doc, json.RejectUnknownMembers(true)); err != nil {
		return nil, altshiftErrors.NewWithTrace(fmt.Errorf("%w: json unmarshal read: %w", altshiftErrors.ErrParseError, err))
	}

	if len(doc.Sections) == 0 {
		return nil, altshiftErrors.NewWithTrace(empty_error.New("sections"))
	}
	if len(doc.Sections) > id3.MaxChapters {
		return nil, altshiftErrors.NewWithTrace(
			fmt.Errorf(
				"%w: %d sections, more than the %d chapters an MP3's tag holds",
				altshiftErrors.ErrValidationError, len(doc.Sections), id3.MaxChapters,
			),
		)
	}
	// The titles go into the tag, which is made only after everything is synthesized: what it would refuse is refused
	// now, before anything is paid for.
	if err := id3.CheckText("title", doc.Title); err != nil {
		return nil, fmt.Errorf("id3 check text: %w", err)
	}
	for i, s := range doc.Sections {
		if s == nil {
			return nil, altshiftErrors.NewWithTrace(nil_error.New("section"), i+1)
		}
		if strings.TrimSpace(s.Title) == "" {
			return nil, altshiftErrors.NewWithTrace(empty_error.New("section title"), i+1)
		}
		if err := id3.CheckText("section title", s.Title); err != nil {
			return nil, altshiftErrors.New(fmt.Errorf("id3 check text: %w", err), i+1)
		}
	}

	return &doc, nil
}

// book writes the audio of a document's sections as one MP3, with gap's worth of silence between sections and a
// chapter for each in its tag, and, when asked to, the chapters as JSON besides.
type book struct {
	document *document
	// ranges says which chunks are each section's: section i's are chunks[ranges[i][0]:ranges[i][1]].
	ranges [][2]int
	gap    time.Duration
	audio  *output
	// chapters is nil when the chapters are not asked for.
	chapters *output
}

// canonicalPath is the file path names, the links of its last component and of its directories resolved, whether the
// file exists yet or not.
func canonicalPath(path string) (string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", altshiftErrors.NewWithTrace(fmt.Errorf("filepath abs: %w", err), path)
	}
	resolved, err := resolvePath(absolute)
	if err != nil {
		return "", fmt.Errorf("resolve path: %w", err)
	}

	// The deepest directory that exists, its links resolved, and the rest of the path below it as it is.
	dir, rest := filepath.Dir(resolved), []string{filepath.Base(resolved)}
	for {
		evaluated, err := filepath.EvalSymlinks(dir)
		if err == nil {
			return filepath.Join(append([]string{evaluated}, rest...)...), nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", altshiftErrors.NewWithTrace(fmt.Errorf("filepath eval symlinks: %w", err), dir)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return resolved, nil
		}
		rest = append([]string{filepath.Base(dir)}, rest...)
		dir = parent
	}
}

// sameDestination says whether two output paths end at the same file, by whatever links, so that one would replace or
// be written over the other.
func sameDestination(a string, b string) (bool, error) {
	// Both there already: the same file whatever the paths, /dev/stdout and /dev/fd/1 on one pipe included.
	infoA, errA := os.Stat(a)
	infoB, errB := os.Stat(b)
	if errA == nil && errB == nil {
		return os.SameFile(infoA, infoB), nil
	}

	canonicalA, err := canonicalPath(a)
	if err != nil {
		return false, fmt.Errorf("canonical path: %w", err)
	}
	canonicalB, err := canonicalPath(b)
	if err != nil {
		return false, fmt.Errorf("canonical path: %w", err)
	}

	return canonicalA == canonicalB, nil
}

// prepareBook reads the sections into chunks and makes the outputs ready, so that nothing is synthesized, and paid
// for, by a run that could not finish.
func prepareBook(sectionsFile *os.File, outPath string, chaptersPath string, gap time.Duration) (*book, []string, error) {
	if gap < 0 || gap > maxGap {
		return nil, nil, altshiftErrors.NewWithTrace(
			fmt.Errorf("%w: the gap is %s, and must be from 0 to %s", altshiftErrors.ErrValidationError, gap, maxGap),
		)
	}

	if chaptersPath != "" {
		same, err := sameDestination(outPath, chaptersPath)
		if err != nil {
			return nil, nil, fmt.Errorf("same destination: %w", err)
		}
		if same {
			return nil, nil, altshiftErrors.NewWithTrace(
				fmt.Errorf("%w: the chapters file is the output file", altshiftErrors.ErrValidationError),
				chaptersPath,
			)
		}
	}

	audioOut, err := prepareOutput(sectionsFile, outPath)
	if err != nil {
		return nil, nil, fmt.Errorf("prepare output: %w", err)
	}
	b := &book{gap: gap, audio: audioOut}

	if chaptersPath != "" {
		if b.chapters, err = prepareOutput(sectionsFile, chaptersPath); err != nil {
			return nil, nil, errors.Join(fmt.Errorf("prepare output: %w", err), b.discard())
		}
	}

	if b.document, err = readDocument(sectionsFile); err != nil {
		return nil, nil, errors.Join(fmt.Errorf("read document: %w", err), b.discard())
	}

	chunks := make([]string, 0, len(b.document.Sections))
	for i, s := range b.document.Sections {
		sectionChunks := chunkText(s.Text, maxChunkBytes)
		if len(sectionChunks) == 0 {
			return nil, nil, errors.Join(altshiftErrors.NewWithTrace(empty_error.New("section text"), i+1, s.Title), b.discard())
		}
		b.ranges = append(b.ranges, [2]int{len(chunks), len(chunks) + len(sectionChunks)})
		chunks = append(chunks, sectionChunks...)
	}

	return b, chunks, nil
}

// seconds is d in seconds, to the millisecond.
func seconds(d time.Duration) float64 {
	return math.Round(d.Seconds()*1000) / 1000
}

// render joins the sections' audio into the MP3, its tag first, and lists the chapters as JSON.
func (b *book) render(audio [][]byte) ([]byte, []byte, error) {
	if len(audio) != b.ranges[len(b.ranges)-1][1] {
		return nil, nil, altshiftErrors.NewWithTrace(
			fmt.Errorf("%w: %d chunks of audio for %d chunks of text", altshiftErrors.ErrValidationError, len(audio), b.ranges[len(b.ranges)-1][1]),
		)
	}

	parts := make([][]byte, len(b.ranges))
	for i, r := range b.ranges {
		for _, chunk := range audio[r[0]:r[1]] {
			parts[i] = append(parts[i], chunk...)
		}
	}

	joined, err := mp3.Join(parts, b.gap)
	if err != nil {
		return nil, nil, fmt.Errorf("mp3 join: %w", err)
	}

	chapters := make([]*id3.Chapter, len(joined.Parts))
	list := &chapterList{Duration: seconds(joined.Duration), Chapters: make([]*chapterEntry, len(joined.Parts))}
	for i, span := range joined.Parts {
		title := b.document.Sections[i].Title
		chapters[i] = &id3.Chapter{Title: title, Start: span.Start, End: span.End}
		list.Chapters[i] = &chapterEntry{Title: title, Start: seconds(span.Start), End: seconds(span.End)}
	}

	tag, err := id3.Tag(b.document.Title, chapters)
	if err != nil {
		return nil, nil, fmt.Errorf("id3 tag: %w", err)
	}

	listJSON, err := json.Marshal(list, jsontext.WithIndent("  "))
	if err != nil {
		return nil, nil, altshiftErrors.NewWithTrace(fmt.Errorf("json marshal: %w", err))
	}

	return append(tag, joined.Data...), append(listJSON, '\n'), nil
}

// commit writes the MP3 and the chapters to their temporary files, and only once both are written puts them in place,
// one rename after the other, so that a failure or a cancellation while writing leaves both files as they were, and
// never a new MP3 beside an old run's chapters.
func (b *book) commit(ctx context.Context, audio [][]byte) error {
	if b == nil {
		return altshiftErrors.NewWithTrace(nil_error.New("book"))
	}

	mp3Data, listJSON, err := b.render(audio)
	if err != nil {
		return errors.Join(fmt.Errorf("render: %w", err), b.discard())
	}

	if err := b.audio.stage(ctx, [][]byte{mp3Data}); err != nil {
		return errors.Join(fmt.Errorf("output stage: %w", err), b.discard())
	}
	if b.chapters != nil {
		if err := b.chapters.stage(ctx, [][]byte{listJSON}); err != nil {
			return errors.Join(fmt.Errorf("chapters stage: %w", err), b.discard())
		}
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(err, b.discard())
	}

	if err := b.audio.place(); err != nil {
		return errors.Join(fmt.Errorf("output place: %w", err), b.discard())
	}
	if b.chapters != nil {
		// Only a rename stands between the two; should it fail, the MP3 is in place and the error says so.
		if err := b.chapters.place(); err != nil {
			return fmt.Errorf("chapters place: %w", err)
		}
	}

	return nil
}

// discard removes what commit has not put in place. It is safe to call more than once, and after commit.
func (b *book) discard() error {
	if b == nil {
		return nil
	}
	return errors.Join(b.audio.discard(), b.chapters.discard())
}
