package fsfs

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestDigestIndex(t *testing.T) {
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
		if out, e := testutil.SVNCommand(t.Context(), "svnadmin", "lslocks", f.path).CombinedOutput(); e != nil || !strings.Contains(string(out), "/a/go") {
			t.Fatalf("%v: %s", e, out)
		}
		if out, e := testutil.SVNCommand(t.Context(), "svnadmin", "lock", f.path, "/a/apache", "user", os.DevNull).CombinedOutput(); e != nil {
			t.Fatalf("%v: %s", e, out)
		}
		data, e := os.ReadFile(f.lockPath(lockDigest("/")))
		if e != nil || !strings.Contains(string(data), lockDigest("/a/apache")) {
			t.Fatalf("root digest: %s %v", data, e)
		}
		got, e := f.GetLocks(ctx, "/", svn.DepthInfinity)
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
