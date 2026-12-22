package fsfs

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestExternalPack(t *testing.T) {
	if _, e := exec.LookPath("svnadmin"); e != nil {
		t.Skip(e)
	}
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "repo")
	created, e := Create(ctx, dir, CreateOptions{ShardSize: 4})
	if e != nil {
		t.Fatal(e)
	}
	_ = created.Close()
	cfg := DefaultCacheConfig()
	cfg.RevProps = true
	f, e := OpenWithCache(ctx, dir, NewCache(cfg))
	if e != nil {
		t.Fatal(e)
	}
	for i := svn.Revnum(0); i < 3; i++ {
		txn, txnErr := f.BeginTxn(ctx, i)
		if txnErr != nil {
			t.Fatal(txnErr)
		}
		r, txnErr := txn.Root(ctx)
		if txnErr != nil {
			t.Fatal(txnErr)
		}
		if txnErr = r.MakeFile(ctx, "/x"+string(rune('a'+i))); txnErr != nil {
			t.Fatal(txnErr)
		}
		if _, txnErr = txn.Commit(ctx, nil, false); txnErr != nil {
			t.Fatal(txnErr)
		}
	}
	before, err := f.openRevision(1)
	if err != nil {
		t.Fatal(err)
	}
	defer before.reader.Close()
	if out, packErr := testutil.SVNCommand(t.Context(), "svnadmin", "pack", f.path).CombinedOutput(); packErr != nil {
		t.Fatalf("%v: %s", packErr, out)
	}
	if _, readRangeErr := before.readRange(0, 1); readRangeErr != nil {
		t.Errorf("in-flight read: %v", readRangeErr)
	}
	if _, e = f.RevisionRoot(ctx, 1); e != nil {
		t.Error(e)
	}
	if verifyErr := f.Verify(ctx, 1, 2); verifyErr != nil {
		t.Fatal(verifyErr)
	}
	manifest := filepath.Join(f.path, "db", "revprops", "0.pack", "manifest")
	if _, revisionPropsErr := f.RevisionProps(ctx, 2); revisionPropsErr != nil {
		t.Fatal(revisionPropsErr)
	}
	if f.revprops.usedBytes() == 0 {
		t.Fatal("packed revprops not cached")
	}
	// Apache 1.15 invalidates its local cache, not a revprop-generation file.
	if out, combinedOutputErr := testutil.SVNCommand(t.Context(), "svnadmin", "setrevprop", f.path, "-r2", "oracle", os.DevNull).CombinedOutput(); combinedOutputErr != nil {
		t.Fatalf("setrevprop: %v: %s", combinedOutputErr, out)
	}
	props, err := f.RevisionProps(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := props["oracle"]; !ok {
		t.Fatal("cached revprops hid external edit")
	}
	if _, err := os.Stat(filepath.Join(f.path, "db", "revprop-generation")); !os.IsNotExist(err) {
		t.Fatalf("unexpected generation file: %v", err)
	}
	for _, size := range []int{1, 20000} {
		value := bytes.Repeat([]byte("v"), size)
		if e = f.ChangeRevisionProp(ctx, 2, "test", value, nil, true); e != nil {
			t.Fatal(e)
		}
		data := testutil.ReadFile(t, manifest)
		want := "1.0\n1.0\n1.0\n"
		if size > 1 {
			want = "1.1\n2.1\n3.1\n"
		}
		if string(data) != want {
			t.Errorf("manifest %q, want %q", data, want)
		}
		if out, e := testutil.SVNCommand(t.Context(), "svnlook", "propget", "--revprop", "-r2", f.path, "test").Output(); e != nil || !bytes.Equal(out, value) {
			t.Errorf("svnlook: %v, %d bytes", e, len(out))
		}
	}
	for i := svn.Revnum(1); i <= 3; i++ {
		props, err := f.RevisionProps(ctx, i)
		if err != nil || len(props["svn:date"]) == 0 {
			t.Fatalf("r%d: %v %v", i, props, err)
		}
	}
	if out, e := testutil.SVNCommand(t.Context(), "svnadmin", "verify", "-q", f.path).CombinedOutput(); e != nil {
		t.Fatalf("%v: %s", e, out)
	}
}

func TestUUIDWriteLock(t *testing.T) {
	f := concurrentRepo(t)
	err := f.withDBLock(t.Context(), "write-lock", func() error {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		return f.SetUUID(ctx, randomUUID())
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("SetUUID bypassed write lock: %v", err)
	}
}
