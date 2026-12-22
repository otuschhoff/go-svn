//go:build !windows

// Package svnio handles platform-specific file replacement and metadata reads.
package svnio

import (
	"fmt"
	"os"

	"github.com/otuschhoff/go-svn/internal/errctx"
)

// Rename atomically replaces to with from.
func Rename(from, to string) error {
	return errctx.Wrap("replace file", os.Rename(from, to))
}

// ReadFile reads path, retrying transient sharing errors on Windows.
func ReadFile(path string) ([]byte, error) {
	data, err := os.ReadFile(path) //nolint:gosec // callers pass validated repository paths
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return data, nil
}
