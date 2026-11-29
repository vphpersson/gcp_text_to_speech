package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	altshiftErrors "github.com/altshiftab/utils_go/pkg/errors"
)

func writeFile(t *testing.T, path string, content string) {
	t.Helper()

	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()

	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(content)
}

func openFile(t *testing.T, path string) *os.File {
	t.Helper()

	file, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	t.Cleanup(func() { _ = file.Close() })
	return file
}

func dirEntries(t *testing.T, dir string) []string {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func TestOutputPath(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name string
		// setup makes what the case needs in dir, beside dir/in.txt, and returns the output path to ask for and the
		// path expected back.
		setup   func(t *testing.T, dir string) (string, string)
		wantErr bool
	}{
		{
			name: "a new file",
			setup: func(_ *testing.T, dir string) (string, string) {
				return filepath.Join(dir, "out.mp3"), filepath.Join(dir, "out.mp3")
			},
		},
		{
			name: "an existing other file",
			setup: func(t *testing.T, dir string) (string, string) {
				writeFile(t, filepath.Join(dir, "out.mp3"), "old audio")
				return filepath.Join(dir, "out.mp3"), filepath.Join(dir, "out.mp3")
			},
		},
		{
			name: "a link to another file",
			setup: func(t *testing.T, dir string) (string, string) {
				writeFile(t, filepath.Join(dir, "target.mp3"), "old audio")
				if err := os.Symlink("target.mp3", filepath.Join(dir, "link.mp3")); err != nil {
					t.Fatalf("symlink: %v", err)
				}
				return filepath.Join(dir, "link.mp3"), filepath.Join(dir, "target.mp3")
			},
		},
		{
			name:    "the text file",
			setup:   func(_ *testing.T, dir string) (string, string) { return filepath.Join(dir, "in.txt"), "" },
			wantErr: true,
		},
		{
			name: "the text file by another path",
			setup: func(_ *testing.T, dir string) (string, string) {
				return filepath.Join(dir, ".", "sub", "..", "in.txt"), ""
			},
			wantErr: true,
		},
		{
			name: "a link to the text file",
			setup: func(t *testing.T, dir string) (string, string) {
				if err := os.Symlink("in.txt", filepath.Join(dir, "link.mp3")); err != nil {
					t.Fatalf("symlink: %v", err)
				}
				return filepath.Join(dir, "link.mp3"), ""
			},
			wantErr: true,
		},
		{
			name: "a hard link to the text file",
			setup: func(t *testing.T, dir string) (string, string) {
				if err := os.Link(filepath.Join(dir, "in.txt"), filepath.Join(dir, "hard.mp3")); err != nil {
					t.Fatalf("link: %v", err)
				}
				return filepath.Join(dir, "hard.mp3"), ""
			},
			wantErr: true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatalf("eval symlinks: %v", err)
			}
			if err := os.Mkdir(filepath.Join(dir, "sub"), 0o700); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			writeFile(t, filepath.Join(dir, "in.txt"), "Hello.")
			outPath, expected := testCase.setup(t, dir)

			got, err := outputPath(openFile(t, filepath.Join(dir, "in.txt")), outPath)
			if testCase.wantErr {
				if !errors.Is(err, altshiftErrors.ErrValidationError) {
					t.Errorf("err = %v, want a validation error", err)
				}
			} else if err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			if got != expected {
				t.Errorf("path = %q, want %q", got, expected)
			}
			if content := readFile(t, filepath.Join(dir, "in.txt")); content != "Hello." {
				t.Errorf("the text file now holds %q", content)
			}
		})
	}
}

func TestWriteAudio(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		existing string
		audio    [][]byte
		expected string
	}{
		{name: "a new file", audio: [][]byte{[]byte("ab"), []byte("cd")}, expected: "abcd"},
		{name: "over an existing file", existing: "old audio, longer than the new", audio: [][]byte{[]byte("new")}, expected: "new"},
		{name: "no audio", audio: nil, expected: ""},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			path := filepath.Join(dir, "out.mp3")
			var previous *os.File
			if testCase.existing != "" {
				writeFile(t, path, testCase.existing)
				previous = openFile(t, path)
			}

			if err := writeAudio(path, testCase.audio); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			// The new file takes the old one's place rather than being written into it, so that a run failing midway
			// leaves the old one whole: what had it open still reads it.
			if previous != nil {
				if content, err := io.ReadAll(previous); err != nil || string(content) != testCase.existing {
					t.Errorf("the replaced file reads %q (%v), want %q", content, err, testCase.existing)
				}
			}
			if got := readFile(t, path); got != testCase.expected {
				t.Errorf("content = %q, want %q", got, testCase.expected)
			}
			if names := dirEntries(t, dir); !slices.Equal(names, []string{"out.mp3"}) {
				t.Errorf("the directory holds %q", names)
			}
		})
	}
}

func TestWriteAudio_Failure(t *testing.T) {
	t.Parallel()

	// A directory where the file is to go: the rename over it fails once everything is written.
	dir := t.TempDir()
	path := filepath.Join(dir, "out.mp3")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	writeFile(t, filepath.Join(path, "kept"), "kept")

	if err := writeAudio(path, [][]byte{[]byte("audio")}); err == nil {
		t.Fatal("expected an error")
	}
	if names := dirEntries(t, dir); !slices.Equal(names, []string{"out.mp3"}) {
		t.Errorf("the directory holds %q: the temporary file was left", names)
	}
	if got := readFile(t, filepath.Join(path, "kept")); got != "kept" {
		t.Errorf("what was there before now holds %q", got)
	}

	if err := writeAudio(filepath.Join(dir, "missing", "out.mp3"), nil); err == nil {
		t.Error("expected an error for a directory that does not exist")
	}
}
