// Package svnio replaces and reads files that other processes may hold open on Windows.
package svnio

import (
	"errors"
	"io"
	"math"
	"os"
)

// ErrFileTooLarge indicates ReadFileLimit observed more than maxBytes.
var ErrFileTooLarge = errors.New("file exceeds maximum size")

func readFileBounded(path string, maxBytes int64, wantInfo bool) ([]byte, os.FileInfo, error) {
	file, err := os.Open(path) //nolint:gosec // callers pass validated repository paths
	if err != nil {
		return nil, nil, err //nolint:wrapcheck // platform wrapper formats path context after optional retry
	}
	defer func() { _ = file.Close() }()
	var info os.FileInfo
	if wantInfo {
		info, err = file.Stat()
		if err != nil {
			return nil, nil, err //nolint:wrapcheck // platform wrapper formats path context after optional retry
		}
	}
	// Avoid maxBytes+1 signed overflow when maxBytes == math.MaxInt64.
	if maxBytes <= 0 || maxBytes == math.MaxInt64 {
		data, readErr := io.ReadAll(file)
		return data, info, readErr
	}
	data, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if err != nil {
		return nil, nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, nil, ErrFileTooLarge
	}
	return data, info, nil
}
