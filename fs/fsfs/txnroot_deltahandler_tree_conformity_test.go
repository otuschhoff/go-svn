package fsfs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/delta"
	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/mergeinfo"
	"github.com/otuschhoff/go-svn/svn"
)

type externalDeltaTestRoot struct {
	kind       svn.NodeKind
	checkErr   error
	payload    []byte
	blockUntil <-chan struct{}
	writeDone  chan error
	writeStart chan struct{}
}

func (r *externalDeltaTestRoot) Revision() svn.Revnum { return 1 }

func (r *externalDeltaTestRoot) CheckPath(context.Context, string) (svn.NodeKind, error) {
	return r.kind, r.checkErr
}

func (r *externalDeltaTestRoot) FileContents(_ context.Context, _ string, dst io.Writer) error {
	if r.writeStart != nil {
		close(r.writeStart)
	}
	if r.blockUntil != nil {
		<-r.blockUntil
	}
	// Intentionally ignore ctx here to prove pipeFileContents's AfterFunc
	// closes pr/pw and unblocks both dst.Write and NextWindow even for
	// context-oblivious external sources.
	_, err := dst.Write(r.payload)
	if r.writeDone != nil {
		r.writeDone <- err
	}
	return err
}

func (*externalDeltaTestRoot) NodeProps(context.Context, string) (svn.Props, error) { return nil, nil }

func (*externalDeltaTestRoot) DirEntries(context.Context, string) ([]fsapi.DirEntry, error) {
	return nil, nil
}
func (*externalDeltaTestRoot) FileLength(context.Context, string) (int64, error) { return 0, nil }
func (*externalDeltaTestRoot) FileChecksum(context.Context, string, svn.ChecksumKind) (*svn.Checksum, error) {
	return nil, nil //nolint:nilnil // minimal test stub
}

func (*externalDeltaTestRoot) GetFileDelta(context.Context, fsapi.Root, string, string) (delta.WindowReader, error) {
	return nil, nil //nolint:nilnil // minimal test stub
}

func (*externalDeltaTestRoot) PathsChanged(context.Context) (map[string]fsapi.PathChange, error) {
	return nil, nil //nolint:nilnil // minimal test stub
}
func (*externalDeltaTestRoot) NodeID(context.Context, string) (string, error) { return "", nil }
func (*externalDeltaTestRoot) NodeCreatedRevision(context.Context, string) (svn.Revnum, error) {
	return 1, nil
}

func (*externalDeltaTestRoot) NodeCreatedPath(context.Context, string) (string, error) {
	return "/", nil
}

func (*externalDeltaTestRoot) NodeOrigin(context.Context, string) (svn.Revnum, error) { return 1, nil }

func (*externalDeltaTestRoot) ClosestCopy(context.Context, string) (string, svn.Revnum, error) {
	return "", svn.InvalidRevnum, nil
}

func (*externalDeltaTestRoot) NodeHistory(context.Context, string, bool) ([]fsapi.HistoryEntry, error) {
	return nil, nil
}

func (*externalDeltaTestRoot) Mergeinfo(context.Context, string, bool) (map[string]mergeinfo.Mergeinfo, error) {
	return nil, nil //nolint:nilnil // minimal test stub
}

func TestChangeNodePropBoundsAndLargeOpenTxnParity(t *testing.T) {
	// Not parallel: exercises testing.AllocsPerRun to prove oversized values are rejected before cloning.
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "nodeprop-bounds")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn: %v", err)
	}
	txImpl := tx.(*Transaction)
	txImpl.maxNodeProps = 128

	tr, err := tx.Root(ctx)
	if err != nil {
		t.Fatalf("Root: %v", err)
	}
	if err = tr.MakeFile(ctx, "/f.txt"); err != nil {
		t.Fatalf("MakeFile: %v", err)
	}
	if err = tr.ChangeNodeProp(ctx, "/f.txt", "k1", []byte("small-ok")); err != nil {
		t.Fatalf("ChangeNodeProp(within limit): %v", err)
	}
	// Oversized update fails with ErrIncorrectParams BEFORE cloning value and
	// preserves previous value k1="small-ok".
	oversizedSlice := bytes.Repeat([]byte("x"), 1<<20)
	if err = tr.ChangeNodeProp(ctx, "/f.txt", "k1", oversizedSlice); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("ChangeNodeProp(exceeding limit on existing key) = %v, want ErrIncorrectParams", err)
	}
	if err = tr.ChangeNodeProp(ctx, "/f.txt", "k2", oversizedSlice); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("ChangeNodeProp(exceeding limit on new key) = %v, want ErrIncorrectParams", err)
	}
	var beforeMem, afterMem runtime.MemStats
	runtime.ReadMemStats(&beforeMem)
	allocs := testing.AllocsPerRun(10, func() {
		_ = tr.ChangeNodeProp(ctx, "/f.txt", "k1", oversizedSlice)
	})
	runtime.ReadMemStats(&afterMem)
	// 11 runs (1 warmup + 10 measured) with a 1 MiB slice would allocate >11 MiB if cloned.
	if deltaBytes := afterMem.TotalAlloc - beforeMem.TotalAlloc; deltaBytes >= 256<<10 {
		t.Fatalf("rejected ChangeNodeProp allocated %d bytes across 11 calls, want < 256 KiB (no value clone); allocs=%.1f", deltaBytes, allocs)
	}
	gotProps, err := tr.NodeProps(ctx, "/f.txt")
	if err != nil || len(gotProps) != 1 || string(gotProps["k1"]) != "small-ok" {
		t.Fatalf("NodeProps(after rejected oversized edits) = (%v, %v), want k1=small-ok only", gotProps, err)
	}
	_ = tx.Abort(ctx)

	// Node properties larger than maxTxnNodeFileBytes (16 MiB) but within
	// maxNodePropsBytes (64 MiB) must resume cleanly via OpenTxn and Commit.
	txLarge, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn(large): %v", err)
	}
	trLarge, err := txLarge.Root(ctx)
	if err != nil {
		t.Fatalf("Root(large): %v", err)
	}
	if err = trLarge.MakeFile(ctx, "/large-prop.txt"); err != nil {
		t.Fatalf("MakeFile(large): %v", err)
	}
	largeVal := bytes.Repeat([]byte("P"), int(maxTxnNodeFileBytes)+512*1024)
	if err = trLarge.ChangeNodeProp(ctx, "/large-prop.txt", "custom:blob", largeVal); err != nil {
		t.Fatalf("ChangeNodeProp(16.5 MiB): %v", err)
	}
	resumed, err := fsys.OpenTxn(ctx, txLarge.Name())
	if err != nil {
		t.Fatalf("OpenTxn(16.5 MiB node props) = %v, want nil", err)
	}
	if _, err = resumed.Commit(ctx, nil, false); err != nil {
		t.Fatalf("Commit(resumed 16.5 MiB node props): %v", err)
	}
	r1, err := fsys.RevisionRoot(ctx, 1)
	if err != nil {
		t.Fatalf("RevisionRoot(1): %v", err)
	}
	committedProps, err := r1.NodeProps(ctx, "/large-prop.txt")
	if err != nil || len(committedProps["custom:blob"]) != len(largeVal) {
		t.Fatalf("committed NodeProps len = %d (err=%v), want %d", len(committedProps["custom:blob"]), err, len(largeVal))
	}
}

func TestApplyTextDeltaConcurrentAbortRaceAndOverflowSafety(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "delta-race")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// Seed r1 with base text so ApplyTextDelta materializes both source-* and delta-* files.
	txSeed, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn(seed): %v", err)
	}
	rSeed, err := txSeed.Root(ctx)
	if err != nil {
		t.Fatalf("Root(seed): %v", err)
	}
	if err = rSeed.MakeFile(ctx, "/race.txt"); err != nil {
		t.Fatalf("MakeFile(seed): %v", err)
	}
	if err = rSeed.ApplyText(ctx, "/race.txt", strings.NewReader("seed-base-payload\n")); err != nil {
		t.Fatalf("ApplyText(seed): %v", err)
	}
	if _, err = txSeed.Commit(ctx, nil, false); err != nil {
		t.Fatalf("Commit(seed): %v", err)
	}

	win := &delta.Window{
		TargetLength: 6,
		Ops:          []delta.Op{{Kind: delta.OpNew, Offset: 0, Length: 6}},
		NewData:      []byte("hello\n"),
	}

	// Race Window + Close against concurrent tx.Abort across 24 transactions.
	for range 24 {
		tx, bErr := fsys.BeginTxn(ctx, 1)
		if bErr != nil {
			t.Fatalf("BeginTxn: %v", bErr)
		}
		tr, rErr := tx.Root(ctx)
		if rErr != nil {
			t.Fatalf("Root: %v", rErr)
		}
		wh, dErr := tr.ApplyTextDelta(ctx, "/race.txt", nil)
		if dErr != nil {
			t.Fatalf("ApplyTextDelta: %v", dErr)
		}
		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			_ = wh.Window(win)
		}()
		go func() {
			defer wg.Done()
			_ = tx.Abort(ctx)
		}()
		go func() {
			defer wg.Done()
			_ = wh.Close()
		}()
		wg.Wait()

		// Subsequent Window / Close calls on an aborted/closed handler return deterministic sentinels.
		if wErr := wh.Window(win); !errors.Is(wErr, errDeltaClosed) {
			t.Fatalf("Window(after Abort/Close) = %v, want errDeltaClosed", wErr)
		}
		if cErr := wh.Close(); !errors.Is(cErr, errDeltaAlreadyClosed) {
			t.Fatalf("Close(after Abort/Close) = %v, want errDeltaAlreadyClosed", cErr)
		}
	}

	// Verify writtenBytes MaxInt64 overflow guard in txnWindowHandler.Window.
	txOv, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatalf("BeginTxn(ov): %v", err)
	}
	defer func() { _ = txOv.Abort(ctx) }()
	trOv, err := txOv.Root(ctx)
	if err != nil {
		t.Fatalf("Root(ov): %v", err)
	}
	whOv, err := trOv.ApplyTextDelta(ctx, "/race.txt", nil)
	if err != nil {
		t.Fatalf("ApplyTextDelta(ov): %v", err)
	}
	whOv.(*txnWindowHandler).writtenBytes = math.MaxInt64 - 2
	if ovErr := whOv.Window(win); !errors.Is(ovErr, svn.ErrFSCorrupt) {
		t.Fatalf("Window(writtenBytes overflow) = %v, want ErrFSCorrupt", ovErr)
	}
}

func TestSetUUIDReadOnlySymlinkDBMetaCacheAndGetFileDeltaPipeCancel(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. SetUUID replaces a read-only (0444) db/uuid cleanly on both Windows and POSIX.
	repoDir := filepath.Join(t.TempDir(), "ro-uuid")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })
	uuidPath := filepath.Join(repoDir, "db", "uuid")
	if err = os.Chmod(uuidPath, 0o444); err != nil {
		t.Fatalf("Chmod(uuid 0444): %v", err)
	}
	const updatedUUID = "11111111-2222-4333-8444-555555555555"
	if err = fsys.SetUUID(ctx, updatedUUID); err != nil {
		t.Fatalf("SetUUID(0444 uuid): %v", err)
	}
	gotUUID, err := fsys.UUID(ctx)
	if err != nil || gotUUID != updatedUUID {
		t.Fatalf("UUID() = (%q, %v), want %q", gotUUID, err, updatedUUID)
	}

	// 2. GetFileDelta validates external fs.Root CheckPath upfront and unblocks
	// pipeFileContents promptly on ctx cancellation without leaking goroutines.
	verifyExternalGetFileDeltaCheckAndCancel(t, fsys)

	// 3. POSIX symlinked <repo>/db caches in Cache.repos, and in-root symlinks at
	// db/uuid and db/node-origins/0 are rejected without altering db/current.
	if runtime.GOOS != "windows" {
		verifySymlinkDBCacheAndUUIDOriginConfinement(t)
	}
}

func verifyExternalGetFileDeltaCheckAndCancel(t *testing.T, fsys *FS) {
	t.Helper()
	ctx := t.Context()

	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn: %v", err)
	}
	tr, err := tx.Root(ctx)
	if err != nil {
		t.Fatalf("Root: %v", err)
	}
	if err = tr.MakeFile(ctx, "/target.txt"); err != nil {
		t.Fatalf("MakeFile: %v", err)
	}
	if err = tr.ApplyText(ctx, "/target.txt", strings.NewReader("target-body\n")); err != nil {
		t.Fatalf("ApplyText: %v", err)
	}
	if _, err = tx.Commit(ctx, nil, false); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	r1, err := fsys.RevisionRoot(ctx, 1)
	if err != nil {
		t.Fatalf("RevisionRoot(1): %v", err)
	}

	if _, err = r1.GetFileDelta(ctx, &externalDeltaTestRoot{kind: svn.NodeNone}, "/missing", "/target.txt"); !errors.Is(err, svn.ErrFSNotFound) {
		t.Fatalf("GetFileDelta(external NodeNone) = %v, want ErrFSNotFound", err)
	}
	if _, err = r1.GetFileDelta(ctx, &externalDeltaTestRoot{kind: svn.NodeDir}, "/dir", "/target.txt"); !errors.Is(err, svn.ErrFSNotFile) {
		t.Fatalf("GetFileDelta(external NodeDir) = %v, want ErrFSNotFile", err)
	}

	cCtx, cancel := context.WithCancel(ctx)
	started := make(chan struct{})
	done := make(chan error, 1)
	blockingSrc := &externalDeltaTestRoot{
		kind:       svn.NodeFile,
		payload:    bytes.Repeat([]byte("Z"), 512*1024),
		writeStart: started,
		writeDone:  done,
	}
	wr, err := r1.GetFileDelta(cCtx, blockingSrc, "/big.txt", "/target.txt")
	if err != nil {
		t.Fatalf("GetFileDelta(blockingSrc): %v", err)
	}
	<-started
	cancel()
	select {
	case writeErr := <-done:
		if !errors.Is(writeErr, context.Canceled) {
			t.Fatalf("pipeFileContents writeErr = %v, want context.Canceled", writeErr)
		}
	case <-time.After(3 * time.Second):
		_ = wr.(io.Closer).Close()
		t.Fatal("pipeFileContents goroutine remained blocked after ctx cancel")
	}
	if _, nwErr := wr.NextWindow(); !errors.Is(nwErr, context.Canceled) {
		t.Fatalf("NextWindow() after writer-blocked cancel = %v, want context.Canceled", nwErr)
	}
	_ = wr.(io.Closer).Close()

	// Also verify when NextWindow() is actively blocked waiting for a stalled
	// external source and the context deadline expires AFTER GetFileDelta setup
	// and producer startup: NextWindow() wakes via AfterFunc and returns
	// context.DeadlineExceeded (not io.ErrClosedPipe), and a subsequent producer
	// Write fails with context.DeadlineExceeded.
	dCtx := newManualDeadlineContext(ctx)
	stalledStart := make(chan struct{})
	stalledRelease := make(chan struct{})
	stalledDone := make(chan error, 1)
	stalledSrc := &externalDeltaTestRoot{
		kind:       svn.NodeFile,
		payload:    []byte("late"),
		blockUntil: stalledRelease,
		writeStart: stalledStart,
		writeDone:  stalledDone,
	}
	wrStalled, err := r1.GetFileDelta(dCtx, stalledSrc, "/stalled.txt", "/target.txt")
	if err != nil {
		close(stalledRelease)
		t.Fatalf("GetFileDelta(stalledSrc): %v", err)
	}
	<-stalledStart
	nwCalled := make(chan struct{})
	nwErrCh := make(chan error, 1)
	go func() {
		close(nwCalled)
		_, e := wrStalled.NextWindow()
		nwErrCh <- e
	}()
	<-nwCalled
	time.Sleep(10 * time.Millisecond)
	dCtx.expire()
	nwErr := <-nwErrCh
	close(stalledRelease)
	if !errors.Is(nwErr, context.DeadlineExceeded) {
		t.Fatalf("NextWindow() on deadline-canceled external source = %v, want context.DeadlineExceeded", nwErr)
	}
	select {
	case prodErr := <-stalledDone:
		if !errors.Is(prodErr, context.DeadlineExceeded) && !errors.Is(prodErr, io.ErrClosedPipe) {
			t.Fatalf("stalled producer Write err = %v, want DeadlineExceeded or ErrClosedPipe", prodErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stalled producer goroutine did not exit after deadline cancellation")
	}
	_ = wrStalled.(io.Closer).Close()
}

type manualDeadlineContext struct {
	context.Context
	mu      sync.Mutex
	expired bool
	done    chan struct{}
}

func newManualDeadlineContext(parent context.Context) *manualDeadlineContext {
	return &manualDeadlineContext{
		Context: parent,
		done:    make(chan struct{}),
	}
}

func (c *manualDeadlineContext) Done() <-chan struct{} { return c.done }

func (c *manualDeadlineContext) Err() error {
	c.mu.Lock()
	expired := c.expired
	c.mu.Unlock()
	if expired {
		return context.DeadlineExceeded
	}
	return c.Context.Err()
}

func (c *manualDeadlineContext) expire() {
	c.mu.Lock()
	if !c.expired {
		c.expired = true
		close(c.done)
	}
	c.mu.Unlock()
}

func verifySymlinkDBCacheAndUUIDOriginConfinement(t *testing.T) {
	t.Helper()
	ctx := t.Context()

	// 1. Repository with administrator-provisioned <repo>/db symlink populates Cache.repos.
	baseDir := t.TempDir()
	repoDir := filepath.Join(baseDir, "repo")
	extDBDir := filepath.Join(baseDir, "external-db")
	origFS, err := Create(ctx, repoDir, CreateOptions{Format: 2})
	if err != nil {
		t.Fatalf("Create(format 2): %v", err)
	}
	tx, err := origFS.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn(f2): %v", err)
	}
	tr, err := tx.Root(ctx)
	if err != nil {
		t.Fatalf("Root(f2): %v", err)
	}
	if err = tr.MakeFile(ctx, "/legacy.txt"); err != nil {
		t.Fatalf("MakeFile(f2): %v", err)
	}
	if _, err = tx.Commit(ctx, nil, false); err != nil {
		t.Fatalf("Commit(f2): %v", err)
	}
	testutil.Close(t, origFS)

	if err = os.Rename(filepath.Join(repoDir, "db"), extDBDir); err != nil {
		t.Fatalf("Rename(db -> external-db): %v", err)
	}
	if err = os.Symlink(extDBDir, filepath.Join(repoDir, "db")); err != nil {
		t.Fatalf("Symlink(<repo>/db): %v", err)
	}

	sharedCache := NewCache(DefaultCacheConfig())
	symFS, err := OpenWithCache(ctx, repoDir, sharedCache)
	if err != nil {
		t.Fatalf("OpenWithCache(symlinked db): %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, symFS) })
	if sharedCache.repos.entryCount() != 1 {
		t.Fatalf("Cache.repos.entryCount() with symlinked <repo>/db = %d, want 1", sharedCache.repos.entryCount())
	}

	// 2. In-root symlinks at db/uuid -> current and db/node-origins/0 -> ../current
	// fail with ErrFSCorrupt without altering db/current mode or content.
	curPath := filepath.Join(extDBDir, "current")
	origCur := testutil.ReadFile(t, curPath)
	if err = os.Chmod(curPath, 0o640); err != nil {
		t.Fatalf("Chmod(current): %v", err)
	}

	uuidPath := filepath.Join(extDBDir, "uuid")
	origUUID := testutil.ReadFile(t, uuidPath)
	_ = os.Remove(uuidPath)
	if err = os.Symlink("current", uuidPath); err != nil {
		t.Fatalf("Symlink(uuid -> current): %v", err)
	}
	if err = symFS.SetUUID(ctx, "22222222-3333-4444-8555-666666666666"); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("SetUUID(in-root symlink) = %v, want ErrFSCorrupt", err)
	}
	_ = os.Remove(uuidPath)
	if err = os.WriteFile(uuidPath, origUUID, 0o600); err != nil {
		t.Fatalf("restore uuid: %v", err)
	}

	originShard := filepath.Join(extDBDir, "node-origins", "0")
	_ = os.Remove(originShard)
	if err = os.Symlink("../current", originShard); err != nil {
		t.Fatalf("Symlink(node-origins/0 -> ../current): %v", err)
	}
	r1, err := symFS.RevisionRoot(ctx, 1)
	if err != nil {
		t.Fatalf("RevisionRoot(1): %v", err)
	}
	if _, err = r1.NodeOrigin(ctx, "/legacy.txt"); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("NodeOrigin(in-root symlink) = %v, want ErrFSCorrupt", err)
	}
	_ = os.Remove(originShard)

	curInfo, err := os.Stat(curPath)
	if err != nil || curInfo.Mode().Perm() != 0o640 || !bytes.Equal(testutil.ReadFile(t, curPath), origCur) {
		t.Fatalf("db/current altered by in-root symlink test: info=%v err=%v", curInfo, err)
	}
}
