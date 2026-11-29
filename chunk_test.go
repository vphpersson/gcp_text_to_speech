//nolint:gosmopolitan // Chinese and Japanese text is what the cases for full-width terminators and multi-byte runes test.
package main

import (
	"slices"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

func TestSentenceSpans(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		text     string
		expected []string
	}{
		{name: "empty", text: "", expected: nil},
		{name: "only spaces", text: " \n\t ", expected: nil},
		{name: "one sentence", text: "Hello world.", expected: []string{"Hello world."}},
		{name: "two sentences", text: "Hello. World!", expected: []string{"Hello. ", "World!"}},
		{name: "leading spaces", text: "  Hello. World", expected: []string{"Hello. ", "World"}},
		{name: "a decimal point", text: "Pi is 3.14 or so. Yes.", expected: []string{"Pi is 3.14 or so. ", "Yes."}},
		{name: "a closing quote", text: `He said "Stop." Then left.`, expected: []string{`He said "Stop." `, "Then left."}},
		{name: "a run of terminators", text: "Wait... What?! No.", expected: []string{"Wait... ", "What?! ", "No."}},
		{name: "full-width terminators", text: "今日は。明日は！", expected: []string{"今日は。", "明日は！"}},
		{name: "a full-width closer", text: "「はい。」次", expected: []string{"「はい。」", "次"}},
		{name: "a blank line ends no sentence", text: "Chapter One\n\nIt began.", expected: []string{"Chapter One\n\nIt began."}},
		{name: "a blank line after a full stop", text: "One.\n\nTwo.", expected: []string{"One.\n\n", "Two."}},
		{name: "a single line break", text: "No stop\nhere", expected: []string{"No stop\nhere"}},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			var got []string
			for _, span := range sentenceSpans(testCase.text) {
				got = append(got, testCase.text[span[0]:span[1]])
			}
			if !slices.Equal(got, testCase.expected) {
				t.Errorf("sentenceSpans(%q) = %q, want %q", testCase.text, got, testCase.expected)
			}
		})
	}
}

func TestChunkText(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name        string
		text        string
		maxChunk    int
		maxSentence int
		expected    []string
	}{
		{name: "empty", text: "", maxChunk: 4500, maxSentence: 900, expected: nil},
		{name: "only spaces", text: "\n\n", maxChunk: 4500, maxSentence: 900, expected: nil},
		{name: "leading spaces", text: strings.Repeat(" ", 50) + "Hello.", maxChunk: 20, maxSentence: 20, expected: []string{"Hello."}},
		{
			name:        "sentences packed into chunks",
			text:        "One. Two. Three. Four.",
			maxChunk:    10,
			maxSentence: 10,
			expected:    []string{"One. Two.", "Three.", "Four."},
		},
		{
			name:        "a long sentence split at a space",
			text:        "aaaa bbbb cccc dddd.",
			maxChunk:    100,
			maxSentence: 10,
			expected:    []string{"aaaa bbbb", "cccc dddd."},
		},
		{
			name:        "the sentence before a split one shares its first piece's chunk",
			text:        "Hi. aaaa bbbb cccc.",
			maxChunk:    100,
			maxSentence: 10,
			expected:    []string{"Hi. aaaa bbbb", "cccc."},
		},
		{
			name:        "the sentence after a split one shares its last piece's chunk",
			text:        "aaaa bbbb cccc. Next.",
			maxChunk:    100,
			maxSentence: 10,
			expected:    []string{"aaaa bbbb", "cccc. Next."},
		},
		{
			name:        "a closing quote stays with its full stop",
			text:        strings.Repeat("a", 20) + `." bbbbbbbbb.`,
			maxChunk:    100,
			maxSentence: 21,
			expected:    []string{strings.Repeat("a", 20), `." bbbbbbbbb.`},
		},
		{
			name:        "a heading is read with the sentence after it",
			text:        "Title\n\naaaa bbbb cccc.",
			maxChunk:    100,
			maxSentence: 10,
			expected:    []string{"Title", "aaaa bbbb", "cccc."},
		},
		{
			name:        "a clause break before a later space",
			text:        "aaaaaa, bb cccc dddd",
			maxChunk:    100,
			maxSentence: 12,
			expected:    []string{"aaaaaa,", "bb cccc dddd"},
		},
		{
			name:        "a comma inside a number is no clause break",
			text:        "aaaa 1,000,000,000",
			maxChunk:    100,
			maxSentence: 12,
			expected:    []string{"aaaa", "1,000,000,000"[:12], "0"},
		},
		{
			name:        "a line break before a later clause break",
			text:        "aaaaaa\nbb, cc dd ee",
			maxChunk:    100,
			maxSentence: 12,
			expected:    []string{"aaaaaa", "bb, cc dd ee"},
		},
		{
			name:        "no break at all",
			text:        "abcdefghijklmno",
			maxChunk:    100,
			maxSentence: 5,
			expected:    []string{"abcde", "fghij", "klmno"},
		},
		{
			name:        "a cut that would fall inside a rune",
			text:        "a日本語日本語",
			maxChunk:    100,
			maxSentence: 6,
			expected:    []string{"a日", "本語", "日本", "語"},
		},
		{
			name:        "a limit smaller than a rune",
			text:        "日本",
			maxChunk:    100,
			maxSentence: 1,
			expected:    []string{"日", "本"},
		},
		{name: "no limit at all", text: "ab", maxChunk: 0, maxSentence: 0, expected: []string{"a", "b"}},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got := chunkText(testCase.text, testCase.maxChunk, testCase.maxSentence)
			if !slices.Equal(got, testCase.expected) {
				t.Errorf("chunkText(%q, %d, %d) = %q, want %q", testCase.text, testCase.maxChunk, testCase.maxSentence, got, testCase.expected)
			}
		})
	}
}

func withoutSpace(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, text)
}

// longestUnpunctuated returns the most bytes of chunk, spaces aside at either end, that no terminator ends: the longest
// sentence the API can find in it, whatever it makes of spaces and line breaks. The closers after a terminator belong to
// the sentence it ends. It reads the text on its own, rather than through sentenceSpans, so as not to share its
// mistakes.
func longestUnpunctuated(chunk string) int {
	longest := 0
	start := 0
	runes := []rune(chunk)
	offset := 0
	for i := 0; i < len(runes); i++ {
		size := utf8.RuneLen(runes[i])
		offset += size
		if !isTerminator(runes[i]) {
			continue
		}
		for i+1 < len(runes) && (isTerminator(runes[i+1]) || isCloser(runes[i+1])) {
			i++
			offset += utf8.RuneLen(runes[i])
		}
		longest = max(longest, len(strings.TrimSpace(chunk[start:offset])))
		start = offset
	}

	return max(longest, len(strings.TrimSpace(chunk[start:])))
}

// TestChunkTextLongInputs checks, on texts of the size a book is chunked at, what every chunking must keep: chunks the
// API takes (non-empty, trimmed, valid UTF-8, under both limits), with nothing of the text lost or reordered.
func TestChunkTextLongInputs(t *testing.T) {
	t.Parallel()

	word := func(field string) bool { return field == "word" || field == "end." }

	testCases := []struct {
		name string
		text string
		// fieldOk, when set, must hold for every space-separated field of the chunks: a word cut in two fails it.
		fieldOk func(field string) bool
		// chunkEnd, when set, is what every chunk must end with: a chunk cut mid-sentence fails it.
		chunkEnd string
	}{
		{name: "prose", text: strings.Repeat("The quick brown fox jumps over the lazy dog. ", 500), chunkEnd: "."},
		{name: "text with no spaces, misaligned", text: "a" + strings.Repeat("日本語", 2000)},
		{name: "mixed-width text", text: "a" + strings.Repeat("界。", 1000), chunkEnd: "。"},
		{name: "full-width sentences", text: strings.Repeat("今日は良い天気です。", 500), chunkEnd: "。"},
		{
			name:    "words separated by line breaks",
			text:    strings.Repeat("abcdefghij\n", 1000),
			fieldOk: func(field string) bool { return field == "abcdefghij" },
		},
		{name: "one very long sentence", text: strings.Repeat("word ", 1000) + "end.", fieldOk: word},
		{name: "a heading before a long sentence", text: "Chapter One\n\n" + strings.Repeat("word ", 300) + "end.", fieldOk: func(field string) bool { return word(field) || field == "Chapter" || field == "One" }},
		{name: "unpunctuated lines between blank lines", text: strings.Repeat(strings.Repeat("x", 79)+"\n\n", 30)},
		{name: "a long sentence ending in a quote", text: strings.Repeat("a", 899) + `." ` + strings.Repeat("b", 899) + "."},
		{name: "a long full-width sentence ending in a closer", text: strings.Repeat("あ", 299) + "。」" + strings.Repeat("い", 299) + "。"},
		{name: "many leading spaces", text: strings.Repeat(" ", 5000) + "Hello."},
		{name: "a space before a long token", text: " " + strings.Repeat("x", 5000)},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			chunks := chunkText(testCase.text, maxChunkBytes, maxSentenceBytes)
			if len(chunks) == 0 {
				t.Fatal("no chunks")
			}

			for i, chunk := range chunks {
				switch {
				case chunk == "":
					t.Errorf("chunk %d is empty", i)
				case len(chunk) > maxChunkBytes:
					t.Errorf("chunk %d is %d bytes", i, len(chunk))
				case !utf8.ValidString(chunk):
					t.Errorf("chunk %d is not valid utf-8", i)
				case strings.TrimSpace(chunk) != chunk:
					t.Errorf("chunk %d is not trimmed", i)
				case testCase.chunkEnd != "" && !strings.HasSuffix(chunk, testCase.chunkEnd):
					t.Errorf("chunk %d ends mid-sentence: %q", i, chunk[max(len(chunk)-20, 0):])
				}

				if longest := longestUnpunctuated(chunk); longest > maxSentenceBytes {
					t.Errorf("chunk %d has %d bytes without a sentence's end", i, longest)
				}
			}

			if got, want := withoutSpace(strings.Join(chunks, "")), withoutSpace(testCase.text); got != want {
				t.Error("the chunks do not hold the text, in order")
			}

			if testCase.fieldOk != nil {
				for _, field := range strings.Fields(strings.Join(chunks, " ")) {
					if !testCase.fieldOk(field) {
						t.Errorf("a word was cut: %q", field)
						break
					}
				}
			}
		})
	}
}
