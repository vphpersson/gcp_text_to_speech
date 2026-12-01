// Package id3 writes an ID3v2.4 tag naming an audio file's chapters, in the CHAP and CTOC frames of the ID3v2 Chapter
// Frame Addendum, which players read to list the chapters and seek to them.
package id3

import (
	"encoding/binary"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	altshiftErrors "github.com/altshiftab/utils_go/pkg/errors"
	"github.com/altshiftab/utils_go/pkg/errors/types/nil_error"
)

const (
	// MaxChapters is how many chapters a tag holds: a CTOC frame counts its entries in one byte.
	MaxChapters = 255
	// maxSize is the most a syncsafe integer holds.
	maxSize = 1<<28 - 1
	// encodingUTF8 is the text encoding byte for UTF-8.
	encodingUTF8 = 0x03
	// tocFlags marks the table of contents as the top-level one, its entries in order.
	tocFlags = 0x03
	// tocID is the element ID of the table of contents.
	tocID = "toc"
)

// Chapter is a chapter of an audio file.
type Chapter struct {
	// Title is the chapter's title; an empty one is left out of the tag.
	Title string
	Start time.Duration
	End   time.Duration
}

// syncsafe encodes size in four bytes of seven bits each, as ID3v2.4 encodes sizes.
func syncsafe(size int) ([]byte, error) {
	if size < 0 || size > maxSize {
		return nil, altshiftErrors.NewWithTrace(
			fmt.Errorf("%w: a size of %d is beyond what ID3v2 holds", altshiftErrors.ErrValidationError, size),
		)
	}
	return []byte{byte(size >> 21 & 0x7f), byte(size >> 14 & 0x7f), byte(size >> 7 & 0x7f), byte(size & 0x7f)}, nil
}

// frame encodes a frame: its ID, its size, no flags, and its body.
func frame(id string, body []byte) ([]byte, error) {
	size, err := syncsafe(len(body))
	if err != nil {
		return nil, fmt.Errorf("syncsafe: %w", err)
	}

	encoded := make([]byte, 0, 10+len(body))
	encoded = append(encoded, id...)
	encoded = append(encoded, size...)
	encoded = append(encoded, 0, 0)
	return append(encoded, body...), nil
}

// CheckText refuses text a tag cannot hold as a title: text that is not UTF-8, or that holds a NUL, which ID3v2.4
// reads as a separator of values. name says which text it is, in the error.
func CheckText(name string, text string) error {
	if !utf8.ValidString(text) {
		return altshiftErrors.NewWithTrace(fmt.Errorf("%w: the %s is not utf-8", altshiftErrors.ErrValidationError, name), text)
	}
	if strings.ContainsRune(text, 0) {
		return altshiftErrors.NewWithTrace(fmt.Errorf("%w: the %s holds a NUL", altshiftErrors.ErrValidationError, name), text)
	}
	return nil
}

// titleFrame encodes a TIT2 frame of title.
func titleFrame(title string) ([]byte, error) {
	return frame("TIT2", append([]byte{encodingUTF8}, title...))
}

// milliseconds encodes d in milliseconds, as a chapter's times are.
func milliseconds(d time.Duration) ([]byte, error) {
	ms := d.Milliseconds()
	if ms < 0 || ms > math.MaxUint32 {
		return nil, altshiftErrors.NewWithTrace(
			fmt.Errorf("%w: a time of %s is beyond what a chapter holds", altshiftErrors.ErrValidationError, d),
		)
	}
	return binary.BigEndian.AppendUint32(nil, uint32(ms)), nil
}

// chapterFrame encodes a CHAP frame of the chapter, under elementID.
func chapterFrame(elementID string, chapter *Chapter) ([]byte, error) {
	body := append([]byte(elementID), 0)
	for _, d := range []time.Duration{chapter.Start, chapter.End} {
		encoded, err := milliseconds(d)
		if err != nil {
			return nil, fmt.Errorf("milliseconds: %w", err)
		}
		body = append(body, encoded...)
	}
	// The byte offsets are not given: players go by the times.
	body = append(body, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff)

	if chapter.Title != "" {
		title, err := titleFrame(chapter.Title)
		if err != nil {
			return nil, fmt.Errorf("title frame: %w", err)
		}
		body = append(body, title...)
	}

	return frame("CHAP", body)
}

// Tag returns an ID3v2.4 tag holding the title, if there is one, and the chapters, in order, as CHAP frames under one
// top-level, ordered CTOC frame. The chapters must follow one another without overlapping, and be at most MaxChapters.
// With neither a title nor chapters there is nothing to tag, and Tag returns nothing.
func Tag(title string, chapters []*Chapter) ([]byte, error) {
	if err := CheckText("title", title); err != nil {
		return nil, err
	}
	if len(chapters) > MaxChapters {
		return nil, altshiftErrors.NewWithTrace(
			fmt.Errorf("%w: %d chapters, more than the %d a tag holds", altshiftErrors.ErrValidationError, len(chapters), MaxChapters),
		)
	}

	var frames []byte
	if title != "" {
		encoded, err := titleFrame(title)
		if err != nil {
			return nil, fmt.Errorf("title frame: %w", err)
		}
		frames = append(frames, encoded...)
	}

	if len(chapters) > 0 {
		elementIDs := make([]string, len(chapters))
		chapterFrames := make([]byte, 0)
		var previousEnd time.Duration
		for i, chapter := range chapters {
			if chapter == nil {
				return nil, altshiftErrors.NewWithTrace(nil_error.New("chapter"), i+1)
			}
			if err := CheckText("chapter title", chapter.Title); err != nil {
				return nil, err
			}
			if chapter.Start < previousEnd || chapter.End < chapter.Start {
				return nil, altshiftErrors.NewWithTrace(
					fmt.Errorf(
						"%w: chapter %d, %s to %s, is out of order",
						altshiftErrors.ErrValidationError, i+1, chapter.Start, chapter.End,
					),
				)
			}
			previousEnd = chapter.End

			elementIDs[i] = "ch" + strconv.Itoa(i)
			encoded, err := chapterFrame(elementIDs[i], chapter)
			if err != nil {
				return nil, fmt.Errorf("chapter frame: %w", err)
			}
			chapterFrames = append(chapterFrames, encoded...)
		}

		toc := append([]byte(tocID), 0, tocFlags, byte(len(chapters))) //nolint:gosec // at most MaxChapters, checked above
		for _, id := range elementIDs {
			toc = append(append(toc, id...), 0)
		}
		encoded, err := frame("CTOC", toc)
		if err != nil {
			return nil, fmt.Errorf("frame: %w", err)
		}
		frames = append(append(frames, encoded...), chapterFrames...)
	}

	// A tag holds at least one frame: with nothing to say, there is no tag.
	if len(frames) == 0 {
		return nil, nil
	}

	size, err := syncsafe(len(frames))
	if err != nil {
		return nil, fmt.Errorf("syncsafe: %w", err)
	}

	tag := make([]byte, 0, 10+len(frames))
	tag = append(tag, "ID3"...)
	// version 2.4.0, no flags
	tag = append(tag, 4, 0, 0)
	tag = append(tag, size...)
	return append(tag, frames...), nil
}
