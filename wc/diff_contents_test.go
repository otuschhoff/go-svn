package wc

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/ra/inmem"
	"github.com/otuschhoff/go-svn/svn"
)

func TestDiffCopiedFileCallbackFailure(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repo := inmem.NewRepository("memory://diff", "uuid")
	repo.AddRevision(inmem.Revision{Root: inmem.Directory(map[string]*inmem.Node{
		"source": inmem.File([]byte("base")),
	})})
	session, err := repo.Open("memory://diff")
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, session)
	root := filepath.Join(t.TempDir(), "wc")
	db, err := Checkout(ctx, session, root, 1, UpdateOptions{Depth: svn.DepthInfinity})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, db)
	copied := filepath.Join(root, "copy")
	if err = db.Copy(ctx, filepath.Join(root, "source"), copied); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(copied, []byte("edited"), 0o600); err != nil {
		t.Fatal(err)
	}

	stop := errors.New("stop diff")
	var base, working io.Reader
	err = db.Diff(ctx, root, svn.DepthInfinity, func(_ context.Context, d *Difference) error {
		if d.Path != copied || d.CopyFromPath != "source" || d.BaseChecksum == nil || !d.BaseChecksum.Equal(svn.Sum(svn.ChecksumSHA1, []byte("base"))) {
			t.Fatalf("copied node = %+v", d)
		}
		base, working = d.Base, d.Working
		if data, readErr := io.ReadAll(base); readErr != nil || string(data) != "base" {
			t.Fatalf("base = %q, %v", data, readErr)
		}
		if data, readErr := io.ReadAll(working); readErr != nil || string(data) != "edited" {
			t.Fatalf("working = %q, %v", data, readErr)
		}
		return stop
	})
	if !errors.Is(err, stop) || errors.Unwrap(err) != nil {
		t.Fatalf("Diff returned %v, want direct callback error", err)
	}
	for name, reader := range map[string]io.Reader{"base": base, "working": working} {
		if _, readErr := reader.Read(make([]byte, 1)); !errors.Is(readErr, os.ErrClosed) {
			t.Errorf("%s reader after callback: %v, want closed file", name, readErr)
		}
	}
}

func TestDiffSelectBeforeOpen(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	db := createTestWorkingCopy(t)
	defer testutil.Close(t, db)
	path := filepath.Join(db.RootPath(), "added")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := db.Add(ctx, path, AddOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	unexpected := func(context.Context, *Difference) error {
		t.Fatal("callback called for missing file")
		return nil
	}
	stop := errors.New("stop selection")
	for _, want := range []error{nil, stop} {
		err := db.diff(ctx, path, svn.DepthEmpty, func(*Status, *Info) (bool, error) {
			return false, want
		}, unexpected)
		if !errors.Is(err, want) || errors.Unwrap(err) != nil {
			t.Errorf("selection returned %v, want %v", err, want)
		}
	}
	err := db.Diff(ctx, path, svn.DepthEmpty, unexpected)
	pathErr, ok := errors.AsType[*os.PathError](err)
	if !ok || pathErr.Path != path || !errors.Is(err, os.ErrNotExist) || err.Error() != pathErr.Error() {
		t.Fatalf("missing file diagnostic = %v, want original path error", err)
	}
}
