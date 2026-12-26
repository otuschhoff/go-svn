package fsfs

import (
	"bytes"
	"errors"
	"io"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func txnOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func reopen(t *testing.T, repo, name string) fs.Txn {
	t.Helper()
	f, err := Open(t.Context(), repo)
	txnOK(t, err)
	var opener fs.TxnOpener = f
	tx, err := opener.OpenTxn(t.Context(), name)
	txnOK(t, err)
	return tx
}

func txnTool(t *testing.T, cmd string, args ...string) string {
	t.Helper()
	if _, err := exec.LookPath(cmd); err != nil {
		t.Skip(cmd + " unavailable")
	}
	command, err := testutil.SVNCommand(t.Context(), cmd, args...)
	txnOK(t, err)
	out, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v: %s", cmd, args, err, out)
	}
	return string(out)
}

func TestOpenTxn(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	var want string
	var rev []byte
	for _, again := range []bool{false, true} {
		repo := filepath.Join(t.TempDir(), "repo")
		txnTool(t, "svnadmin", "create", repo)
		f, err := Open(ctx, repo)
		txnOK(t, err)
		tx, err := f.BeginTxn(ctx, 0)
		txnOK(t, err)
		r, err := tx.Root(ctx)
		txnOK(t, err)
		txnOK(t, tx.ChangeProperty(ctx, "svn:log", []byte("msg")))
		txnOK(t, r.MakeDir(ctx, "/a"))
		txnOK(t, r.MakeFile(ctx, "/a/f"))
		txnOK(t, r.ApplyText(ctx, "/a/f", strings.NewReader("first")))
		txnOK(t, r.ChangeNodeProp(ctx, "/a/f", "x", []byte("val")))
		txnOK(t, r.MakeFile(ctx, "/a/g"))
		txnOK(t, r.Delete(ctx, "/a/g"))
		if again {
			txnOK(t, f.Close())
			old := tx
			tx = reopen(t, repo, tx.Name())
			r, err = tx.Root(ctx)
			txnOK(t, err)
			if !maps.Equal(old.(*Transaction).changes, tx.(*Transaction).changes) {
				t.Fatal("different changes")
			}
		}
		p, err := tx.Properties(ctx)
		txnOK(t, err)
		if string(p["svn:log"]) != "msg" {
			t.Fatal(p)
		}
		p, err = r.NodeProps(ctx, "/a/f")
		txnOK(t, err)
		if string(p["x"]) != "val" {
			t.Fatal(p)
		}
		var b bytes.Buffer
		txnOK(t, r.FileContents(ctx, "/a/f", &b))
		if b.String() != "first" {
			t.Fatal(b.String())
		}
		txnOK(t, r.MakeFile(ctx, "/a/h"))
		txnOK(t, r.ApplyText(ctx, "/a/h", strings.NewReader("second")))
		_, err = tx.Commit(ctx, nil, false)
		txnOK(t, err)
		txnTool(t, "svnadmin", "verify", repo)
		if got := txnTool(t, "svnlook", "cat", repo, "a/h"); got != "second" {
			t.Fatal(got)
		}
		raw, err := os.ReadFile(f.unpackedRevisionPath(1))
		txnOK(t, err)
		if again && !bytes.Equal(raw, rev) {
			t.Fatal("revision bytes differ")
		}
		rev = raw
		dump := regexp.MustCompile(`UUID: .*|[0-9-]{10}T[0-9:.]+Z`).ReplaceAllString(txnTool(t, "svnadmin", "dump", "-q", repo), "-")
		if again && dump != want {
			t.Fatalf("different dump: %s", dump)
		}
		want = dump
	}
}

func TestOpenTxnNestedCopies(t *testing.T) {
	t.Parallel()
	type revision struct {
		ids, dump string
		raw       []byte
	}
	identity := regexp.MustCompile(`(?m)^(?:id|pred|cpath|copyroot|copyfrom): .*`)
	build := func(mode string) [2]revision {
		repo := filepath.Join(t.TempDir(), "repo")
		txnTool(t, "svnadmin", "create", repo)
		u := (&url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(filepath.ToSlash(repo), "/")}).String()
		commit := func(actions string) {
			txnTool(t, "svnmucc", append([]string{"-U", u, "-m", "msg"}, strings.Fields(actions)...)...)
		}
		commit("mkdir a mkdir a/d")
		// The two copies of /a/b share a node ID and copyroot, but need
		// distinct copy IDs in r3 that survive an edit at their new paths in r4.
		commit("cp 1 a a/b")
		if mode == "apache" {
			commit("cp 2 a x cp 2 a x/y propset k w x/y/b/d propset k v x/b/d")
			commit("propset k w x/y/b propset k v x/b")
		} else {
			f, err := Open(t.Context(), repo)
			txnOK(t, err)
			for i, suffix := range []string{"/d", ""} {
				tx, err := f.BeginTxn(t.Context(), svn.Revnum(2+i))
				txnOK(t, err)
				r, err := tx.Root(t.Context())
				txnOK(t, err)
				step := func(err error) {
					t.Helper()
					txnOK(t, err)
					if mode == "reopen" {
						tx = reopen(t, repo, tx.Name())
						r, err = tx.Root(t.Context())
						txnOK(t, err)
					}
				}
				if i == 0 {
					step(r.Copy(t.Context(), 2, "/a", "/x"))
					step(r.Copy(t.Context(), 2, "/a", "/x/y"))
				}
				step(r.ChangeNodeProp(t.Context(), "/x/y/b"+suffix, "k", []byte("w")))
				step(r.ChangeNodeProp(t.Context(), "/x/b"+suffix, "k", []byte("v")))
				_, err = tx.Commit(t.Context(), nil, false)
				txnOK(t, err)
			}
		}
		txnTool(t, "svnadmin", "verify", repo)
		var result [2]revision
		for i, rev := range []string{"3", "4"} {
			raw := testutil.ReadFile(t, filepath.Join(repo, "db/revs/0", rev))
			ids := strings.Join(identity.FindAllString(string(raw), -1), "\n")
			_, dump, found := strings.Cut(txnTool(t, "svnadmin", "dump", "-q", "--incremental", "-r", rev, repo), "Node-path:")
			if !found || ids == "" {
				t.Fatalf("%s r%s: missing dump or node records", mode, rev)
			}
			result[i] = revision{ids, dump, raw}
		}
		return result
	}
	apache, memory, reopened := build("apache"), build("memory"), build("reopen")
	for i, want := range apache {
		if got := memory[i]; got.ids != want.ids || got.dump != want.dump {
			t.Errorf("r%d got:\n%s\n%s\nApache:\n%s\n%s", i+3, got.ids, got.dump, want.ids, want.dump)
		}
		if !bytes.Equal(memory[i].raw, reopened[i].raw) {
			t.Errorf("r%d differs after reopen", i+3)
		}
	}
}

func TestOpenTxnWriters(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	if repo := os.Getenv("GO_SVN_TEST_BUSY_REPO"); repo != "" {
		f, err := Open(ctx, repo)
		txnOK(t, err)
		if _, err = f.OpenTxn(ctx, os.Getenv("GO_SVN_TEST_BUSY_NAME")); !errors.Is(err, svn.ErrFSRepBeingWritten) {
			t.Fatalf("cross-process lock: %v", err)
		}
		return
	}
	repo := filepath.Join(t.TempDir(), "repo")
	f, err := Create(ctx, repo, CreateOptions{})
	txnOK(t, err)
	tx, err := f.BeginTxn(ctx, 0)
	txnOK(t, err)
	tx = reopen(t, repo, tx.Name())
	r, err := tx.Root(ctx)
	txnOK(t, err)
	txnOK(t, r.MakeFile(ctx, "/a"))
	other := reopen(t, repo, tx.Name())
	s, err := other.Root(ctx)
	txnOK(t, err)
	executable, err := os.Executable()
	txnOK(t, err)
	rd, wr := io.Pipe()
	done := make(chan error, 1)
	go func() {
		applyErr := r.ApplyText(ctx, "/a", rd)
		done <- errors.Join(applyErr, rd.CloseWithError(applyErr))
	}()
	_, err = wr.Write([]byte("ok"))
	txnOK(t, err)
	cmd := exec.CommandContext(ctx, executable, "-test.run=^TestOpenTxnWriters$") //nolint:gosec // Only rerun this test binary with a fixed test name.
	cmd.Env = append(os.Environ(), "GO_SVN_TEST_BUSY_REPO="+repo, "GO_SVN_TEST_BUSY_NAME="+tx.Name())
	out, subErr := cmd.CombinedOutput()
	err = s.MakeDir(ctx, "/lost")
	testutil.Close(t, wr)
	txnOK(t, <-done)
	if subErr != nil {
		t.Fatalf("subprocess: %v: %s", subErr, out)
	}
	if !errors.Is(err, svn.ErrFSRepBeingWritten) {
		t.Fatalf("concurrent: %v", err)
	}
	if _, err = s.CheckPath(ctx, "/a"); !errors.Is(err, svn.ErrFSTxnOutOfDate) {
		t.Fatal("stale read")
	}
	if _, err = other.Commit(ctx, nil, false); !errors.Is(err, svn.ErrFSTxnOutOfDate) {
		t.Fatal("stale commit")
	}
	fresh := reopen(t, repo, tx.Name())
	freshRoot, err := fresh.Root(ctx)
	txnOK(t, err)
	var got bytes.Buffer
	txnOK(t, freshRoot.FileContents(ctx, "/a", &got))
	if got.String() != "ok" {
		t.Fatal(got.String())
	}
	txnOK(t, fresh.Abort(ctx))
	if _, err := f.OpenTxn(ctx, tx.Name()); !errors.Is(err, svn.ErrFSNoSuchTransaction) {
		t.Fatal(err)
	}
	t.Run("lstxns", func(t *testing.T) {
		if out := txnTool(t, "svnadmin", "lstxns", repo); out != "" {
			t.Fatal(out)
		}
	})
}

func TestOpenTxnMissingNextIDs(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := concurrentRepo(t)
	tx, err := f.BeginTxn(ctx, 0)
	txnOK(t, err)
	txnOK(t, os.Remove(tx.(*Transaction).path("next-ids")))
	_, err = f.OpenTxn(ctx, tx.Name())
	if !errors.Is(err, os.ErrNotExist) || !strings.HasPrefix(err.Error(), "read next transaction IDs:") {
		t.Fatalf("missing next-ids: %v", err)
	}
	txnOK(t, tx.Abort(ctx))
}

func TestOpenTxnInterruptedProto(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := concurrentRepo(t)
	tx, err := f.BeginTxn(ctx, 0)
	txnOK(t, err)
	r, err := tx.Root(ctx)
	txnOK(t, err)
	txnOK(t, r.MakeFile(ctx, "/a"))
	txnOK(t, r.ApplyText(ctx, "/a", strings.NewReader("first")))
	txnOK(t, f.Close())
	file := tx.(*Transaction).protorevPath()
	txnOK(t, appendFile(file, []byte("partial delta")))
	tx = reopen(t, f.Path(), tx.Name())
	r, err = tx.Root(ctx)
	txnOK(t, err)
	txnOK(t, r.ApplyText(ctx, "/a", strings.NewReader("second")))
	tx = reopen(t, f.Path(), tx.Name())
	txnOK(t, os.Truncate(file, 1))
	if _, err = f.OpenTxn(ctx, tx.Name()); !errors.Is(err, svn.ErrFSIndexInconsistent) {
		t.Fatalf("short protorev: %v", err)
	}
	txnOK(t, tx.Abort(ctx))
}

func TestOpenTxnPhysical(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repo := filepath.Join(t.TempDir(), "repo")
	f, err := Create(ctx, repo, CreateOptions{Format: 6})
	txnOK(t, err)
	tx, err := f.BeginTxn(ctx, 0)
	txnOK(t, err)
	r, err := tx.Root(ctx)
	txnOK(t, err)
	txnOK(t, r.MakeFile(ctx, "/a"))
	txnOK(t, r.ApplyText(ctx, "/a", strings.NewReader("old")))
	txnOK(t, r.ApplyText(ctx, "/a", strings.NewReader("new")))
	txnOK(t, f.Close())
	tx = reopen(t, repo, tx.Name())
	_, err = tx.Commit(ctx, nil, false)
	txnOK(t, err)
	root, err := f.RevisionRoot(ctx, 1)
	txnOK(t, err)
	var got bytes.Buffer
	txnOK(t, root.FileContents(ctx, "/a", &got))
	if got.String() != "new" {
		t.Fatal(got.String())
	}
}

func TestOpenTxnCorruptBoundsAndCycle(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("negative physical rep offset", func(t *testing.T) {
		t.Parallel()
		repo := filepath.Join(t.TempDir(), "repo")
		f, err := Create(ctx, repo, CreateOptions{Format: 6})
		txnOK(t, err)
		defer func() { _ = f.Close() }()
		tx, err := f.BeginTxn(ctx, 0)
		txnOK(t, err)
		r, err := tx.Root(ctx)
		txnOK(t, err)
		txnOK(t, r.MakeFile(ctx, "/a"))
		txnOK(t, r.ApplyText(ctx, "/a", strings.NewReader("payload")))
		raw := tx.(*Transaction)
		nodeFile := raw.path("node._0.0")
		data := testutil.ReadFile(t, nodeFile)
		// Replace "text: -1 0 " with MinInt64 so protoSize - n.offset would overflow without a < 0 guard.
		corrupt := strings.Replace(string(data), "text: -1 0 ", "text: -1 -9223372036854775808 ", 1)
		txnOK(t, os.WriteFile(nodeFile, []byte(corrupt), 0o600))
		if _, err = f.OpenTxn(ctx, tx.Name()); !errors.Is(err, svn.ErrFSCorrupt) {
			t.Fatalf("negative offset OpenTxn = %v, want ErrFSCorrupt", err)
		}
	})

	t.Run("cyclic mutable directory children", func(t *testing.T) {
		t.Parallel()
		f := concurrentRepo(t)
		tx, err := f.BeginTxn(t.Context(), 0)
		txnOK(t, err)
		r, err := tx.Root(t.Context())
		txnOK(t, err)
		txnOK(t, r.MakeDir(t.Context(), "/sub"))
		raw := tx.(*Transaction)
		// Point /sub's children hash back at the mutable root node ID 0.0.t<txn>.
		cycleChildren := "K 4\nloop\nV " + strconv.Itoa(len("dir 0.0.t"+tx.Name())) + "\ndir 0.0.t" + tx.Name() + "\nEND\n"
		txnOK(t, os.WriteFile(raw.path("node._0.0.children"), []byte(cycleChildren), 0o600))
		if _, err = f.OpenTxn(t.Context(), tx.Name()); !errors.Is(err, svn.ErrFSCorrupt) {
			t.Fatalf("cyclic children OpenTxn = %v, want ErrFSCorrupt", err)
		}
	})
}

func TestOpenTxnApache(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	repo := filepath.Join(dir, "repo")
	txnTool(t, "svnadmin", "create", repo)
	src := filepath.Join(dir, "src")
	txnOK(t, os.WriteFile(src, []byte("old"), 0o600))
	txnTool(t, "svnmucc", "-m", "base", "-U", "file://"+repo, "mkdir", "a", "put", src, "a/b")
	// Snapshot while pre-commit still owns the transaction, before RA aborts it.
	txnOK(t, os.WriteFile(filepath.Join(repo, "hooks", "pre-commit"), []byte("#!/bin/sh\ncp -R \"$1\" \"$1.snap\"\nexit 1\n"), 0o755))
	txnOK(t, os.WriteFile(src, []byte("new"), 0o600))
	cmd, err := testutil.SVNCommand(ctx, "svnmucc", "-m", "edit", "-U", "file://"+repo, "cp", "1", "a", "c", "put", src, "c/b", "put", src, "c/new", "mkdir", "m", "propset", "x", "y", "m", "put", src, "m/g")
	txnOK(t, err)
	if out, hookErr := cmd.CombinedOutput(); hookErr == nil || !bytes.Contains(out, []byte("E165001")) {
		t.Fatalf("hook: %v %s", hookErr, out)
	}
	repo += ".snap"
	tx := reopen(t, repo, strings.TrimSpace(txnTool(t, "svnadmin", "lstxns", repo)))
	r, err := tx.Root(ctx)
	txnOK(t, err)
	txnOK(t, r.MakeFile(ctx, "/m/h"))
	txnOK(t, r.ApplyText(ctx, "/m/h", strings.NewReader("more")))
	txnOK(t, r.Copy(ctx, 1, "/a", "/d"))
	tx = reopen(t, repo, tx.Name())
	_, err = tx.Commit(ctx, nil, false)
	txnOK(t, err)
	txnTool(t, "svnadmin", "verify", repo)
	for path, want := range map[string]string{"c/b": "new", "c/new": "new", "d/b": "old", "m/g": "new", "m/h": "more"} {
		if got := txnTool(t, "svnlook", "cat", repo, path); got != want {
			t.Fatal(path, got)
		}
	}
}
