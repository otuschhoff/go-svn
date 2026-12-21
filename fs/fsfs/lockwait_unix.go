//go:build !windows && !js && !wasip1

package fsfs

import "golang.org/x/sys/unix"

func waitLock(lock func() error) error {
	for {
		if err := lock(); err != unix.EINTR {
			return err
		}
	}
}
