//go:build unix

package servers

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"syscall"
	"time"
)

type processTree struct {
	cmd *exec.Cmd
}

func prepareProcessTree(cmd *exec.Cmd) (*processTree, error) {
	if cmd != nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error {
			if cmd.Process == nil {
				return nil
			}
			return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
	}
	return &processTree{cmd: cmd}, nil
}

func (*processTree) attachStartedProcess() error { return nil }

func (*processTree) release() {}

func (t *processTree) terminate(done <-chan struct{}, cancel context.CancelFunc) error {
	var cmd *exec.Cmd
	if t != nil {
		cmd = t.cmd
	}
	if cmd == nil || cmd.Process == nil {
		if cancel != nil {
			cancel()
		}
		if done != nil {
			<-done
		}
		return nil
	}
	pgid := cmd.Process.Pid
	// Signal the entire process group with SIGTERM first so multi-process
	// servers such as Apache httpd (mpm_event / mpm_worker) shut down their
	// worker children and remove PID/socket state cleanly.
	_ = syscall.Kill(-pgid, syscall.SIGTERM)
	if waitForProcessGroupExit(pgid, done, processStopGrace) {
		if cancel != nil {
			cancel()
		}
		return nil
	}
	// Escalate to SIGKILL across the full process group if any master or worker
	// process outlived the grace window.
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	if cancel != nil {
		cancel()
	}
	if !waitForProcessGroupExit(pgid, done, processKillWait) {
		return fmt.Errorf("process group %d still present after SIGKILL within %s", pgid, processKillWait)
	}
	return nil
}

func waitForProcessGroupExit(pgid int, done <-chan struct{}, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	if done != nil {
		select {
		case <-done:
		case <-time.After(timeout):
			return false
		}
	}
	for !errors.Is(syscall.Kill(-pgid, 0), syscall.ESRCH) {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(processPollInterval)
	}
	return true
}
