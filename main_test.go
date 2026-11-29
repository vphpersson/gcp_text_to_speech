package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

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

			_, chunks, err := prepare(openFile(t, textPath), outPath)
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

			if got := readFile(t, textPath); got != testCase.text {
				t.Errorf("the text file now holds %q", got)
			}
			if !testCase.sameFile {
				if got := readFile(t, filepath.Join(dir, "out.mp3")); got != "old audio" {
					t.Errorf("the output file now holds %q", got)
				}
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
			path := filepath.Join(dir, "out.mp3")
			writeFile(t, path, "old audio")

			err := synthesize(context.Background(), testCase.client, []string{"One.", "Two."}, path, "v", "en-US", 2)
			if (err != nil) != testCase.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, testCase.wantErr)
			}
			if got := readFile(t, path); got != testCase.expected {
				t.Errorf("the output file holds %q, want %q", got, testCase.expected)
			}
			if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
				t.Errorf("the directory holds %d entries (%v)", len(entries), err)
			}
		})
	}
}
