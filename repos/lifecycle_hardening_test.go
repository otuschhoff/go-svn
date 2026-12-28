package repos

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/fs/fsfs"
	"github.com/otuschhoff/go-svn/mergeinfo"
	"github.com/otuschhoff/go-svn/svn"
)

type typedNilCoreCtx struct {
	parent context.Context //nolint:containedctx // test stub verifying typed-nil context handling
}

func (c *typedNilCoreCtx) Deadline() (time.Time, bool) { return c.parent.Deadline() }
func (c *typedNilCoreCtx) Done() <-chan struct{}       { return c.parent.Done() }
func (c *typedNilCoreCtx) Err() error                  { return c.parent.Err() }
func (c *typedNilCoreCtx) Value(key any) any           { return c.parent.Value(key) }

type negLengthRoot struct{ fs.Root }

func (negLengthRoot) FileLength(context.Context, string) (int64, error) { return -1, nil }

func TestCoreTypedNilGuardsAndLockPathValidation(t *testing.T) {
	t.Parallel()
	var nilCtx context.Context
	var typedNilCtx *typedNilCoreCtx
	var typedNilRoot *fsfs.Root
	var typedNilTxn *fsfs.Transaction
	var typedNilWriter *bytes.Buffer

	repo, err := Create(t.Context(), filepath.Join(t.TempDir(), "repo"), CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	// Zero-value &Repository{} and nil *Repository reject history/location calls cleanly.
	for _, r := range []*Repository{nil, {}} {
		if _, err = r.DatedRevision(nilCtx, time.Now()); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Fatalf("DatedRevision(%+v) = %v, want ErrIncorrectParams", r, err)
		}
		if _, err = r.GetLocations(nilCtx, "/", 0, nil); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Fatalf("GetLocations(%+v) = %v, want ErrIncorrectParams", r, err)
		}
		if err = r.GetLocationSegments(nilCtx, "/", 0, 0, 0, nil); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Fatalf("GetLocationSegments(%+v) = %v, want ErrIncorrectParams", r, err)
		}
		if _, err = r.GetInheritedProps(nilCtx, "/a", 0); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Fatalf("GetInheritedProps(%+v) = %v, want ErrIncorrectParams", r, err)
		}
		if _, err = r.GetMergeinfo(nilCtx, []string{"/"}, 0, mergeinfo.InheritanceExplicit, false); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Fatalf("GetMergeinfo(%+v) = %v, want ErrIncorrectParams", r, err)
		}
		if err = r.LockMany(nilCtx, "", nil, "alice", "", false, nil); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Fatalf("LockMany(%+v) = %v, want ErrIncorrectParams", r, err)
		}
		if err = r.UnlockMany(nilCtx, "", nil, true, nil); !errors.Is(err, svn.ErrIncorrectParams) {
			t.Fatalf("UnlockMany(%+v) = %v, want ErrIncorrectParams", r, err)
		}
	}

	// Typed-nil interfaces never panic in Dirent, ReadFile, CopyFile, or CommitTxn.
	if _, err = repo.Dirent(typedNilCtx, typedNilRoot, "/", svn.DirentAll); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("Dirent(typedNilRoot) = %v, want ErrIncorrectParams", err)
	}
	if _, err = ReadFile(typedNilCtx, typedNilRoot, "/a"); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("ReadFile(typedNilRoot) = %v, want ErrIncorrectParams", err)
	}
	if _, err = ReadFile(typedNilCtx, negLengthRoot{}, "/a"); !errors.Is(err, svn.ErrMalformedFile) {
		t.Fatalf("ReadFile(negative size) = %v, want ErrMalformedFile", err)
	}
	root0, _, err := repo.Root(typedNilCtx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err = CopyFile(typedNilCtx, root0, "/", typedNilWriter); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("CopyFile(typedNilWriter) = %v, want ErrIncorrectParams", err)
	}
	if _, err = repo.CommitTxn(typedNilCtx, typedNilTxn, CommitOptions{}); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("CommitTxn(typedNilTxn) = %v, want ErrIncorrectParams", err)
	}

	// Nil and typed-nil contexts succeed cleanly on valid read operations.
	if rev, datedErr := repo.DatedRevision(typedNilCtx, time.Now()); datedErr != nil || rev != 0 {
		t.Fatalf("DatedRevision(typedNilCtx) = (%d, %v), want (0, nil)", rev, datedErr)
	}
	if _, miErr := repo.GetMergeinfo(typedNilCtx, []string{"/a/b/c"}, 0, mergeinfo.InheritanceInherited, false); !errors.Is(miErr, svn.ErrFSNotFound) && miErr != nil {
		t.Fatalf("GetMergeinfo(typedNilCtx) = %v", miErr)
	}

	// Lock, Unlock, GetLock, and GetLocks reject NUL bytes and "../" traversal segments upfront.
	for _, bad := range []string{"../escape", "a/../b", "bad\x00path"} {
		if _, err = repo.Lock(t.Context(), bad, "", "alice", "", time.Time{}, false); !errors.Is(err, svn.ErrFSPathSyntax) {
			t.Errorf("Lock(%q) = %v, want ErrFSPathSyntax", bad, err)
		}
		if err = repo.Unlock(t.Context(), bad, "opaquelocktoken:1", true); !errors.Is(err, svn.ErrFSPathSyntax) {
			t.Errorf("Unlock(%q) = %v, want ErrFSPathSyntax", bad, err)
		}
		if _, err = repo.GetLock(t.Context(), bad); !errors.Is(err, svn.ErrFSPathSyntax) {
			t.Errorf("GetLock(%q) = %v, want ErrFSPathSyntax", bad, err)
		}
		if _, err = repo.GetLocks(t.Context(), bad, svn.DepthInfinity); !errors.Is(err, svn.ErrFSPathSyntax) {
			t.Errorf("GetLocks(%q) = %v, want ErrFSPathSyntax", bad, err)
		}
	}

	// Nil commitEditor methods return ErrIncorrectParams/nil without panicking.
	var nilEd *commitEditor
	if _, err = nilEd.OpenRoot(t.Context(), 0); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilEditor.OpenRoot = %v, want ErrIncorrectParams", err)
	}
	if err = nilEd.CloseEdit(t.Context()); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilEditor.CloseEdit = %v, want ErrIncorrectParams", err)
	}
	if err = nilEd.AbortEdit(t.Context()); err != nil {
		t.Fatalf("nilEditor.AbortEdit = %v, want nil", err)
	}
}
