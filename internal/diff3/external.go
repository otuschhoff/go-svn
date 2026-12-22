package diff3

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/svn"
)

// External follows svn_io_run_diff3_3: exit 1 is a merge with conflicts.
func External(ctx context.Context, tool string, mine, base, theirs []byte, mineLabel, baseLabel, theirsLabel string) (Result, error) {
	dir, err := os.MkdirTemp("", "diff3-")
	if err != nil {
		return Result{}, errctx.Wrap("create diff3 input directory", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	args := []string{"-E", "-m", "-L", mineLabel, "-L", baseLabel, "-L", theirsLabel}
	for i, data := range [][]byte{mine, base, theirs} {
		path := filepath.Join(dir, []string{"mine", "base", "theirs"}[i])
		if writeErr := os.WriteFile(path, data, 0o600); writeErr != nil {
			return Result{}, fmt.Errorf("write diff3 input: %w", writeErr)
		}
		args = append(args, path)
	}
	out, err := exec.CommandContext(ctx, tool, args...).Output() //nolint:gosec // the caller selects the diff3 executable; labels and filenames are separate arguments
	if ctx.Err() != nil {
		return Result{}, errctx.Wrap("run external diff3", ctx.Err())
	}
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 {
			return Result{}, fmt.Errorf("%w: %s: %w", svn.ErrExternalProgram, tool, err)
		}
	}
	return Result{Contents: out, Conflicted: err != nil}, nil
}
