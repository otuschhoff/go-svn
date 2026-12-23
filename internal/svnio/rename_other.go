//go:build !windows

package svnio

import (
	"fmt"
	"os"
)

// Rename atomically replaces to with from.
func Rename(from, to string) error {
	return os.Rename(from, to) //nolint:wrapcheck // *os.LinkError already names the operation and both paths.
}

// ReadFile reads path, retrying transient sharing errors on Windows.
func ReadFile(path string) ([]byte, error) {
	data, err := os.ReadFile(path) //nolint:gosec // callers pass validated repository paths
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return data, nil
}
