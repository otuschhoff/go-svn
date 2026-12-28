package fsfs

import (
	"bytes"
	"context"
	"crypto/md5"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/svnio"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

type typedNilTxnCtx struct {
	parent context.Context //nolint:containedctx // test stub verifying typed-nil context handling
}

func (c *typedNilTxnCtx) Deadline() (time.Time, bool) { return c.parent.Deadline() }
func (c *typedNilTxnCtx) Done() <-chan struct{}       { return c.parent.Done() }
func (c *typedNilTxnCtx) Err() error                  { return c.parent.Err() }
func (c *typedNilTxnCtx) Value(key any) any           { return c.parent.Value(key) }

type corruptingRenameIO struct {
	repoRoot *os.Root
	revRel   string
	revPath  string
}

func (corruptingRenameIO) SyncFile(f *os.File) error { return syncFile(f) }

func (c corruptingRenameIO) Rename(oldpath, newpath string) error {
	if err := svnio.Rename(oldpath, newpath); err != nil {
		return err
	}
	// Flip a byte in the staged revision file's trailing logical footer checksum
	// so verify-before-commit catches the corruption BEFORE db/current is updated.
	if newpath == c.revPath {
		raw, err := c.repoRoot.ReadFile(c.revRel)
		if err != nil {
			return err
		}
		if len(raw) > 8 {
			raw[len(raw)-4] ^= 0x01
		}
		if err = c.repoRoot.Chmod(c.revRel, 0o600); err != nil {
			return err
		}
		return c.repoRoot.WriteFile(c.revRel, raw, 0o444)
	}
	return nil
}

func TestVerifyBeforeCommitCatchesStagedCorruptionAndPassesValidCommit(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "vbc-repo")
	f, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	testutil.Close(t, f)

	if err = os.WriteFile(filepath.Join(dir, "db", "fsfs.conf"), []byte("[debug]\nverify-before-commit = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err = Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, f) })

	// 1. Valid commit with verify-before-commit = true succeeds and advances HEAD to 1.
	tx1, err := f.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	r1, err := tx1.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r1.MakeFile(ctx, "/ok.txt"); err != nil {
		t.Fatal(err)
	}
	if err = r1.ApplyText(ctx, "/ok.txt", strings.NewReader("verified\n")); err != nil {
		t.Fatal(err)
	}
	if rev, commitErr := tx1.Commit(ctx, nil, false); commitErr != nil || rev != 1 {
		t.Fatalf("Commit(valid verify-before-commit) = (%d, %v), want (1, nil)", rev, commitErr)
	}

	// 2. Corrupted staged revision fails verify-before-commit BEFORE advancing db/current,
	// and cleans up both db/revs/0/2 and db/revprops/0/2.
	repoRoot, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repoRoot.Close() })
	rev2Path := f.unpackedRevisionPath(2)
	rev2Rel, err := filepath.Rel(dir, rev2Path)
	if err != nil {
		t.Fatal(err)
	}
	tx2Iface, err := f.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	tx2 := tx2Iface.(*Transaction)
	t.Cleanup(func() { _ = tx2.Abort(ctx) })
	tx2.io = corruptingRenameIO{repoRoot: repoRoot, revRel: rev2Rel, revPath: rev2Path}
	r2, err := tx2.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r2.MakeFile(ctx, "/corrupt.txt"); err != nil {
		t.Fatal(err)
	}
	if err = r2.ApplyText(ctx, "/corrupt.txt", strings.NewReader("bad\n")); err != nil {
		t.Fatal(err)
	}
	rev, err := tx2.Commit(ctx, nil, false)
	if !errors.Is(err, svn.ErrFSCorrupt) || rev.IsValid() {
		t.Fatalf("Commit(corrupted staged rev) = (%d, %v), want (InvalidRevnum, ErrFSCorrupt)", rev, err)
	}
	if youngest, yErr := f.YoungestRevision(ctx); yErr != nil || youngest != 1 {
		t.Fatalf("YoungestRevision after failed verify-before-commit = (%d, %v), want 1", youngest, yErr)
	}
	for _, orphan := range []string{f.unpackedRevisionPath(2), f.unpackedRevpropPath(2)} {
		if _, statErr := os.Stat(orphan); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("orphan staged file %s remained on disk: %v", orphan, statErr)
		}
	}
}

func TestLinearLayoutDeltaChainPreservedAndRevFileCacheSurvivesCommitAndClose(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Format 2 (LayoutLinear, ShardSize == 0) must treat all revisions as shard 0
	// so repeated edits to a >= 64-byte file continue deltifying rather than breaking
	// at deltaChainShardSizeBase<<shards >= ExpandedSize.
	linDir := filepath.Join(t.TempDir(), "linear")
	lf, err := Create(ctx, linDir, CreateOptions{Format: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, lf) })

	basePayload := strings.Repeat("linear-layout-deltification-line\n", 4) // 132 bytes (< 128<<2 = 512)
	for rev := range svn.Revnum(5) {
		tx, txErr := lf.BeginTxn(ctx, rev)
		if txErr != nil {
			t.Fatal(txErr)
		}
		tr, rootErr := tx.Root(ctx)
		if rootErr != nil {
			t.Fatal(rootErr)
		}
		if rev == 0 {
			if err = tr.MakeFile(ctx, "/f.txt"); err != nil {
				t.Fatal(err)
			}
		}
		if err = tr.ApplyText(ctx, "/f.txt", strings.NewReader(basePayload+string(rune('0'+rev))+"\n")); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Commit(ctx, nil, false); err != nil {
			t.Fatal(err)
		}
	}
	r5Iface, err := lf.RevisionRoot(ctx, 5)
	if err != nil {
		t.Fatal(err)
	}
	node5, err := r5Iface.(*Root).NodeRevisionAt(ctx, "/f.txt")
	if err != nil || node5.Text == nil {
		t.Fatalf("NodeRevisionAt(r5) = (%+v, %v)", node5, err)
	}
	baseRep, err := lf.representationBase(ctx, node5.Text)
	if err != nil || baseRep == nil {
		t.Fatalf("expected r5 representation in linear layout to have a DELTA base, got (%+v, %v)", baseRep, err)
	}

	if runtime.GOOS == "windows" {
		return
	}
	// 2. On POSIX platforms, Commit/Abort keep revFileCache warm instead of flushing
	// open revision handles, and explicit FS.Close() nil-resets revFiles so later reads
	// re-arm ensureRevFileCache().
	f8Dir := filepath.Join(t.TempDir(), "f8")
	f8, err := Create(ctx, f8Dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, f8) })
	if _, err = f8.RevisionRoot(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if f8.revFiles == nil || len(f8.revFiles.entries) == 0 {
		t.Fatal("expected r0 handle to be cached in revFiles")
	}
	tx, err := f8.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err = tx.Abort(ctx); err != nil {
		t.Fatal(err)
	}
	if f8.revFiles == nil || len(f8.revFiles.entries) == 0 {
		t.Fatal("Transaction.Abort unexpectedly evicted revFileCache on POSIX")
	}
	oldPool := f8.revFiles
	if err = f8.Close(); err != nil {
		t.Fatal(err)
	}
	if f8.revFiles != nil {
		t.Fatal("FS.Close did not reset revFiles to nil for cleanup re-arming")
	}

	// A late openRevision racing with FS.Close must not retain its descriptor in
	// the detached closed pool, and releasing it must close the OS handle immediately.
	rev0Path := f8.unpackedRevisionPath(0)
	lateFile, err := os.Open(rev0Path) //nolint:gosec // test repository rev 0 path in t.TempDir()
	if err != nil {
		t.Fatal(err)
	}
	rev0Info, err := lateFile.Stat()
	if err != nil {
		_ = lateFile.Close()
		t.Fatal(err)
	}
	lateEntry := oldPool.put(&cachedRevFile{
		key:  rev0Path,
		file: lateFile,
		info: rev0Info,
		size: rev0Info.Size(),
	})
	if len(oldPool.entries) != 0 || !lateEntry.closed || lateEntry.refs != 1 {
		t.Fatalf("late put into closed pool = (entries=%d closed=%v refs=%d), want (0, true, 1)", len(oldPool.entries), lateEntry.closed, lateEntry.refs)
	}
	var probe [1]byte
	if _, err = lateFile.ReadAt(probe[:], 0); err != nil {
		t.Fatalf("lateFile unreadable before release: %v", err)
	}
	if err = oldPool.release(lateEntry); err != nil {
		t.Fatalf("oldPool.release(lateEntry) = %v", err)
	}
	if _, err = lateFile.ReadAt(probe[:], 0); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("lateFile.ReadAt after release = %v, want os.ErrClosed", err)
	}

	if _, err = f8.RevisionRoot(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if f8.revFiles == nil || f8.revFiles == oldPool {
		t.Fatal("subsequent read after Close did not allocate a fresh revFileCache")
	}
}

func TestTxnAndTxnRootNilTypedNilAndWildcardBaseChecksums(t *testing.T) {
	t.Parallel()
	var nilTxn *Transaction
	var emptyTxn Transaction
	var nilTxnRoot *TxnRoot
	var nilWin *txnWindowHandler
	var nilCtx context.Context
	var typedNil *typedNilTxnCtx
	var typedNilCtx context.Context = typedNil
	var typedNilReader *bytes.Reader
	var readerIface io.Reader = typedNilReader
	var typedNilWriter *bytes.Buffer
	var writerIface io.Writer = typedNilWriter

	if err := nilTxn.Abort(typedNilCtx); err != nil {
		t.Fatalf("nilTxn.Abort = %v, want nil", err)
	}
	if err := emptyTxn.Abort(typedNilCtx); err != nil {
		t.Fatalf("emptyTxn.Abort = %v, want nil", err)
	}
	if _, err := emptyTxn.Root(typedNilCtx); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("emptyTxn.Root = %v, want ErrIncorrectParams", err)
	}
	if _, err := emptyTxn.Properties(typedNilCtx); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("emptyTxn.Properties = %v, want ErrIncorrectParams", err)
	}
	if err := emptyTxn.ChangeProperty(typedNilCtx, "k", []byte("v")); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("emptyTxn.ChangeProperty = %v, want ErrIncorrectParams", err)
	}
	if _, err := nilTxnRoot.CheckPath(nilCtx, "/"); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilTxnRoot.CheckPath = %v, want ErrIncorrectParams", err)
	}
	if _, err := nilTxnRoot.NodeCreatedRevision(nilCtx, "/"); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilTxnRoot.NodeCreatedRevision = %v, want ErrIncorrectParams", err)
	}
	if _, err := nilTxnRoot.BaseNodeUnchanged(nilCtx, "/", 0); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilTxnRoot.BaseNodeUnchanged = %v, want ErrIncorrectParams", err)
	}
	if _, err := nilTxnRoot.NodeProps(nilCtx, "/"); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilTxnRoot.NodeProps = %v, want ErrIncorrectParams", err)
	}
	if _, err := nilTxnRoot.DirEntries(nilCtx, "/"); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilTxnRoot.DirEntries = %v, want ErrIncorrectParams", err)
	}
	if err := nilTxnRoot.FileContents(nilCtx, "/a", &bytes.Buffer{}); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilTxnRoot.FileContents = %v, want ErrIncorrectParams", err)
	}
	if _, err := nilTxnRoot.FileChecksum(nilCtx, "/a", svn.ChecksumMD5); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilTxnRoot.FileChecksum = %v, want ErrIncorrectParams", err)
	}
	if err := nilTxnRoot.MakeDir(nilCtx, "/d"); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilTxnRoot.MakeDir = %v, want ErrIncorrectParams", err)
	}
	if err := nilTxnRoot.MakeFile(nilCtx, "/f"); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilTxnRoot.MakeFile = %v, want ErrIncorrectParams", err)
	}
	if err := nilTxnRoot.Delete(nilCtx, "/f"); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilTxnRoot.Delete = %v, want ErrIncorrectParams", err)
	}
	if err := nilTxnRoot.Copy(nilCtx, 0, "/", "/c"); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilTxnRoot.Copy = %v, want ErrIncorrectParams", err)
	}
	if err := nilTxnRoot.ChangeNodeProp(nilCtx, "/", "k", []byte("v")); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilTxnRoot.ChangeNodeProp = %v, want ErrIncorrectParams", err)
	}
	if err := nilTxnRoot.ApplyText(nilCtx, "/f", strings.NewReader("x")); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilTxnRoot.ApplyText = %v, want ErrIncorrectParams", err)
	}
	if _, err := nilTxnRoot.ApplyTextDelta(nilCtx, "/f", nil); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilTxnRoot.ApplyTextDelta = %v, want ErrIncorrectParams", err)
	}
	if err := nilWin.Window(nil); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilWin.Window = %v, want ErrIncorrectParams", err)
	}
	if err := nilWin.Close(); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilWin.Close = %v, want ErrIncorrectParams", err)
	}

	// Active transaction typed-nil reader/writer and all-zero wildcard base checksums.
	f, err := Create(t.Context(), filepath.Join(t.TempDir(), "txn-repo"), CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, f) })

	tx, err := f.BeginTxn(typedNilCtx, 0)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := tx.Root(typedNilCtx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Properties(typedNilCtx); err != nil {
		t.Fatalf("tx.Properties(typed-nil ctx) = %v", err)
	}
	if err = tr.MakeFile(typedNilCtx, "/w.txt"); err != nil {
		t.Fatal(err)
	}
	if err = tr.ApplyText(typedNilCtx, "/w.txt", readerIface); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("ApplyText(typed-nil reader) = %v, want ErrIncorrectParams", err)
	}
	if err = tr.FileContents(typedNilCtx, "/w.txt", writerIface); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("FileContents(typed-nil writer) = %v, want ErrIncorrectParams", err)
	}

	// Populate initial text, then apply a delta using an all-zero MD5 wildcard base checksum.
	if err = tr.ApplyText(typedNilCtx, "/w.txt", strings.NewReader("initial\n")); err != nil {
		t.Fatal(err)
	}
	zeroMD5 := &svn.Checksum{Kind: svn.ChecksumMD5, Digest: make([]byte, md5.Size)}
	wh, err := tr.ApplyTextDelta(typedNilCtx, "/w.txt", zeroMD5)
	if err != nil {
		t.Fatalf("ApplyTextDelta(all-zero MD5 wildcard) = %v", err)
	}
	const updated = "updated via wildcard base\n"
	if err = wh.Window(&delta.Window{
		TargetLength: len(updated),
		Ops:          []delta.Op{{Kind: delta.OpNew, Length: len(updated)}},
		NewData:      []byte(updated),
	}); err != nil {
		t.Fatal(err)
	}
	if err = wh.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Commit(typedNilCtx, nil, false); err != nil {
		t.Fatal(err)
	}
}
