package main

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// maxChunkBytes keeps a request's text under the API's limit of 5000 bytes.
	maxChunkBytes = 4500
	// maxSentenceBytes keeps a sentence under the length past which the API refuses it as too long.
	maxSentenceBytes = 900
)

// piece is a span of the text that goes into a chunk whole. An open piece is part of a sentence too long to synthesize
// at once, ending before the sentence does, so nothing may follow it in the same request: the API would read the two
// as one sentence again.
type piece struct {
	start int
	end   int
	open  bool
}

// isTerminator says whether r ends a sentence.
func isTerminator(r rune) bool {
	switch r {
	case '.', '!', '?', '…', '‽', '。', '！', '？', '｡':
		return true
	}
	return false
}

// isFullWidthTerminator says whether r ends a sentence without a space after it, as in Chinese and Japanese.
func isFullWidthTerminator(r rune) bool {
	switch r {
	case '。', '！', '？', '｡':
		return true
	}
	return false
}

// isCloser says whether r closes a quotation or a parenthesis, which a sentence's end may carry after its terminator.
func isCloser(r rune) bool {
	switch r {
	case '"', '\'', '”', '’', '»', '›', ')', ']', '}', '」', '』', '）', '】', '〕':
		return true
	}
	return false
}

// isClauseBreak says whether r ends a clause when a space follows it.
func isClauseBreak(r rune) bool {
	switch r {
	case ',', ';', ':', '–':
		return true
	}
	return false
}

// isFullWidthClauseBreak says whether r ends a clause with no space after it.
func isFullWidthClauseBreak(r rune) bool {
	switch r {
	case '，', '、', '；', '：', '—':
		return true
	}
	return false
}

// skipSpace returns the offset of the first rune at or after i that is not a space.
func skipSpace(text string, i int) int {
	for i < len(text) {
		r, size := utf8.DecodeRuneInString(text[i:])
		if !unicode.IsSpace(r) {
			break
		}
		i += size
	}
	return i
}

// trimmedEnd returns end moved back past the spaces before it, though not past start.
func trimmedEnd(text string, start int, end int) int {
	for end > start {
		r, size := utf8.DecodeLastRuneInString(text[start:end])
		if !unicode.IsSpace(r) {
			break
		}
		end -= size
	}
	return end
}

// sentenceSpans splits text into its sentences, each span running from the sentence's first rune that is not a space
// to where the next one starts. A sentence ends after a terminator, and any terminators and closers following it, when a
// space or the end of the text comes next (a full-width terminator needs none).
//
// Only punctuation ends one, as the API's refusal of long sentences ("split them up with sentence ending punctuation")
// implies its own reading does: a heading, or lines of verse, separated by blank lines but not punctuated are one
// sentence to it, and are measured as one here.
func sentenceSpans(text string) [][2]int {
	var spans [][2]int
	start := skipSpace(text, 0)
	i := start
	for i < len(text) {
		r, size := utf8.DecodeRuneInString(text[i:])
		switch {
		case isTerminator(r):
			fullWidth := isFullWidthTerminator(r)
			j := i + size
			for j < len(text) {
				next, nextSize := utf8.DecodeRuneInString(text[j:])
				if !isTerminator(next) && !isCloser(next) {
					break
				}
				fullWidth = fullWidth || isFullWidthTerminator(next)
				j += nextSize
			}

			next := skipSpace(text, j)
			if fullWidth || next > j || j == len(text) {
				spans = append(spans, [2]int{start, next})
				start = next
			}
			i = next
		default:
			i += size
		}
	}
	if start < len(text) {
		spans = append(spans, [2]int{start, len(text)})
	}

	return spans
}

// breakPoint returns where to split window, the most of a sentence too long to synthesize that fits: at a line break,
// else after a clause, else at a space, whichever comes last in the latter half of the window, and failing those the
// last of any of them. It returns 0 when the window has none, for the caller to cut where the window ends.
func breakPoint(window string) int {
	var newline, clause, space int
	for i, r := range window {
		size := utf8.RuneLen(r)
		switch {
		case r == '\n':
			newline = i
		case isFullWidthClauseBreak(r):
			clause = i + size
		case isClauseBreak(r):
			if next, _ := utf8.DecodeRuneInString(window[i+size:]); unicode.IsSpace(next) {
				clause = i + size
			}
		case unicode.IsSpace(r):
			space = i
		}
	}

	half := len(window) / 2
	for _, candidate := range []int{newline, clause, space} {
		if candidate > 0 && candidate >= half {
			return candidate
		}
	}

	return max(newline, clause, space)
}

// tailStart returns where the run of terminators and closers that ends text[start:end] begins: end when there is none.
func tailStart(text string, start int, end int) int {
	for end > start {
		r, size := utf8.DecodeLastRuneInString(text[start:end])
		if !isTerminator(r) && !isCloser(r) {
			break
		}
		end -= size
	}
	return end
}

// splitSentence splits the sentence text[start:end], which starts and ends with a rune that is not a space, into pieces
// of at most limit bytes, each but the last open. Every cut falls between runes, and each piece holds at least one. No
// cut falls inside the punctuation that ends the sentence: a closing quote cut from its full stop would begin the next
// piece, and be read with the sentence after it as one.
func splitSentence(text string, start int, end int, limit int) []*piece {
	tail := tailStart(text, start, end)

	var pieces []*piece
	for end-start > limit {
		cut := start + max(limit, 0)
		for cut > start && !utf8.RuneStart(text[cut]) {
			cut--
		}
		if cut > tail && tail > start {
			cut = tail
		}
		if cut == start {
			_, size := utf8.DecodeRuneInString(text[start:])
			cut = start + size
		}

		split := breakPoint(text[start:cut])
		if split == 0 {
			split = cut - start
		}
		pieces = append(pieces, &piece{start: start, end: trimmedEnd(text, start, start+split), open: true})
		start = skipSpace(text, start+split)
	}
	if start < end {
		pieces = append(pieces, &piece{start: start, end: end})
	}

	return pieces
}

// chunkText splits text into the chunks the API is to synthesize one at a time: each at most maxChunk bytes, cut
// between sentences, with a sentence longer than maxSentence split at line, clause or word breaks into pieces that end
// their chunks. Chunks are trimmed, and none is empty; text holding nothing but spaces has none.
func chunkText(text string, maxChunk int, maxSentence int) []string {
	maxSentence = min(maxSentence, maxChunk)

	var chunks []string
	chunkStart, chunkEnd := -1, -1
	flush := func() {
		if chunkStart >= 0 {
			if chunk := strings.TrimSpace(text[chunkStart:chunkEnd]); chunk != "" {
				chunks = append(chunks, chunk)
			}
		}
		chunkStart = -1
	}

	for _, span := range sentenceSpans(text) {
		end := trimmedEnd(text, span[0], span[1])
		if end == span[0] {
			continue
		}

		for _, p := range splitSentence(text, span[0], end, maxSentence) {
			if chunkStart >= 0 && p.end-chunkStart > maxChunk {
				flush()
			}
			if chunkStart < 0 {
				chunkStart = p.start
			}
			chunkEnd = p.end
			if p.open {
				flush()
			}
		}
	}
	flush()

	return chunks
}
