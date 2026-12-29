//go:build linux

package servers

import (
	"errors"
	"syscall"
)

// prSetChildSubreaper is Linux's PR_SET_CHILD_SUBREAPER prctl constant.
const prSetChildSubreaper = 36

func supportsChildSubreaper() bool { return true }

func enableChildSubreaper() error {
	_, _, errno := syscall.Syscall(syscall.SYS_PRCTL, prSetChildSubreaper, 1, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

func reapAdoptedProcess(pid int) {
	if pid <= 0 {
		return
	}
	var ws syscall.WaitStatus
	for {
		_, err := syscall.Wait4(pid, &ws, 0, nil)
		if !errors.Is(err, syscall.EINTR) {
			return
		}
	}
}
