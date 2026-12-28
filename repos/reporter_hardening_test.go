package repos

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strconv"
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

	// sendPropDiffs fast-returns on empty maps.
	if err = sendPropDiffs(t.Context(), root0, "/", root0, "/", func(context.Context, string, []byte) error {
		t.Fatal("unexpected prop diff on empty r0 root")
		return nil
	}); err != nil {
		t.Fatalf("sendPropDiffs(empty) = %v", err)
	}
}

func TestEmitPropDiffsCancellationBothLoops(t *testing.T) {
	t.Parallel()

	t.Run("already_canceled_deletions_and_modifications", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		calls := 0
		err := emitPropDiffs(ctx,
			svn.Props{"a": []byte("1"), "b": []byte("2")},
			svn.Props{"a": []byte("changed")},
			func(context.Context, string, []byte) error {
				calls++
				return nil
			},
		)
		if !errors.Is(err, context.Canceled) || calls != 0 {
			t.Fatalf("emitPropDiffs = (%v, calls=%d), want (context.Canceled, 0)", err, calls)
		}
	})

	t.Run("already_canceled_additions_loop", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		calls := 0
		err := emitPropDiffs(ctx,
			nil,
			svn.Props{"x": []byte("1"), "y": []byte("2")},
			func(context.Context, string, []byte) error {
				calls++
				return nil
			},
		)
		if !errors.Is(err, context.Canceled) || calls != 0 {
			t.Fatalf("emitPropDiffs(additions) = (%v, calls=%d), want (context.Canceled, 0)", err, calls)
		}
	})

	t.Run("cancel_during_first_modification_stops_remaining_and_additions", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var seen []string
		err := emitPropDiffs(ctx,
			svn.Props{"a": []byte("old-a"), "b": []byte("old-b")},
			svn.Props{"a": []byte("new-a"), "c": []byte("added-c")},
			func(_ context.Context, key string, _ []byte) error {
				seen = append(seen, key)
				cancel()
				return nil
			},
		)
		if !errors.Is(err, context.Canceled) || !slices.Equal(seen, []string{"a"}) {
			t.Fatalf("emitPropDiffs = (%v, seen=%v), want (context.Canceled, [a])", err, seen)
		}
	})

	t.Run("cancel_during_first_addition_stops_subsequent_additions", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var seen []string
		err := emitPropDiffs(ctx,
			svn.Props{"same": []byte("v")},
			svn.Props{"same": []byte("v"), "add1": []byte("1"), "add2": []byte("2")},
			func(_ context.Context, key string, _ []byte) error {
				seen = append(seen, key)
				cancel()
				return nil
			},
		)
		if !errors.Is(err, context.Canceled) || !slices.Equal(seen, []string{"add1"}) {
			t.Fatalf("emitPropDiffs(additions mid-cancel) = (%v, seen=%v), want (context.Canceled, [add1])", err, seen)
		}
	})

	t.Run("reportStream_inline_scratch_and_heap_fallback_roundtrip", func(t *testing.T) {
		t.Parallel()
		var s reportStream
		t.Cleanup(func() { _ = s.close() })
		shortPath := "trunk/short.txt"
		longPath := "trunk/" + string(make([]byte, inlineScratchBytes+32))
		longBuf := []byte(longPath)
		for i := len("trunk/"); i < len(longBuf); i++ {
			longBuf[i] = 'x'
		}
		longPath = string(longBuf)
		if err := s.append(pathInfo{name: shortPath, rev: 1, depth: svn.DepthInfinity}); err != nil {
			t.Fatal(err)
		}
		if err := s.append(pathInfo{name: longPath, link: "/link", token: "opaquelocktoken:1", rev: 2, depth: svn.DepthFiles, empty: true}); err != nil { //nolint:gosec // Subversion lock URI, not a credential
			t.Fatal(err)
		}
		if err := s.rewind(); err != nil {
			t.Fatal(err)
		}
		if s.lookahead == nil || s.lookahead.name != shortPath || s.scratch != nil {
			t.Fatalf("short record allocated heap scratch or mismatched: lookahead=%+v scratchLen=%d", s.lookahead, len(s.scratch))
		}
		if err := s.advance(); err != nil {
			t.Fatal(err)
		}
		if s.lookahead == nil || s.lookahead.name != longPath || s.lookahead.link != "/link" || s.lookahead.token != "opaquelocktoken:1" {
			t.Fatalf("long record mismatch: %+v", s.lookahead)
		}
	})
}

func TestReplayRelevantChangesCapacityHint(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repo, err := Create(ctx, filepath.Join(t.TempDir(), "replay-sizing"), CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	txn, err := repo.BeginTxnForCommit(ctx, CommitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	txnRoot, err := txn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = txnRoot.MakeDir(ctx, "/other"); err != nil {
		t.Fatal(err)
	}
	const fileCount = 24
	for i := range fileCount {
		if err = txnRoot.MakeFile(ctx, "/other/f"+strconv.Itoa(i)+".txt"); err != nil {
			t.Fatal(err)
		}
	}
	if err = txnRoot.MakeDir(ctx, "/sub"); err != nil {
		t.Fatal(err)
	}
	info, err := repo.CommitTxn(ctx, txn, CommitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	revRoot, _, err := repo.Root(ctx, info.Revision)
	if err != nil {
		t.Fatal(err)
	}
	allChanges, err := revRoot.PathsChanged(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// Unfiltered whole-repository replay preallocates to the full revision size.
	unfiltered := &replay{repo: repo, root: revRoot}
	unfilteredPaths, err := unfiltered.relevantChanges(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(unfiltered.changes) != len(allChanges) || cap(unfilteredPaths) != len(allChanges) {
		t.Fatalf("unfiltered relevantChanges: len(changes)=%d cap(paths)=%d, want %d", len(unfiltered.changes), cap(unfilteredPaths), len(allChanges))
	}

	// Subtree-filtered replay with no matching entries avoids revision-sized preallocation.
	subtree := &replay{repo: repo, root: revRoot, base: "missing"}
	subtreePaths, err := subtree.relevantChanges(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(subtree.changes) != 0 || cap(subtreePaths) != 0 {
		t.Fatalf("subtree relevantChanges: len(changes)=%d cap(paths)=%d, want 0", len(subtree.changes), cap(subtreePaths))
	}

	// Authz-filtered replay denying all paths also avoids revision-sized preallocation.
	denied := &replay{
		repo: repo,
		root: revRoot,
		authz: func(context.Context, string) (bool, error) {
			return false, nil
		},
	}
	deniedPaths, err := denied.relevantChanges(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(denied.changes) != 0 || cap(deniedPaths) != 0 {
		t.Fatalf("authz-denied relevantChanges: len(changes)=%d cap(paths)=%d, want 0", len(denied.changes), cap(deniedPaths))
	}
}
