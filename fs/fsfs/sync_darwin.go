package fsfs

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// Match APR's fsync rather than forcing a drive-wide F_FULLFSYNC for every txn file.
func syncFile(f *os.File) error {
	for {
		err := unix.Fsync(int(f.Fd()))
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return fmt.Errorf("sync %s: %w", f.Name(), err)
		}
		return nil
	}
}
