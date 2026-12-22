//go:build !windows && !js && !wasip1

package fsfs

import (
	"errors"
	"testing"

	"golang.org/x/sys/unix"
)

func TestInterruptedLock(t *testing.T) {
	n := 0
	err := waitLock(func() error {
		n++
		if n == 1 {
			return unix.EINTR
		}
		return unix.EBADF
	})
	if !errors.Is(err, unix.EBADF) || n != 2 {
		t.Fatalf("%d calls: %v", n, err)
	}
}
