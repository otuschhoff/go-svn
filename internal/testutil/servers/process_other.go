//go:build !unix && !windows

package servers

import (
	"context"
	"os/exec"
	"time"
)

func configureProcessGroup(*exec.Cmd) {}

func terminateProcessTree(cmd *exec.Cmd, done <-chan struct{}, cancel context.CancelFunc) error {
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
