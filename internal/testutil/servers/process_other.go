//go:build !unix && !windows

package servers

import (
	"context"
	"fmt"
	"os/exec"
	"time"
)

type processTree struct {
	cmd *exec.Cmd
}

func prepareProcessTree(cmd *exec.Cmd) (*processTree, error) {
	return &processTree{cmd: cmd}, nil
}

func (*processTree) attachStartedProcess() error { return nil }

func (*processTree) release() {}

func (t *processTree) terminate(done <-chan struct{}, cancel context.CancelFunc) error {
	if cancel != nil {
		cancel()
	}
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return nil
	case <-time.After(processKillWait):
		if t != nil && t.cmd != nil && t.cmd.Process != nil {
			_ = t.cmd.Process.Kill()
		}
		<-done
		return fmt.Errorf("process did not exit within %s", processKillWait)
	}
}
