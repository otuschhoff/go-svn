//go:build linux

package servers

import "syscall"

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
