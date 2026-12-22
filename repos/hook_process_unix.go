//go:build unix

package repos

import (
	"context"
	"os"
	"os/exec"
	"syscall"

	"github.com/otuschhoff/go-svn/internal/errctx"
)

func hookCommand(ctx context.Context, path string, args []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, path, args...) //nolint:gosec // RunHook restricts names to repository hooks; arguments are passed without a shell
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if err == syscall.ESRCH {
			return os.ErrProcessDone
		}
		return errctx.Wrap("kill hook process group", err)
	}
	return cmd
}
