//go:build !darwin

package fsfs

import (
	"fmt"
	"os"
)

func syncFile(f *os.File) error {
	if err := f.Sync(); err != nil {
		return fmt.Errorf("sync FSFS file: %w", err)
	}
	return nil
}
