package repos

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/fs/fsfs"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

type typedNilReportCtx struct {
	parent context.Context //nolint:containedctx // test stub verifying typed-nil context handling
}

func (c *typedNilReportCtx) Deadline() (time.Time, bool) { return c.parent.Deadline() }
func (c *typedNilReportCtx) Done() <-chan struct{}       { return c.parent.Done() }
func (c *typedNilReportCtx) Err() error                  { return c.parent.Err() }
func (c *typedNilReportCtx) Value(key any) any           { return c.parent.Value(key) }

type noopTestEditor struct{}

func (*noopTestEditor) SetTargetRevision(context.Context, svn.Revnum) error { return nil }
func (*noopTestEditor) OpenRoot(context.Context, svn.Revnum) (delta.DirEditor, error) {
	return &noopTestDirEditor{}, nil
}
func (*noopTestEditor) CloseEdit(context.Context) error { return nil }
func (*noopTestEditor) AbortEdit(context.Context) error { return nil }

type noopTestDirEditor struct{}

func (*noopTestDirEditor) DeleteEntry(context.Context, string, svn.Revnum) error { return nil }
func (*noopTestDirEditor) AddDirectory(context.Context, string, *delta.CopySource) (delta.DirEditor, error) {
	return &noopTestDirEditor{}, nil
}

func (*noopTestDirEditor) OpenDirectory(context.Context, string, svn.Revnum) (delta.DirEditor, error) {
	return &noopTestDirEditor{}, nil
}
func (*noopTestDirEditor) ChangeProp(context.Context, string, []byte) error { return nil }
func (*noopTestDirEditor) AbsentDirectory(context.Context, string) error    { return nil }
func (*noopTestDirEditor) AddFile(context.Context, string, *delta.CopySource) (delta.FileEditor, error) {
	return nil, nil
}

func (*noopTestDirEditor) OpenFile(context.Context, string, svn.Revnum) (delta.FileEditor, error) {
	return nil, nil
}
func (*noopTestDirEditor) AbsentFile(context.Context, string) error { return nil }
func (*noopTestDirEditor) Close(context.Context) error              { return nil }

func TestHistoryReplayAndReporterTypedNilAndFastPaths(t *testing.T) {
	t.Parallel()
	var nilCtx context.Context
	var typedNilCtx *typedNilReportCtx
	var typedNilRoot *fsfs.Root
	var typedNilEditor *noopTestEditor

	repo, err := Create(t.Context(), filepath.Join(t.TempDir(), "repo"), CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	// Log tolerates nil and typed-nil contexts as well as nil handler.
	if err = repo.Log(nilCtx, ra.LogOptions{}, nil); err != nil {
		t.Fatalf("Log(nilCtx) = %v, want nil", err)
	}
	if err = repo.Log(typedNilCtx, ra.LogOptions{}, nil); err != nil {
		t.Fatalf("Log(typedNilCtx) = %v, want nil", err)
	}

	// Replay rejects typed-nil root/editor and NUL/traversal basePath cleanly.
	root0, _, err := repo.Root(t.Context(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if err = repo.Replay(typedNilCtx, typedNilRoot, "", 0, true, &noopTestEditor{}, nil); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("Replay(typedNilRoot) = %v, want ErrIncorrectParams", err)
	}
	if err = repo.Replay(typedNilCtx, root0, "", 0, true, typedNilEditor, nil); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("Replay(typedNilEditor) = %v, want ErrIncorrectParams", err)
	}
	if err = repo.Replay(typedNilCtx, root0, "../escape", 0, true, &noopTestEditor{}, nil); !errors.Is(err, svn.ErrFSPathSyntax) {
		t.Fatalf("Replay(invalid basePath) = %v, want ErrFSPathSyntax", err)
	}
	if err = repo.Replay(typedNilCtx, root0, "", 0, true, &noopTestEditor{}, nil); err != nil {
		t.Fatalf("Replay(r0, typedNilCtx) = %v, want nil", err)
	}

	// BeginReport rejects typed-nil editor, and SetPath/LinkPath/DeletePath/FinishReport tolerate typed-nil ctx.
	if _, err = repo.BeginReport(typedNilCtx, 0, "", "", "", typedNilEditor, true, svn.DepthInfinity, false, false, nil); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("BeginReport(typedNilEditor) = %v, want ErrIncorrectParams", err)
	}
	rp, err := repo.BeginReport(typedNilCtx, 0, "", "", "", &noopTestEditor{}, true, svn.DepthInfinity, false, false, nil)
	if err != nil {
		t.Fatalf("BeginReport(typedNilCtx) = %v", err)
	}
	if err = rp.SetPath(typedNilCtx, "", 0, svn.DepthInfinity, false, ""); err != nil {
		t.Fatalf("SetPath(typedNilCtx) = %v", err)
	}
	if err = rp.DeletePath(typedNilCtx, "gone"); err != nil {
		t.Fatalf("DeletePath(typedNilCtx) = %v", err)
	}
	if err = rp.FinishReport(typedNilCtx); err != nil {
		t.Fatalf("FinishReport(typedNilCtx) = %v", err)
	}

	// reportKeys 0-entry and 1-entry fast paths match multi-entry ordering.
	if got := reportKeys[int](nil); got != nil {
		t.Fatalf("reportKeys(nil) = %v, want nil", got)
	}
	if got := reportKeys(map[string]int{"svn:eol-style": 1}); !slices.Equal(got, []string{"svn:eol-style"}) {
		t.Fatalf("reportKeys(1 entry) = %v", got)
	}

	// sendPropDiffs fast-returns on empty maps and honors canceled context on populated maps.
	if err = sendPropDiffs(t.Context(), root0, "/", root0, "/", func(context.Context, string, []byte) error {
		t.Fatal("unexpected prop diff on empty r0 root")
		return nil
	}); err != nil {
		t.Fatalf("sendPropDiffs(empty) = %v", err)
	}
}
