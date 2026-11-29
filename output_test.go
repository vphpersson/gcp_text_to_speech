package main

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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

func fileMode(t *testing.T, path string) fs.FileMode {
	t.Helper()

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return info.Mode().Perm()
}

// TestPrepareOutput prepares an output and commits audio to it, in a directory holding in.txt ("Hello.").
func TestPrepareOutput(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name string
		// setup makes what the case needs in dir and returns the -o to give.
		setup func(t *testing.T, dir string) string
		// written is the file, relative to dir, the audio is to end up in; "" when prepareOutput is to refuse.
		written string
		// mode is what written's mode is to be.
		mode fs.FileMode
		// wantValidation asks for the refusal to be a validation error.
		wantValidation bool
	}{
		{
			name:    "a new file",
			setup:   func(_ *testing.T, dir string) string { return filepath.Join(dir, "out.mp3") },
			written: "out.mp3",
			mode:    newFileMode,
		},
		{
			name: "an existing file keeps its mode",
			setup: func(t *testing.T, dir string) string {
				writeFile(t, filepath.Join(dir, "out.mp3"), "old audio")
				if err := os.Chmod(filepath.Join(dir, "out.mp3"), 0o644); err != nil {
					t.Fatalf("chmod: %v", err)
				}
				return filepath.Join(dir, "out.mp3")
			},
			written: "out.mp3",
			mode:    0o644,
		},
		{
			name: "a link to another file",
			setup: func(t *testing.T, dir string) string {
				writeFile(t, filepath.Join(dir, "target.mp3"), "old audio")
				if err := os.Symlink("target.mp3", filepath.Join(dir, "link.mp3")); err != nil {
					t.Fatalf("symlink: %v", err)
				}
				return filepath.Join(dir, "link.mp3")
			},
			written: "target.mp3",
			mode:    newFileMode,
		},
		{
			name: "a link to a file not there yet",
			setup: func(t *testing.T, dir string) string {
				if err := os.Symlink("target.mp3", filepath.Join(dir, "link.mp3")); err != nil {
					t.Fatalf("symlink: %v", err)
				}
				return filepath.Join(dir, "link.mp3")
			},
			written: "target.mp3",
			mode:    newFileMode,
		},
		{
			name: "a link to a link to a file not there yet",
			setup: func(t *testing.T, dir string) string {
				if err := os.Symlink("target.mp3", filepath.Join(dir, "second.mp3")); err != nil {
					t.Fatalf("symlink: %v", err)
				}
				if err := os.Symlink(filepath.Join(dir, "second.mp3"), filepath.Join(dir, "link.mp3")); err != nil {
					t.Fatalf("symlink: %v", err)
				}
				return filepath.Join(dir, "link.mp3")
			},
			written: "target.mp3",
			mode:    newFileMode,
		},
		{
			name: "a loop of links",
			setup: func(t *testing.T, dir string) string {
				if err := os.Symlink("b.mp3", filepath.Join(dir, "a.mp3")); err != nil {
					t.Fatalf("symlink: %v", err)
				}
				if err := os.Symlink("a.mp3", filepath.Join(dir, "b.mp3")); err != nil {
					t.Fatalf("symlink: %v", err)
				}
				return filepath.Join(dir, "a.mp3")
			},
		},
		{
			name:  "a directory that does not exist",
			setup: func(_ *testing.T, dir string) string { return filepath.Join(dir, "missing", "out.mp3") },
		},
		{
			name: "a directory",
			setup: func(t *testing.T, dir string) string {
				if err := os.Mkdir(filepath.Join(dir, "out.mp3"), 0o700); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
				return filepath.Join(dir, "out.mp3")
			},
			wantValidation: true,
		},
		{
			name:           "the text file",
			setup:          func(_ *testing.T, dir string) string { return filepath.Join(dir, "in.txt") },
			wantValidation: true,
		},
		{
			name:           "the text file by another path",
			setup:          func(_ *testing.T, dir string) string { return filepath.Join(dir, ".", "sub", "..", "in.txt") },
			wantValidation: true,
		},
		{
			name: "a link to the text file",
			setup: func(t *testing.T, dir string) string {
				if err := os.Symlink("in.txt", filepath.Join(dir, "link.mp3")); err != nil {
					t.Fatalf("symlink: %v", err)
				}
				return filepath.Join(dir, "link.mp3")
			},
			wantValidation: true,
		},
		{
			name: "a hard link to the text file",
			setup: func(t *testing.T, dir string) string {
				if err := os.Link(filepath.Join(dir, "in.txt"), filepath.Join(dir, "hard.mp3")); err != nil {
					t.Fatalf("link: %v", err)
				}
				return filepath.Join(dir, "hard.mp3")
			},
			wantValidation: true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			if err := os.Mkdir(filepath.Join(dir, "sub"), 0o700); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			writeFile(t, filepath.Join(dir, "in.txt"), "Hello.")
			outPath := testCase.setup(t, dir)
			before := dirEntries(t, dir)

			out, err := prepareOutput(openFile(t, filepath.Join(dir, "in.txt")), outPath)
			if testCase.written == "" {
				if err == nil {
					t.Fatal("expected an error")
				}
				if testCase.wantValidation && !errors.Is(err, altshiftErrors.ErrValidationError) {
					t.Errorf("err = %v, want a validation error", err)
				}
				if after := dirEntries(t, dir); !slices.Equal(after, before) {
					t.Errorf("the directory went from %q to %q", before, after)
				}
				if content := readFile(t, filepath.Join(dir, "in.txt")); content != "Hello." {
					t.Errorf("the text file now holds %q", content)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if err := out.commit(context.Background(), [][]byte{[]byte("ab"), []byte("cd")}); err != nil {
				t.Fatalf("commit: %v", err)
			}
			written := filepath.Join(dir, testCase.written)
			if got := readFile(t, written); got != "abcd" {
				t.Errorf("%s holds %q, want %q", testCase.written, got, "abcd")
			}
			if got := fileMode(t, written); got != testCase.mode {
				t.Errorf("%s has mode %o, want %o", testCase.written, got, testCase.mode)
			}
			for _, name := range dirEntries(t, dir) {
				if filepath.Ext(name) == ".tmp" {
					t.Errorf("a temporary file was left: %s", name)
				}
			}
			if info, err := os.Lstat(outPath); err == nil && outPath != written && info.Mode()&fs.ModeSymlink == 0 {
				t.Errorf("the link %s was replaced", outPath)
			}
			if err := out.discard(); err != nil {
				t.Errorf("discard after commit: %v", err)
			}
			if got := readFile(t, written); got != "abcd" {
				t.Errorf("discard after commit undid it: %q", got)
			}
		})
	}
}

func TestPrepareOutput_ReadOnlyDirectory(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory all the same")
	}

	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "in.txt"), "Hello.")
	readOnly := filepath.Join(dir, "read-only")
	if err := os.Mkdir(readOnly, 0o500); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(readOnly, 0o700) })

	if _, err := prepareOutput(openFile(t, filepath.Join(dir, "in.txt")), filepath.Join(readOnly, "out.mp3")); err == nil {
		t.Error("expected an error")
	}
}

// TestPrepareOutput_InPlace writes to what cannot be replaced: a pipe, here, as /dev/stdout is when piped.
func TestPrepareOutput_InPlace(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "in.txt"), "Hello.")

	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	t.Cleanup(func() { _ = reader.Close(); _ = writer.Close() })

	// The pipe's write end by the path the kernel gives it, as /dev/stdout leads to.
	pipePath := filepath.Join("/proc/self/fd", strconv.Itoa(int(writer.Fd())))
	if _, err := os.Stat(pipePath); err != nil {
		t.Skipf("no /proc: %v", err)
	}

	out, err := prepareOutput(openFile(t, filepath.Join(dir, "in.txt")), pipePath)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !out.inPlace {
		t.Error("the pipe is not written in place")
	}

	done := make(chan string)
	go func() {
		content, _ := io.ReadAll(reader)
		done <- string(content)
	}()

	if err := out.commit(context.Background(), [][]byte{[]byte("ab"), []byte("cd")}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	_ = writer.Close()
	if got := <-done; got != "abcd" {
		t.Errorf("the pipe carried %q, want %q", got, "abcd")
	}
	if names := dirEntries(t, dir); !slices.Equal(names, []string{"in.txt"}) {
		t.Errorf("the directory holds %q", names)
	}
}

// TestCommit_Failure checks that a commit that fails leaves what was there before, and no temporary file.
func TestCommit_Failure(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name string
		// spoil makes the commit fail, given the prepared output and its directory.
		spoil  func(t *testing.T, out *output, dir string) context.Context
		wantIs error
	}{
		{
			name: "cancelled",
			spoil: func(*testing.T, *output, string) context.Context {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx
			},
			wantIs: context.Canceled,
		},
		{
			name: "the write fails",
			spoil: func(t *testing.T, out *output, _ string) context.Context {
				// The temporary file opened for reading only: writing to it fails as a full disk would.
				readOnly, err := os.Open(out.file.Name())
				if err != nil {
					t.Fatalf("open: %v", err)
				}
				_ = out.file.Close()
				out.file = readOnly
				return context.Background()
			},
		},
		{
			name: "the rename fails",
			spoil: func(t *testing.T, out *output, _ string) context.Context {
				// The output replaced, meanwhile, by a directory holding something, which no rename replaces.
				if err := os.Remove(out.path); err != nil {
					t.Fatalf("remove: %v", err)
				}
				if err := os.Mkdir(out.path, 0o700); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
				writeFile(t, filepath.Join(out.path, "kept"), "kept")
				return context.Background()
			},
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "in.txt"), "Hello.")
			path := filepath.Join(dir, "out.mp3")
			writeFile(t, path, "old audio")

			out, err := prepareOutput(openFile(t, filepath.Join(dir, "in.txt")), path)
			if err != nil {
				t.Fatalf("prepare output: %v", err)
			}
			ctx := testCase.spoil(t, out, dir)

			err = out.commit(ctx, [][]byte{[]byte("new audio")})
			if err == nil {
				t.Fatal("expected an error")
			}
			if testCase.wantIs != nil && !errors.Is(err, testCase.wantIs) {
				t.Errorf("err = %v, want %v", err, testCase.wantIs)
			}

			for _, name := range dirEntries(t, dir) {
				if filepath.Ext(name) == ".tmp" {
					t.Errorf("a temporary file was left: %s", name)
				}
			}
			if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
				if got := readFile(t, path); got != "old audio" {
					t.Errorf("the output holds %q, want what it held before", got)
				}
			}
		})
	}
}

// TestCommit_Replaces checks that the new file takes the old one's place rather than being written into it, so that
// what had the old one open still reads it whole.
func TestCommit_Replaces(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "in.txt"), "Hello.")
	path := filepath.Join(dir, "out.mp3")
	writeFile(t, path, "old audio, longer than the new")
	previous := openFile(t, path)

	out, err := prepareOutput(openFile(t, filepath.Join(dir, "in.txt")), path)
	if err != nil {
		t.Fatalf("prepare output: %v", err)
	}
	if err := out.commit(context.Background(), [][]byte{[]byte("new")}); err != nil {
		t.Fatalf("commit: %v", err)
	}

	if got := readFile(t, path); got != "new" {
		t.Errorf("the output holds %q", got)
	}
	if content, err := io.ReadAll(previous); err != nil || string(content) != "old audio, longer than the new" {
		t.Errorf("the replaced file reads %q (%v)", content, err)
	}
}

func TestDiscard(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "in.txt"), "Hello.")

	out, err := prepareOutput(openFile(t, filepath.Join(dir, "in.txt")), filepath.Join(dir, "out.mp3"))
	if err != nil {
		t.Fatalf("prepare output: %v", err)
	}
	if names := dirEntries(t, dir); len(names) != 2 {
		t.Fatalf("the directory holds %q, want in.txt and a temporary file", names)
	}

	for range 2 {
		if err := out.discard(); err != nil {
			t.Fatalf("discard: %v", err)
		}
	}
	if names := dirEntries(t, dir); !slices.Equal(names, []string{"in.txt"}) {
		t.Errorf("the directory holds %q", names)
	}
	if err := out.commit(context.Background(), nil); err == nil {
		t.Error("a discarded output was committed")
	}
}
