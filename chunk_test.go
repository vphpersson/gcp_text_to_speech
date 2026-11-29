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
		{name: "a blank line", text: "Chapter One\n\nIt began.", expected: []string{"Chapter One\n\n", "It began."}},
		{name: "a blank line holding spaces", text: "One\n  \r\nTwo", expected: []string{"One\n  \r\n", "Two"}},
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
		name     string
		text     string
		limit    int
		expected []string
	}{
		{name: "empty", text: "", limit: 900, expected: nil},
		{name: "only spaces", text: "\n\n", limit: 900, expected: nil},
		{name: "leading spaces", text: strings.Repeat(" ", 50) + "Hello.", limit: 20, expected: []string{"Hello."}},
		{
			name:     "sentences packed into chunks",
			text:     "One. Two. Three. Four.",
			limit:    10,
			expected: []string{"One. Two.", "Three.", "Four."},
		},
		{
			name:     "a long sentence split at a space",
			text:     "aaaa bbbb cccc dddd.",
			limit:    10,
			expected: []string{"aaaa bbbb", "cccc dddd."},
		},
		{
			name:     "a piece of a split sentence packs with the sentence before it",
			text:     "Hi. aaaa bbbb cccc.",
			limit:    13,
			expected: []string{"Hi. aaaa bbbb", "cccc."},
		},
		{
			name:     "a piece of a split sentence packs with the sentence after it",
			text:     "aaaa bbbb cccc. Next.",
			limit:    12,
			expected: []string{"aaaa bbbb", "cccc. Next."},
		},
		{
			name:     "a closing quote stays with its full stop",
			text:     strings.Repeat("a", 20) + `." bbbbbbbbb.`,
			limit:    21,
			expected: []string{strings.Repeat("a", 20), `." bbbbbbbbb.`},
		},
		{
			name:     "a chunk ends at a paragraph rather than inside its sentence",
			text:     "Title\n\naaaa bbbb cccc.",
			limit:    16,
			expected: []string{"Title", "aaaa bbbb cccc."},
		},
		{
			name:     "a clause break before a later space",
			text:     "aaaaaa, bb cccc dddd",
			limit:    12,
			expected: []string{"aaaaaa,", "bb cccc dddd"},
		},
		{
			name:     "a comma inside a number is no clause break",
			text:     "aaaa 1,000,000,000",
			limit:    12,
			expected: []string{"aaaa", "1,000,000,000"[:12], "0"},
		},
		{
			name:     "a line break before a later clause break",
			text:     "aaaaaa\nbb, cc dd ee",
			limit:    12,
			expected: []string{"aaaaaa", "bb, cc dd ee"},
		},
		{
			name:     "no break at all",
			text:     "abcdefghijklmno",
			limit:    5,
			expected: []string{"abcde", "fghij", "klmno"},
		},
		{
			name:     "a cut that would fall inside a rune",
			text:     "a日本語日本語",
			limit:    6,
			expected: []string{"a日", "本語", "日本", "語"},
		},
		{
			name:     "a limit smaller than a rune",
			text:     "日本",
			limit:    1,
			expected: []string{"日", "本"},
		},
		{name: "no limit at all", text: "ab", limit: 0, expected: []string{"a", "b"}},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got := chunkText(testCase.text, testCase.limit)
			if !slices.Equal(got, testCase.expected) {
				t.Errorf("chunkText(%q, %d) = %q, want %q", testCase.text, testCase.limit, got, testCase.expected)
			}
		})
	}
}

func startsWithCloser(chunk string) bool {
	r, _ := utf8.DecodeRuneInString(chunk)
	return isCloser(r)
}

func withoutSpace(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, text)
}

// TestChunkTextLongInputs checks, on texts of the size a book is chunked at, what every chunking must keep: chunks the
// API takes (non-empty, trimmed, valid UTF-8, under the limit), with nothing of the text lost or reordered.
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
		// Cut at the limit between the full stop and the closer after it, but for splitSentence keeping them together.
		{name: "a long sentence ending in a quote", text: strings.Repeat("a", maxChunkBytes-1) + `." ` + strings.Repeat("b", maxChunkBytes-1) + "."},
		{name: "a long full-width sentence ending in a closer", text: strings.Repeat("あ", (maxChunkBytes-5)/3) + "。」" + strings.Repeat("い", 100) + "。"},
		{
			// The kind of text the API read as one sentence past the paragraph's end and the initials.
			name: "paragraphs of sentences with initials",
			text: strings.Repeat("It was there that the historian was first praised. B. G. Niebuhr, often called the first modern historian, "+
				"praised him; and L. Von Ranke admired him at the end of his life, as T. B. Macaulay did.\n\n", 40),
			chunkEnd: ".",
		},
		{name: "many leading spaces", text: strings.Repeat(" ", 5000) + "Hello."},
		{name: "a space before a long token", text: " " + strings.Repeat("x", 5000)},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			chunks := chunkText(testCase.text, maxChunkBytes)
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
				case startsWithCloser(chunk):
					t.Errorf("chunk %d begins with what closes the sentence before it: %q", i, chunk[:min(len(chunk), 20)])
				case testCase.chunkEnd != "" && !strings.HasSuffix(chunk, testCase.chunkEnd):
					t.Errorf("chunk %d ends mid-sentence: %q", i, chunk[max(len(chunk)-20, 0):])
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
