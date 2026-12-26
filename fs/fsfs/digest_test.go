package fsfs

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/svn"
)

func TestFileChecksumFNV1a32(t *testing.T) {
	t.Parallel()
	f := concurrentRepo(t)
	ctx := t.Context()
	txn, err := f.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	r, err := txn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r.MakeFile(ctx, "/hello.txt"); err != nil {
		t.Fatal(err)
	}
	const payload = "hello fnv1a32"
	if err = r.ApplyText(ctx, "/hello.txt", strings.NewReader(payload)); err != nil {
		t.Fatal(err)
	}
	rev, err := txn.Commit(ctx, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	revRoot, err := f.RevisionRoot(ctx, rev)
	if err != nil {
		t.Fatal(err)
	}
	got, err := revRoot.FileChecksum(ctx, "/hello.txt", svn.ChecksumFNV1a32)
	if err != nil {
		t.Fatalf("FileChecksum(FNV1a32): %v", err)
	}
	want := svn.Sum(svn.ChecksumFNV1a32, []byte(payload))
	if !got.Equal(want) {
		t.Fatalf("FNV1a32 = %s, want %s", got.Hex(), want.Hex())
	}
}

func TestDigestIndex(t *testing.T) {
	t.Parallel()
	f := concurrentRepo(t)
	ctx := t.Context()
	txn, e := f.BeginTxn(ctx, 0)
	if e != nil {
		t.Fatal(e)
	}
	r, e := txn.Root(ctx)
	if e != nil {
		t.Fatal(e)
	}
	if e = r.MakeDir(ctx, "/a"); e != nil {
		t.Fatal(e)
	}
	for _, p := range []string{"/a/go", "/a/apache", "/else"} {
		if e = r.MakeFile(ctx, p); e != nil {
			t.Fatal(e)
		}
	}
	if _, e = txn.Commit(ctx, nil, false); e != nil {
		t.Fatal(e)
	}
	lock := func(p string) {
		if _, e := f.Lock(ctx, p, "opaquelocktoken:"+randomUUID(), "user", "", time.Time{}, false); e != nil {
			t.Fatal(e)
		}
	}
	lock("/a/go")
	t.Run("apache", func(t *testing.T) {
		if _, e := exec.LookPath("svnadmin"); e != nil {
			t.Skip(e)
		}
		if out, e := svnCommand(t, "svnadmin", "lslocks", f.path).CombinedOutput(); e != nil || !strings.Contains(string(out), "/a/go") {
			t.Fatalf("%v: %s", e, out)
		}
		if out, e := svnCommand(t, "svnadmin", "lock", f.path, "/a/apache", "user", os.DevNull).CombinedOutput(); e != nil {
			t.Fatalf("%v: %s", e, out)
		}
		data, e := os.ReadFile(f.lockPath(lockDigest("/")))
		if e != nil || !strings.Contains(string(data), lockDigest("/a/apache")) {
			t.Fatalf("root digest: %s %v", data, e)
		}
		got, e := f.GetLocks(t.Context(), "/", svn.DepthInfinity)
		if e != nil || got["/a/apache"] == nil {
			t.Fatalf("%v %v", got, e)
		}
	})
	lock("/else")
	// A dangling entry deterministically simulates ENOENT between enumeration and open.
	lock("/a/2")
	missing := f.lockPath(lockDigest("/a/2"))
	if err := os.Remove(missing); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing", missing); err != nil {
		t.Fatal(err)
	}
	if e := os.Remove(f.lockPath(lockDigest("/a/go"))); e != nil {
		t.Fatal(e)
	}
	if got, e := f.GetLocks(ctx, "/", svn.DepthInfinity); e != nil || got["/else"] == nil {
		t.Fatalf("disappearing child: %v %v", got, e)
	}
	if e := os.Chmod(f.lockPath(lockDigest("/else")), 0o600); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(f.lockPath(lockDigest("/else")), []byte("bad"), 0o600); e != nil {
		t.Fatal(e)
	}
	if _, e := f.GetLocks(ctx, "/a", svn.DepthInfinity); e != nil {
		t.Fatal(e)
	}
}
