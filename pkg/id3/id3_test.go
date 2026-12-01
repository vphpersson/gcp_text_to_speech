package id3

import (
	"bytes"
	"encoding/binary"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	altshiftErrors "github.com/altshiftab/utils_go/pkg/errors"
)

// readChapter is a chapter as read back from a tag.
type readChapter struct {
	id    string
	title string
	start uint32
	end   uint32
}

// readTag is what a tag holds, as read back.
type readTag struct {
	title    string
	tocIDs   []string
	tocFlags byte
	chapters []*readChapter
}

func readSize(t *testing.T, data []byte) int {
	t.Helper()

	size := 0
	for _, b := range data[:4] {
		if b&0x80 != 0 {
			t.Fatalf("a size byte %#x is not syncsafe", b)
		}
		size = size<<7 | int(b)
	}
	return size
}

// readFrames reads frames until data ends, calling handle with each one's ID and body.
func readFrames(t *testing.T, data []byte, handle func(id string, body []byte)) {
	t.Helper()

	for len(data) > 0 {
		if len(data) < 10 {
			t.Fatalf("%d bytes left, too few for a frame", len(data))
		}
		id := string(data[:4])
		size := readSize(t, data[4:8])
		if flags := data[8:10]; flags[0] != 0 || flags[1] != 0 {
			t.Errorf("frame %s has flags %v", id, flags)
		}
		if 10+size > len(data) {
			t.Fatalf("frame %s of %d bytes runs past the end", id, size)
		}
		handle(id, data[10:10+size])
		data = data[10+size:]
	}
}

// cString reads a NUL-terminated string from the start of data, and returns what follows it.
func cString(t *testing.T, data []byte) (string, []byte) {
	t.Helper()

	end := bytes.IndexByte(data, 0)
	if end < 0 {
		t.Fatalf("no NUL ends the string")
	}
	return string(data[:end]), data[end+1:]
}

func readTitle(t *testing.T, body []byte) string {
	t.Helper()

	if body[0] != encodingUTF8 {
		t.Fatalf("text encoding %#x, want UTF-8", body[0])
	}
	return string(body[1:])
}

// parse reads a tag back, independently of how Tag writes it.
func parse(t *testing.T, tag []byte) *readTag {
	t.Helper()

	if len(tag) < 10 || string(tag[:3]) != "ID3" {
		t.Fatalf("no ID3 header")
	}
	if tag[3] != 4 || tag[4] != 0 || tag[5] != 0 {
		t.Fatalf("version %d.%d, flags %#x; want 4.0, no flags", tag[3], tag[4], tag[5])
	}
	if size := readSize(t, tag[6:10]); size != len(tag)-10 {
		t.Fatalf("the header says %d bytes, and %d follow", size, len(tag)-10)
	}

	read := &readTag{}
	readFrames(t, tag[10:], func(id string, body []byte) {
		switch id {
		case "TIT2":
			read.title = readTitle(t, body)
		case "CTOC":
			elementID, rest := cString(t, body)
			if elementID != tocID {
				t.Errorf("table of contents %q", elementID)
			}
			read.tocFlags = rest[0]
			count := int(rest[1])
			rest = rest[2:]
			for range count {
				var child string
				child, rest = cString(t, rest)
				read.tocIDs = append(read.tocIDs, child)
			}
			if len(rest) != 0 {
				t.Errorf("%d bytes follow the table of contents' entries", len(rest))
			}
		case "CHAP":
			elementID, rest := cString(t, body)
			chapter := &readChapter{id: elementID, start: binary.BigEndian.Uint32(rest), end: binary.BigEndian.Uint32(rest[4:])}
			if offsets := rest[8:16]; !bytes.Equal(offsets, bytes.Repeat([]byte{0xff}, 8)) {
				t.Errorf("chapter %s gives byte offsets %v", elementID, offsets)
			}
			readFrames(t, rest[16:], func(subID string, subBody []byte) {
				if subID != "TIT2" {
					t.Errorf("chapter %s holds a %s frame", elementID, subID)
				}
				chapter.title = readTitle(t, subBody)
			})
			read.chapters = append(read.chapters, chapter)
		default:
			t.Errorf("an unexpected %s frame", id)
		}
	})

	return read
}

func TestTag(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("a", 300)
	manyChapters := make([]*Chapter, MaxChapters)
	for i := range manyChapters {
		manyChapters[i] = &Chapter{Title: "c", Start: time.Duration(i) * time.Second, End: time.Duration(i+1) * time.Second}
	}

	testCases := []struct {
		name     string
		title    string
		chapters []*Chapter
		expected *readTag
		wantErr  error
	}{
		{
			name:  "a title and two chapters",
			title: "The Peloponnesian War",
			chapters: []*Chapter{
				{Title: "Preface", Start: 0, End: 90500 * time.Millisecond},
				{Title: "Thucydides’ Beliefs", Start: 92500 * time.Millisecond, End: 200 * time.Second},
			},
			expected: &readTag{
				title:    "The Peloponnesian War",
				tocFlags: 0x03,
				tocIDs:   []string{"ch0", "ch1"},
				chapters: []*readChapter{
					{id: "ch0", title: "Preface", start: 0, end: 90500},
					{id: "ch1", title: "Thucydides’ Beliefs", start: 92500, end: 200000},
				},
			},
		},
		{
			name:     "chapters and no title",
			chapters: []*Chapter{{Title: "One", Start: 0, End: time.Second}},
			expected: &readTag{tocFlags: 0x03, tocIDs: []string{"ch0"}, chapters: []*readChapter{{id: "ch0", title: "One", end: 1000}}},
		},
		{
			name:     "a chapter without a title",
			chapters: []*Chapter{{Start: 0, End: time.Second}},
			expected: &readTag{tocFlags: 0x03, tocIDs: []string{"ch0"}, chapters: []*readChapter{{id: "ch0", end: 1000}}},
		},
		{
			name:     "a title past 127 bytes, whose size needs a second syncsafe byte",
			title:    long,
			expected: &readTag{title: long},
		},
		{name: "nothing", expected: nil},
		{name: "as many chapters as a tag holds", chapters: manyChapters},
		{
			name:     "a chapter starting where the one before ends",
			chapters: []*Chapter{{Start: 0, End: time.Second}, {Start: time.Second, End: time.Second}},
		},
		{name: "a chapter too many", chapters: append(slices.Clone(manyChapters), &Chapter{}), wantErr: altshiftErrors.ErrValidationError},
		{
			name:     "overlapping chapters",
			chapters: []*Chapter{{Start: 0, End: 2 * time.Second}, {Start: time.Second, End: 3 * time.Second}},
			wantErr:  altshiftErrors.ErrValidationError,
		},
		{name: "a chapter ending before it starts", chapters: []*Chapter{{Start: 2 * time.Second, End: time.Second}}, wantErr: altshiftErrors.ErrValidationError},
		{name: "a negative time", chapters: []*Chapter{{Start: -time.Second, End: time.Second}}, wantErr: altshiftErrors.ErrValidationError},
		{name: "a time past what a chapter holds", chapters: []*Chapter{{Start: 0, End: 50 * 24 * time.Hour}}, wantErr: altshiftErrors.ErrValidationError},
		{name: "a title that is not utf-8", title: "caf\xe9", wantErr: altshiftErrors.ErrValidationError},
		{name: "a chapter title with a NUL", chapters: []*Chapter{{Title: "a\x00b", End: time.Second}}, wantErr: altshiftErrors.ErrValidationError},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			tag, err := Tag(testCase.title, testCase.chapters)
			if testCase.wantErr != nil {
				if !errors.Is(err, testCase.wantErr) {
					t.Fatalf("err = %v, want %v", err, testCase.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if testCase.title == "" && len(testCase.chapters) == 0 {
				if len(tag) != 0 {
					t.Errorf("a tag of %d bytes, with nothing to say", len(tag))
				}
				return
			}

			read := parse(t, tag)
			if len(read.chapters) != len(testCase.chapters) {
				t.Fatalf("%d chapters read back, want %d", len(read.chapters), len(testCase.chapters))
			}
			if testCase.expected == nil {
				return
			}
			if read.title != testCase.expected.title || read.tocFlags != testCase.expected.tocFlags ||
				!slices.Equal(read.tocIDs, testCase.expected.tocIDs) ||
				!slices.EqualFunc(read.chapters, testCase.expected.chapters, func(a, b *readChapter) bool { return *a == *b }) {
				t.Errorf("read back %+v, want %+v", *read, *testCase.expected)
			}
		})
	}
}

func TestTag_NilChapter(t *testing.T) {
	t.Parallel()

	if _, err := Tag("", []*Chapter{nil}); err == nil {
		t.Error("expected an error for a nil chapter")
	}
}
