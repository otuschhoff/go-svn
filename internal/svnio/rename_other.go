//go:build !windows

package svnio

import (
	"context"
	"fmt"
	"os"
)

// Rename atomically replaces to with from.
func Rename(from, to string) error {
	return os.Rename(from, to) //nolint:wrapcheck // *os.LinkError already names the operation and both paths.
}

// RenameContext atomically replaces to with from after checking ctx.
func RenameContext(ctx context.Context, from, to string) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	return os.Rename(from, to) //nolint:wrapcheck // *os.LinkError already names the operation and both paths.
}

// ReadFile reads path, retrying transient sharing errors on Windows.
func ReadFile(path string) ([]byte, error) {
	return ReadFileLimit(path, 0)
}

// ReadFileLimit reads path up to maxBytes (unlimited when maxBytes <= 0),
// returning ErrFileTooLarge if the file exceeds maxBytes.
func ReadFileLimit(path string, maxBytes int64) ([]byte, error) {
	data, _, err := readFileBounded(path, maxBytes, false)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return data, nil
}

// ReadFileLimitWithInfo reads path up to maxBytes together with os.FileInfo
// captured from the same open file descriptor.
func ReadFileLimitWithInfo(path string, maxBytes int64) ([]byte, os.FileInfo, error) {
	data, info, err := readFileBounded(path, maxBytes, true)
	if err != nil {
		return nil, nil, fmt.Errorf("read %s: %w", path, err)
	}
	return data, info, nil
}
