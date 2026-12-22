package repos

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

// APR threadproc/win32/proc.c:528-537,580-629. CreateProcess's default
// argv quoting is not cmd.exe quoting; hook arguments include client input.
func hookCommand(ctx context.Context, path string, args []string) *exec.Cmd {
	switch filepath.Ext(path) {
	case ".bat", ".cmd":
	default:
		return exec.CommandContext(ctx, path, args...) //nolint:gosec // Administrator-installed repository hook; direct execution without a shell.
	}
	shell := strings.Trim(os.Getenv("COMSPEC"), `"`)
	cmd := exec.CommandContext(ctx, shell) //nolint:gosec // COMSPEC comes from the service environment, not the hook arguments.
	var line strings.Builder
	line.WriteString(syscall.EscapeArg(shell))
	line.WriteString(` /C ""`)
	line.WriteString(path)
	line.WriteByte('"')
	for _, arg := range args {
		line.WriteByte(' ')
		if arg == "" || strings.ContainsAny(arg, " \t\r\n\v\f") {
			arg = `"` + arg + `"`
		}
		// apr_caret_escape_args and file_io/win32/filesys.c:49-60 (IS_SHCHAR).
		for _, r := range arg {
			if r == '\r' || r == '\n' {
				r = ' '
			} else if strings.ContainsRune("\"$%&'()*;<>?[\\]^`{|}~", r) {
				line.WriteByte('^')
			}
			line.WriteRune(r)
		}
	}
	line.WriteByte('"')
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: line.String()}
	return cmd
}
