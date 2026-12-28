package fsfs

import (
	"errors"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestLegacyAllocation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f, err := Create(ctx, filepath.Join(t.TempDir(), "repo"), CreateOptions{Format: 1})
	if err != nil {
		t.Fatal(err)
	}
	begin := func(name string) *Transaction {
		t.Helper()
		txn, err := f.BeginTxn(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}
		if txn.Name() != name {
			t.Fatalf("got txn %s, want %s", txn.Name(), name)
		}
		return txn.(*Transaction)
	}
	first, second := begin("0-1"), begin("0-2")
	for _, txn := range []*Transaction{first, second} {
		if err := txn.root.MakeDir(ctx, "/"+txn.Name()); err != nil {
			t.Fatal(err)
		}
	}
	for _, txn := range []*Transaction{second, first} {
		if _, err := txn.Commit(ctx, nil, false); err != nil {
			t.Fatal(err)
		}
	}
	current := filepath.Join(f.path, "db", "current")
	if got := testutil.ReadFile(t, current); string(got) != "2 3 1\n" {
		t.Fatalf("current: %q", got)
	}
	for _, name := range []string{"txn-current", "txn-current-lock", "txn-protorevs", "rep-cache.db", "min-unpacked-rev"} {
		if _, err := os.Stat(filepath.Join(f.path, "db", name)); !os.IsNotExist(err) {
			t.Errorf("unexpected %s: %v", name, err)
		}
	}
	reused := begin("0-1")
	if err := reused.root.MakeDir(ctx, "/new"); err != nil {
		t.Fatal(err)
	}
	if err := replaceFileAtomicWith(current, []byte("2 bad! 1\n"), txnFileMode, true, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := reused.Commit(ctx, nil, false); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("malformed current: %v", err)
	}
	if err := reused.Abort(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestLegacyChangedPathKinds(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f, err := Create(ctx, filepath.Join(t.TempDir(), "repo"), CreateOptions{Format: 3})
	txnOK(t, err)
	for base := range svn.Revnum(2) {
		txn, err := f.BeginTxn(ctx, base)
		txnOK(t, err)
		root, err := txn.Root(ctx)
		txnOK(t, err)
		want := map[string]svn.NodeKind{"/A/f": svn.NodeFile, "/A/d": svn.NodeDir}
		if base == 0 {
			want["/A"] = svn.NodeDir
			txnOK(t, root.MakeDir(ctx, "/A"))
			txnOK(t, root.MakeFile(ctx, "/A/f"))
			txnOK(t, root.MakeDir(ctx, "/A/d"))
		} else {
			// log_tests.py:2185-2201 deletes children of both the original and the new copy.
			txnOK(t, root.Copy(ctx, 1, "/A", "/B"))
			want["/B"], want["/B/f"], want["/B/d"] = svn.NodeDir, svn.NodeFile, svn.NodeDir
			for _, dir := range []string{"/A", "/B"} {
				txnOK(t, root.Delete(ctx, dir+"/f"))
				txnOK(t, root.Delete(ctx, dir+"/d"))
			}
		}
		rev, err := txn.Commit(ctx, nil, false)
		txnOK(t, err)
		committed, err := f.RevisionRoot(ctx, rev)
		txnOK(t, err)
		changes, err := committed.PathsChanged(ctx)
		txnOK(t, err)
		for name, kind := range want {
			if got := changes[name].NodeKind; got != kind {
				t.Errorf("r%d %s: got %v, want %v", rev, name, got, kind)
			}
		}
	}
}

func TestLegacyWrites(t *testing.T) {
	t.Parallel()
	for _, tool := range []string{"svnadmin", "svnmucc", "svnlook"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(err)
		}
	}
	for _, version := range []string{"1.3", "1.4", "1.5"} {
		t.Run(version, func(t *testing.T) {
			ctx := t.Context()
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			run := func(tool string, args ...string) string {
				t.Helper()
				out, err := svnCommand(t, tool, args...).CombinedOutput()
				if err != nil {
					t.Fatalf("%s %v: %v\n%s", tool, args, err, out)
				}
				return strings.TrimSpace(string(out))
			}
			dir := t.TempDir()
			repo, ref := filepath.Join(dir, "repo"), filepath.Join(dir, "ref")
			for _, p := range []string{repo, ref} {
				run("svnadmin", "create", "--compatible-version", version, p)
			}
			u := (&url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(filepath.ToSlash(ref), "/")}).String()
			file := filepath.Join(dir, "file")
			check(os.WriteFile(file, []byte("contents"), 0o600))
			f, err := Open(ctx, repo)
			check(err)
			for base := range svn.Revnum(3) {
				txn, beginTxnErr := f.BeginTxn(ctx, base)
				check(beginTxnErr)
				if got := run("svnadmin", "lstxns", repo); got != txn.Name() {
					t.Fatalf("lstxns: %s", got)
				}
				root, beginTxnErr := txn.Root(ctx)
				check(beginTxnErr)
				switch base {
				case svn.InvalidRevnum:
					t.Fatal("invalid base revision")
				case 0:
					check(root.MakeDir(ctx, "/A"))
					check(root.MakeFile(ctx, "/A/f"))
					check(root.ApplyText(ctx, "/A/f", strings.NewReader("contents")))
					check(root.ChangeNodeProp(ctx, "/A/f", "x", []byte("y")))
					run("svnmucc", "-m", "add", "mkdir", u+"/A", "put", file, u+"/A/f", "propset", "x", "y", u+"/A/f")
				case 1:
					check(root.Copy(ctx, 1, "/A", "/B"))
					run("svnmucc", "-m", "copy", "cp", "1", u+"/A", u+"/B")
				case 2:
					check(root.Delete(ctx, "/B"))
					run("svnmucc", "-m", "delete", "rm", u+"/B")
				}
				if base != 0 {
					txn, beginTxnErr = f.OpenTxn(ctx, txn.Name())
					check(beginTxnErr)
				}
				if got := run("svnlook", "cat", "-t", txn.Name(), repo, "A/f"); got != "contents" {
					t.Fatalf("svnlook: %s", got)
				}
				rev, beginTxnErr := txn.Commit(ctx, nil, false)
				check(beginTxnErr)
				for _, path := range []string{filepath.Join(repo, "db", "current"), f.unpackedRevisionPath(rev)} {
					got := testutil.ReadFile(t, path)
					want := testutil.ReadFile(t, ref+strings.TrimPrefix(path, repo))
					if string(got) != string(want) {
						t.Errorf("%s: got %q, Apache wrote %q", path, got, want)
					}
				}
			}
			run("svnadmin", "verify", repo)
			if version == "1.3" {
				run("svnadmin", "upgrade", repo)
				f, err = Open(ctx, repo)
				check(err)
				txn, err := f.BeginTxn(ctx, 3)
				check(err)
				root, err := txn.Root(ctx)
				check(err)
				check(root.MakeDir(ctx, "/dir"))
				_, err = txn.Commit(ctx, nil, false)
				check(err)
				run("svnadmin", "verify", repo)
			}
		})
	}
}
