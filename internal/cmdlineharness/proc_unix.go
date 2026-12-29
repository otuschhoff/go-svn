//go:build !windows

package cmdlineharness

import (
	"os/exec"
	"syscall"
)

func configureProcessGroupCleanup(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		// Kill the entire process group so parallel Python child workers cannot
		// keep mutating shared svn-test-work directories after cancellation.
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
