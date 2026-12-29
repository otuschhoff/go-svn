//go:build !windows && !js && !wasip1

package fsfs

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

func waitLock(lock func() error) error {
	for {
		if err := lock(); !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}

func physicalLockIdentity(name string) (string, error) {
	var st unix.Stat_t
	if err := waitLock(func() error { return unix.Stat(name, &st) }); err != nil {
		return "", err
	}
	var buf [48]byte
	return string(fmt.Appendf(buf[:0], "ino:%d:%d", st.Dev, st.Ino)), nil
}
