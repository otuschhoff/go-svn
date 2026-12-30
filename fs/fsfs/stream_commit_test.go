package fsfs

import (
	"bytes"
	"errors"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestStoredAndGeneratedDeltas(t *testing.T) {
	ctx := t.Context()
	f, err := Create(ctx, filepath.Join(t.TempDir(), "repo"), CreateOptions{ShardSize: 3})
	txnOK(t, err)
	defer testutil.Close(t, f)
	data := bytes.Repeat([]byte("abcdef"), 50000)
	cacheCommit(t, f, data, "/a", "/shared")
	tx, err := f.BeginTxn(ctx, 1)
	txnOK(t, err)
	root, err := tx.Root(ctx)
	txnOK(t, err)
	want := data[1 : len(data)/2]
	txnOK(t, root.ApplyText(ctx, "/a", bytes.NewReader(want)))
	_, err = tx.Commit(ctx, nil, false)
	txnOK(t, err)
	src, err := f.RevisionRoot(ctx, 1)
	txnOK(t, err)
	dst, err := f.RevisionRoot(ctx, 2)
	txnOK(t, err)
	// Exercise the same stream through a pack when stock tools are available.
	if admin, lookPathErr := exec.LookPath("svnadmin"); lookPathErr == nil {
		pack, commandErr := testutil.SVNCommand(t.Context(), admin, "pack", f.path)
		if commandErr != nil {
			t.Fatal(commandErr)
		}
		if out, combinedOutputErr := pack.CombinedOutput(); combinedOutputErr != nil {
			t.Fatalf("%v: %s", combinedOutputErr, out)
		}
		txnOK(t, f.Verify(ctx, 0, 2))
	}
	// A read must not need a writable temporary directory.
	for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(key, filepath.Join(f.path, "missing"))
	}
	var full bytes.Buffer
	txnOK(t, dst.FileContents(ctx, "/a", &full))
	if !bytes.Equal(full.Bytes(), want) {
		t.Fatal("wrong expanded contents")
	}
	for _, tc := range []struct {
		from, to       fs.Root
		source, target []byte
		stored         bool
	}{
		{nil, src, nil, data, true}, {src, dst, data, want, true}, {dst, src, data, data, false}, {nil, dst, nil, want, false},
	} {
		stream, getFileDeltaErr := tc.to.GetFileDelta(ctx, tc.from, "/shared", "/a")
		txnOK(t, getFileDeltaErr)
		if _, stored := stream.(*cleanupWindowReader).WindowReader.(*baseStream); stored != tc.stored {
			t.Fatalf("stored=%v, want %v", stored, tc.stored)
		}
		var out bytes.Buffer
		_, getFileDeltaErr = delta.Apply(bytes.NewReader(tc.source), &out, stream, nil)
		txnOK(t, getFileDeltaErr)
		if r := stream.(*cleanupWindowReader); r.target != nil || r.source != nil {
			t.Fatal("delta readers still open at EOF")
		}
		if !bytes.Equal(out.Bytes(), tc.target) {
			t.Fatal("wrong delta result")
		}
	}
	stream, err := dst.GetFileDelta(ctx, src, "/a", "/a")
	txnOK(t, err)
	// Force a bad checksum on the stored path; it must not be bypassed.
	r := stream.(*cleanupWindowReader)
	rep := *r.target.rep
	rep.SHA1 = "bad"
	r.target.rep = &rep
	_, err = delta.Apply(bytes.NewReader(data), io.Discard, stream, nil)
	if !errors.Is(err, svn.ErrChecksumMismatch) {
		t.Fatal(err)
	}
	if r.target != nil || r.source != nil {
		t.Fatal("delta readers still open after checksum error")
	}
}

func TestCommitConfiguredPages(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repo := concurrentRepo(t).path
	config := filepath.Join(repo, "db", "fsfs.conf")
	txnOK(t, os.WriteFile(config, []byte("[io]\nl2p-page-size = 4\np2l-page-size = 1\n"), 0o644))
	f, err := Open(ctx, repo)
	txnOK(t, err)
	defer testutil.Close(t, f)
	data := make([]byte, 8192)
	rng := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // Deterministic incompressible test data, not a secret.
	for i := range data {
		data[i] = byte(rng.Uint32() & 0xff)
	}
	cacheCommit(t, f, data, "/a", "/b", "/c", "/d", "/e", "/f", "/g", "/h")
	txnOK(t, f.Verify(ctx, 0, 1))
	file, err := f.openRevision(ctx, 1)
	txnOK(t, err)
	defer func() { _ = file.close() }()
	pages := file.index.revisions[0]
	if len(pages) < 2 || file.index.pageSize != 4 {
		t.Fatal(pages)
	}
	var total int64
	for _, p := range pages {
		total += p.entries
	}
	footer := file.index.footer
	raw, err := file.readRange(ctx, footer.p2lOffset, footer.p2lOffset+32)
	txnOK(t, err)
	v := newSliceVarintReader(raw[len("P2L-INDEX\n"):])
	_, err = v.unsigned()
	txnOK(t, err)
	_, err = v.unsigned()
	txnOK(t, err)
	size, err := v.unsigned()
	txnOK(t, err)
	count, err := v.unsigned()
	txnOK(t, err)
	if size != 1024 || count < 8 {
		t.Fatal(size, count)
	}
	t.Logf("L2P: %d entries, %d pages; P2L: %d bytes, %d pages", total, len(pages), footer.l2pOffset, count)
	root, err := f.RevisionRoot(ctx, 1)
	txnOK(t, err)
	var got bytes.Buffer
	txnOK(t, root.FileContents(ctx, "/h", &got))
	if !bytes.Equal(got.Bytes(), data) {
		t.Fatal("wrong contents")
	}
	t.Run("svnadmin", func(t *testing.T) {
		if _, err := exec.LookPath("svnadmin"); err != nil {
			t.Skip(err)
		}
		verify, verifyErr := testutil.SVNCommand(t.Context(), "svnadmin", "verify", f.path)
		if verifyErr != nil {
			t.Fatal(verifyErr)
		}
		if out, err := verify.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	})
}

func TestTxnDeltaCleanupAndLazyChildren(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := concurrentRepo(t)
	defer testutil.Close(t, f)
	cacheCommit(t, f, []byte("abc"), "/a", "/b")
	tx, err := f.BeginTxn(ctx, 1)
	txnOK(t, err)
	root := tx.(*Transaction).root
	_, err = root.DirEntries(ctx, "/")
	txnOK(t, err)
	bad := svn.Sum(svn.ChecksumMD5, []byte("other"))
	if _, err = root.ApplyTextDelta(ctx, "/a", &bad); !errors.Is(err, svn.ErrChecksumMismatch) {
		t.Fatal(err)
	}
	if root.node.children["a"].lazy || !root.node.children["b"].lazy {
		t.Fatal("should read only a")
	}
	h, err := root.ApplyTextDelta(ctx, "/a", nil)
	txnOK(t, err)
	if err = h.Window(&delta.Window{SourceLength: 4}); !errors.Is(err, svn.ErrSvndiffInvalidOps) {
		t.Fatal(err)
	}
	for _, prefix := range []string{"source-", "delta-"} {
		names, globErr := filepath.Glob(tx.(*Transaction).path(prefix + "*"))
		txnOK(t, globErr)
		if len(names) != 0 {
			t.Fatal(names)
		}
	}
	h, err = root.ApplyTextDelta(ctx, "/a", nil)
	txnOK(t, err)
	txnOK(t, tx.Abort(ctx))
	base := h.(*txnWindowHandler).base
	// On Windows, File.Stat reports an invalid handle instead of os.ErrClosed.
	if _, err := base.ReadAt(make([]byte, 1), 0); !errors.Is(err, os.ErrClosed) {
		t.Fatal("abort did not close abandoned delta base", err)
	}
	if _, err := os.Stat(base.Name()); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("abort did not remove abandoned delta base", err)
	}
}

func TestIndexedConflicts(t *testing.T) {
	t.Parallel()
	local := map[string]fs.PathChange{"/a/b": {Kind: fs.ChangeDelete}, "/foo": {Kind: fs.ChangeModify, TextModified: true}}
	parents := changedParents(local)
	for _, tc := range []struct {
		name string
		kind fs.ChangeKind
		want string
	}{
		{"/", fs.ChangeDelete, "/"}, {"/a", fs.ChangeReplace, "/a"}, {"/a", fs.ChangeModify, ""}, {"/a/b/c", fs.ChangeAdd, "/a/b"}, {"/a/bb", fs.ChangeDelete, ""}, {"/foo", fs.ChangeModify, ""}, {"/foo", fs.ChangeDelete, "/foo"},
	} {
		if got := conflictPath(local, parents, tc.name, fs.PathChange{Kind: tc.kind, PropsModified: true}); got != tc.want {
			t.Errorf("%s: got %q want %q", tc.name, got, tc.want)
		}
	}
}
