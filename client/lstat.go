package client

import (
	"errors"
	"fmt"
	"os"
)

// lstatIfExists returns nil without an error if name does not exist.
func lstatIfExists(name string) (os.FileInfo, error) {
	stat, err := os.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("stat working path: %w", err)
	}
	return stat, nil
}
