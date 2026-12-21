//go:build !windows

package fsfs

import (
	"errors"

	"golang.org/x/sys/unix"
)

func waitLock(lock func() error) error {
	for {
		if err := lock(); !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}
