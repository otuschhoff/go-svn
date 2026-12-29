//go:build windows

package servers

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"time"
)

func configureProcessGroup(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		if err := killWindowsProcessTree(cmd.Process.Pid); err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
}

func terminateProcessTree(cmd *exec.Cmd, done <-chan struct{}, cancel context.CancelFunc) error {
	if cmd != nil && cmd.Process != nil {
		if err := killWindowsProcessTree(cmd.Process.Pid); err != nil {
			_ = cmd.Process.Kill()
		}
	}
	if cancel != nil {
		cancel()
	}
	if done == nil {
		return nil
	}
	select {
	case <-done:
	case <-time.After(processKillWait):
		if cmd != nil && cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		<-done
	}
	return nil
}

func killWindowsProcessTree(pid int) error {
	ctx, cancel := context.WithTimeout(context.Background(), processKillWait)
	defer cancel()
	kill := exec.CommandContext(ctx, "taskkill", "/T", "/F", "/PID", strconv.Itoa(pid)) //nolint:gosec // Terminates child process tree spawned by test harness.
	if err := kill.Run(); err != nil {
		return fmt.Errorf("taskkill pid %d: %w", pid, err)
	}
	return nil
}
