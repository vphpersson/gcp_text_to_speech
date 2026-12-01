package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	altshiftErrors "github.com/altshiftab/utils_go/pkg/errors"
	"github.com/altshiftab/utils_go/pkg/errors/types/empty_error"
	"github.com/altshiftab/utils_go/pkg/errors/types/nil_error"
)

// maxLinks is how many symbolic links in a row resolvePath follows before giving up on a loop.
const maxLinks = 40

// newFileMode is the mode of an output file that did not exist before.
const newFileMode fs.FileMode = 0o600

// output is where the audio goes, made ready before any of it is synthesized, so that a destination that cannot be
// written fails the run before anything is paid for.
//
// A regular file is written through a temporary file beside it, renamed over it by commit only once all of the audio
// is written, so that a run failing midway leaves what was there before. Anything else that is not a directory (a
// pipe, /dev/stdout) cannot be replaced, and is written in place.
type output struct {
	// path is the file the audio ends up in.
	path string
	// file is the temporary file, or path's own file when written in place.
	file *os.File
	// inPlace says that file is path's own file.
	inPlace bool
	// done says that commit or discard has run.
	done bool
}

// resolvePath returns the file outPath names: outPath itself, or what the symbolic links it is end at, whether that
// exists yet or not, so that the audio replaces the file rather than the link.
func resolvePath(outPath string) (string, error) {
	path := outPath
	for range maxLinks {
		info, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			return path, nil
		}
		if err != nil {
			return "", altshiftErrors.NewWithTrace(fmt.Errorf("os lstat: %w", err), path)
		}
		if info.Mode()&fs.ModeSymlink == 0 {
			return path, nil
		}

		target, err := os.Readlink(path)
		if err != nil {
			return "", altshiftErrors.NewWithTrace(fmt.Errorf("os readlink: %w", err), path)
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(path), target)
		}
		path = target
	}

	return "", altshiftErrors.NewWithTrace(
		fmt.Errorf("%w: more than %d symbolic links in a row", altshiftErrors.ErrValidationError, maxLinks),
		outPath,
	)
}

// prepareOutput makes ready the output outPath names. It refuses a directory, and the text file itself, by whatever
// path or link, which the audio would replace.
func prepareOutput(textFile *os.File, outPath string) (*output, error) {
	if textFile == nil {
		return nil, altshiftErrors.NewWithTrace(nil_error.New("text file"))
	}
	if outPath == "" {
		return nil, altshiftErrors.NewWithTrace(empty_error.New("output path"))
	}

	textInfo, err := textFile.Stat()
	if err != nil {
		return nil, altshiftErrors.NewWithTrace(fmt.Errorf("text file stat: %w", err))
	}

	// Stat follows the links, /dev/stdout's to a pipe included, which no path names.
	mode := newFileMode
	info, err := os.Stat(outPath)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, altshiftErrors.NewWithTrace(fmt.Errorf("os stat: %w", err), outPath)
	case os.SameFile(textInfo, info):
		return nil, altshiftErrors.NewWithTrace(
			fmt.Errorf("%w: the output file is the text file", altshiftErrors.ErrValidationError),
			outPath,
		)
	case info.IsDir():
		return nil, altshiftErrors.NewWithTrace(
			fmt.Errorf("%w: the output file is a directory", altshiftErrors.ErrValidationError),
			outPath,
		)
	case !info.Mode().IsRegular():
		file, err := os.OpenFile(outPath, os.O_WRONLY, 0)
		if err != nil {
			return nil, altshiftErrors.NewWithTrace(fmt.Errorf("os open file: %w", err), outPath)
		}
		return &output{path: outPath, file: file, inPlace: true}, nil
	default:
		mode = info.Mode().Perm()
	}

	path, err := resolvePath(outPath)
	if err != nil {
		return nil, fmt.Errorf("resolve path: %w", err)
	}

	file, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return nil, altshiftErrors.NewWithTrace(fmt.Errorf("os create temp: %w", err), path)
	}

	out := &output{path: path, file: file}
	if err := file.Chmod(mode); err != nil {
		return nil, errors.Join(altshiftErrors.NewWithTrace(fmt.Errorf("file chmod: %w", err), file.Name()), out.discard())
	}

	return out, nil
}

func (out *output) close() error {
	if err := out.file.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
		return altshiftErrors.NewWithTrace(fmt.Errorf("file close: %w", err), out.file.Name())
	}
	return nil
}

// discard removes the temporary file, unless commit has put it in place. It is safe to call more than once, and after
// commit.
func (out *output) discard() error {
	if out == nil || out.done {
		return nil
	}
	out.done = true

	closeErr := out.close()
	if out.inPlace {
		return closeErr
	}

	if err := os.Remove(out.file.Name()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return errors.Join(closeErr, altshiftErrors.NewWithTrace(fmt.Errorf("os remove: %w", err), out.file.Name()))
	}

	return closeErr
}

func (out *output) write(ctx context.Context, audio [][]byte) error {
	for _, chunk := range audio {
		// A cancellation (Ctrl-C) stops the write rather than finishing it.
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := out.file.Write(chunk); err != nil {
			return altshiftErrors.NewWithTrace(fmt.Errorf("file write: %w", err), out.file.Name())
		}
	}

	if out.inPlace {
		return nil
	}

	if err := out.file.Sync(); err != nil {
		return altshiftErrors.NewWithTrace(fmt.Errorf("file sync: %w", err), out.file.Name())
	}

	return ctx.Err()
}

// stage writes the audio, in order, to the temporary file, and closes it, ready for place. On failure the temporary
// file is removed.
func (out *output) stage(ctx context.Context, audio [][]byte) error {
	if out == nil {
		return altshiftErrors.NewWithTrace(nil_error.New("output"))
	}
	if out.done {
		return altshiftErrors.NewWithTrace(fmt.Errorf("%w: the output is already done with", altshiftErrors.ErrValidationError))
	}

	if err := out.write(ctx, audio); err != nil {
		return errors.Join(err, out.discard())
	}
	if err := out.close(); err != nil {
		return errors.Join(err, out.discard())
	}

	return nil
}

// place puts the staged file in place of what the output held. On failure, what it held before is left as it was, and
// the temporary file is removed.
func (out *output) place() error {
	if out == nil {
		return altshiftErrors.NewWithTrace(nil_error.New("output"))
	}
	if out.done {
		return altshiftErrors.NewWithTrace(fmt.Errorf("%w: the output is already done with", altshiftErrors.ErrValidationError))
	}

	if !out.inPlace {
		if err := os.Rename(out.file.Name(), out.path); err != nil {
			return errors.Join(
				altshiftErrors.NewWithTrace(fmt.Errorf("os rename: %w", err), out.file.Name(), out.path),
				out.discard(),
			)
		}
	}
	out.done = true

	return nil
}

// commit writes the audio, in order, and puts it in place of what the output held. On failure, what it held before is
// left as it was, and the temporary file is removed.
func (out *output) commit(ctx context.Context, audio [][]byte) error {
	if err := out.stage(ctx, audio); err != nil {
		return fmt.Errorf("stage: %w", err)
	}
	if err := out.place(); err != nil {
		return fmt.Errorf("place: %w", err)
	}
	return nil
}
