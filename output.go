package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	altshiftErrors "github.com/altshiftab/utils_go/pkg/errors"
	"github.com/altshiftab/utils_go/pkg/errors/types/empty_error"
	"github.com/altshiftab/utils_go/pkg/errors/types/nil_error"
)

// outputPath returns the path to write the audio to: outPath, or the file it is a symbolic link to, so that writing
// replaces the file rather than the link. It refuses a path naming the text file itself, through a link or not, which
// the audio would replace.
func outputPath(textFile *os.File, outPath string) (string, error) {
	if textFile == nil {
		return "", altshiftErrors.NewWithTrace(nil_error.New("text file"))
	}
	if outPath == "" {
		return "", altshiftErrors.NewWithTrace(empty_error.New("output path"))
	}

	textInfo, err := textFile.Stat()
	if err != nil {
		return "", altshiftErrors.NewWithTrace(fmt.Errorf("text file stat: %w", err))
	}

	resolved, err := filepath.EvalSymlinks(outPath)
	if errors.Is(err, fs.ErrNotExist) {
		return outPath, nil
	}
	if err != nil {
		return "", altshiftErrors.NewWithTrace(fmt.Errorf("filepath eval symlinks: %w", err), outPath)
	}

	outInfo, err := os.Stat(resolved)
	if err != nil {
		return "", altshiftErrors.NewWithTrace(fmt.Errorf("os stat: %w", err), resolved)
	}
	if os.SameFile(textInfo, outInfo) {
		return "", altshiftErrors.NewWithTrace(
			fmt.Errorf("%w: the output file is the text file", altshiftErrors.ErrValidationError),
			outPath,
		)
	}

	return resolved, nil
}

func removeTemporary(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return altshiftErrors.NewWithTrace(fmt.Errorf("os remove: %w", err), path)
	}
	return nil
}

func writeAndClose(file *os.File, audio [][]byte) error {
	closeFile := func() error {
		if err := file.Close(); err != nil {
			return altshiftErrors.NewWithTrace(fmt.Errorf("file close: %w", err), file.Name())
		}
		return nil
	}

	for _, chunk := range audio {
		if _, err := file.Write(chunk); err != nil {
			return errors.Join(altshiftErrors.NewWithTrace(fmt.Errorf("file write: %w", err), file.Name()), closeFile())
		}
	}
	if err := file.Sync(); err != nil {
		return errors.Join(altshiftErrors.NewWithTrace(fmt.Errorf("file sync: %w", err), file.Name()), closeFile())
	}

	return closeFile()
}

// writeAudio writes the audio to path through a temporary file beside it, renamed over path only once all of it is
// written, so that a failure leaves whatever path held before.
func writeAudio(path string, audio [][]byte) error {
	if path == "" {
		return altshiftErrors.NewWithTrace(empty_error.New("path"))
	}

	file, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return altshiftErrors.NewWithTrace(fmt.Errorf("os create temp: %w", err), path)
	}
	temporaryPath := file.Name()

	if err := writeAndClose(file, audio); err != nil {
		return errors.Join(err, removeTemporary(temporaryPath))
	}

	if err := os.Rename(temporaryPath, path); err != nil {
		return errors.Join(
			altshiftErrors.NewWithTrace(fmt.Errorf("os rename: %w", err), temporaryPath, path),
			removeTemporary(temporaryPath),
		)
	}

	return nil
}
