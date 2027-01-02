package fsfs

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func seedAdminTestRepo(ctx context.Context, t *testing.T, dir string, formatNum int) *FS {
	t.Helper()
	opts := CreateOptions{Format: formatNum}
	if formatNum >= 3 {
		opts.ShardSize = 4
	}
	fsys, err := Create(ctx, dir, opts)
	if err != nil {
		t.Fatalf("Create(format %d): %v", formatNum, err)
	}
	for i := range 3 {
		base, yErr := fsys.YoungestRevision(ctx)
		if yErr != nil {
			_ = fsys.Close()
			t.Fatalf("YoungestRevision: %v", yErr)
		}
		tx, bErr := fsys.BeginTxn(ctx, base)
		if bErr != nil {
			_ = fsys.Close()
			t.Fatalf("BeginTxn: %v", bErr)
		}
		root, rErr := tx.Root(ctx)
		if rErr != nil {
			_ = tx.Abort(ctx)
			_ = fsys.Close()
			t.Fatalf("Root: %v", rErr)
		}
		if i == 0 {
			if mErr := root.MakeDir(ctx, "/src"); mErr != nil {
				_ = tx.Abort(ctx)
				_ = fsys.Close()
				t.Fatalf("MakeDir: %v", mErr)
			}
		}
		p := fmt.Sprintf("/src/file-%d.txt", i)
		if mErr := root.MakeFile(ctx, p); mErr != nil {
			_ = tx.Abort(ctx)
			_ = fsys.Close()
			t.Fatalf("MakeFile: %v", mErr)
		}
		body := fmt.Sprintf("content-%d-%s\n", i, strings.Repeat("z", 80))
		if aErr := root.ApplyText(ctx, p, strings.NewReader(body)); aErr != nil {
			_ = tx.Abort(ctx)
			_ = fsys.Close()
			t.Fatalf("ApplyText: %v", aErr)
		}
		rev, cErr := tx.Commit(ctx, nil, false)
		if cErr != nil {
			_ = fsys.Close()
			t.Fatalf("Commit: %v", cErr)
		}
		if pErr := fsys.ChangeRevisionProp(ctx, rev, "svn:log", []byte(fmt.Sprintf("commit %d", rev)), nil, true); pErr != nil {
			_ = fsys.Close()
			t.Fatalf("ChangeRevisionProp: %v", pErr)
		}
	}
	return fsys
}

func TestPhysicalVerifyAndVerifyWithOptionsDeepCorruptionChecks(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Physical formats (2 and 6) pass Verify & VerifyWithOptions, and fail
	// closed when a physical revision trailer or representation body is corrupted.
	for _, fmtNum := range []int{2, 6} {
		repoDir := filepath.Join(t.TempDir(), fmt.Sprintf("phys-%d", fmtNum))
		fsys := seedAdminTestRepo(ctx, t, repoDir, fmtNum)
		if err := fsys.VerifyWithOptions(ctx, 0, 3, fs.VerifyOptions{}); err != nil {
			_ = fsys.Close()
			t.Fatalf("VerifyWithOptions(format %d valid) = %v, want nil", fmtNum, err)
		}

		// Corrupt representation payload inside r2 while keeping trailer intact:
		// MetadataOnly succeeds on physical format, while full VerifyWithOptions
		// catches the MD5/stream corruption.
		r2Path := fsys.unpackedRevisionPath(2)
		_ = os.Chmod(r2Path, 0o600)
		raw, rErr := os.ReadFile(r2Path) //nolint:gosec // test fixture
		if rErr != nil {
			_ = fsys.Close()
			t.Fatalf("ReadFile(r2): %v", rErr)
		}
		idx := bytes.Index(raw, []byte("zzzzzzzz"))
		if idx < 0 {
			idx = 8
		}
		corruptedBody := slices.Clone(raw)
		corruptedBody[idx] ^= 0xff
		if wErr := os.WriteFile(r2Path, corruptedBody, 0o600); wErr != nil { //nolint:gosec // test fixture
			_ = fsys.Close()
			t.Fatalf("WriteFile(corrupted r2): %v", wErr)
		}
		if mErr := fsys.VerifyWithOptions(ctx, 0, 3, fs.VerifyOptions{MetadataOnly: true}); mErr != nil {
			_ = fsys.Close()
			t.Fatalf("VerifyWithOptions(MetadataOnly, format %d) = %v, want nil", fmtNum, mErr)
		}
		if dErr := fsys.VerifyWithOptions(ctx, 0, 3, fs.VerifyOptions{SkipRepCache: true}); !errors.Is(dErr, svn.ErrChecksumMismatch) && !errors.Is(dErr, svn.ErrFSCorrupt) {
			_ = fsys.Close()
			t.Fatalf("VerifyWithOptions(corrupt body, format %d) = %v, want ErrChecksumMismatch/ErrFSCorrupt", fmtNum, dErr)
		}

		// Corrupt physical trailer itself -> Verify catches ErrFSCorrupt directly.
		if wErr := os.WriteFile(r2Path, []byte("not-a-valid-trailer"), 0o600); wErr != nil {
			_ = fsys.Close()
			t.Fatalf("WriteFile(bad trailer): %v", wErr)
		}
		if vErr := fsys.Verify(ctx, 2, 2); !errors.Is(vErr, svn.ErrFSCorrupt) {
			_ = fsys.Close()
			t.Fatalf("Verify(corrupt physical trailer, format %d) = %v, want ErrFSCorrupt", fmtNum, vErr)
		}
		_ = fsys.Close()
	}

	// 2. Logical format 8 VerifyWithOptions Notify, corrupt revprops, and
	// corrupt rep-cache.db detection (vs SkipRepCache).
	repo8Dir := filepath.Join(t.TempDir(), "deep-fmt8")
	fs8 := seedAdminTestRepo(ctx, t, repo8Dir, 8)
	t.Cleanup(func() { testutil.Close(t, fs8) })

	var nilCtx context.Context
	if err := fs8.VerifyWithOptions(nilCtx, 0, 1, fs.VerifyOptions{
		MetadataOnly: true,
		Notify:       func(_ svn.Revnum) error { return nil },
	}); err != nil {
		t.Fatalf("VerifyWithOptions(nilCtx, MetadataOnly+Notify): %v", err)
	}

	var notified []svn.Revnum
	if err := fs8.VerifyWithOptions(ctx, 0, 3, fs.VerifyOptions{
		Notify: func(rev svn.Revnum) error {
			notified = append(notified, rev)
			return nil
		},
	}); err != nil {
		t.Fatalf("VerifyWithOptions(format 8 valid): %v", err)
	}
	if !slices.Equal(notified, []svn.Revnum{0, 1, 2, 3}) {
		t.Fatalf("notified revisions = %v, want [0 1 2 3]", notified)
	}

	stopErr := errors.New("stop-verify")
	if err := fs8.VerifyWithOptions(ctx, 0, 3, fs.VerifyOptions{
		Notify: func(_ svn.Revnum) error { return stopErr },
	}); !errors.Is(err, stopErr) {
		t.Fatalf("VerifyWithOptions(notify abort) = %v, want stopErr", err)
	}

	verifyTamperedRepCacheDetection(ctx, t, fs8, repo8Dir)
}

func verifyTamperedRepCacheDetection(ctx context.Context, t *testing.T, fs8 *FS, repo8Dir string) {
	t.Helper()
	if _, drvErr := resolveRepCacheDriver(""); drvErr != nil {
		return
	}
	_ = fs8.Close()
	db, oErr := sql.Open("sqlite", filepath.Join(repo8Dir, "db", "rep-cache.db"))
	if oErr != nil {
		t.Fatalf("sql.Open(rep-cache.db): %v", oErr)
	}
	if _, eErr := db.ExecContext(ctx, `UPDATE rep_cache SET expanded_size = expanded_size + 5 WHERE revision = 1`); eErr != nil {
		_ = db.Close()
		t.Fatalf("UPDATE rep_cache: %v", eErr)
	}
	_ = db.Close()

	reopened, rErr := Open(ctx, repo8Dir)
	if rErr != nil {
		t.Fatalf("Open(reopened): %v", rErr)
	}
	defer testutil.Close(t, reopened)
	if err := reopened.VerifyWithOptions(ctx, 0, 3, fs.VerifyOptions{}); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("VerifyWithOptions(tampered rep-cache) = %v, want ErrFSCorrupt", err)
	}
	if err := reopened.VerifyWithOptions(ctx, 0, 3, fs.VerifyOptions{SkipRepCache: true}); err != nil {
		t.Fatalf("VerifyWithOptions(SkipRepCache=true) = %v, want nil", err)
	}
}

func TestListAndPurgeTransactionsConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	var nilFS *FS
	if _, err := nilFS.ListTransactions(ctx); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nil.ListTransactions = %v, want ErrIncorrectParams", err)
	}
	if err := nilFS.PurgeTransactions(ctx, []string{"0-0"}); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nil.PurgeTransactions = %v, want ErrIncorrectParams", err)
	}

	for _, fmtNum := range []int{2, 8} {
		repoDir := filepath.Join(t.TempDir(), fmt.Sprintf("txns-%d", fmtNum))
		fsys := seedAdminTestRepo(ctx, t, repoDir, fmtNum)
		t.Cleanup(func() { testutil.Close(t, fsys) })

		tx1, err := fsys.BeginTxn(ctx, 3)
		if err != nil {
			t.Fatalf("BeginTxn(1): %v", err)
		}
		tx2, err := fsys.BeginTxn(ctx, 3)
		if err != nil {
			t.Fatalf("BeginTxn(2): %v", err)
		}
		listed, err := fsys.ListTransactions(ctx)
		if err != nil {
			t.Fatalf("ListTransactions(format %d): %v", fmtNum, err)
		}
		want := []string{tx1.Name(), tx2.Name()}
		slices.Sort(want)
		if !slices.Equal(listed, want) {
			t.Fatalf("ListTransactions(format %d) = %v, want %v", fmtNum, listed, want)
		}

		if err = fsys.PurgeTransactions(ctx, listed); err != nil {
			t.Fatalf("PurgeTransactions(format %d): %v", fmtNum, err)
		}
		after, err := fsys.ListTransactions(ctx)
		if err != nil || len(after) != 0 {
			t.Fatalf("ListTransactions after PurgeTransactions = (%v, %v), want empty", after, err)
		}
	}

	// Symlinked .txn directory inside db/transactions must fail closed with ErrFSCorrupt.
	symRepo := filepath.Join(t.TempDir(), "sym-txn-repo")
	symFS := seedAdminTestRepo(ctx, t, symRepo, 8)
	t.Cleanup(func() { testutil.Close(t, symFS) })
	outsideDir := filepath.Join(t.TempDir(), "outside-txn")
	if err := os.MkdirAll(outsideDir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(symRepo, "db", "transactions", "0-9.txn")); err != nil {
		t.Fatalf("Symlink(0-9.txn): %v", err)
	}
	if _, err := symFS.ListTransactions(ctx); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("ListTransactions(symlinked .txn) = %v, want ErrFSCorrupt", err)
	}

	// Incomplete/crashed transaction directory (missing node.0.0/props/next-ids)
	// is still listed by ListTransactions and cleanly removed by PurgeTransactions.
	crashedTxnDir := filepath.Join(symRepo, "db", "transactions", "3-z.txn")
	_ = os.Remove(filepath.Join(symRepo, "db", "transactions", "0-9.txn"))
	if err := os.MkdirAll(crashedTxnDir, 0o700); err != nil {
		t.Fatalf("MkdirAll(crashedTxnDir): %v", err)
	}
	if err := os.WriteFile(filepath.Join(symRepo, "db", "txn-protorevs", "3-z.rev"), []byte("partial"), 0o600); err != nil {
		t.Fatalf("WriteFile(3-z.rev): %v", err)
	}
	crashedList, err := symFS.ListTransactions(ctx)
	if err != nil || !slices.Equal(crashedList, []string{"3-z"}) {
		t.Fatalf("ListTransactions(crashed) = (%v, %v), want [3-z]", crashedList, err)
	}
	if err = symFS.PurgeTransactions(ctx, crashedList); err != nil {
		t.Fatalf("PurgeTransactions(crashed): %v", err)
	}
	if afterCrashed, lErr := symFS.ListTransactions(ctx); lErr != nil || len(afterCrashed) != 0 {
		t.Fatalf("ListTransactions after crashed purge = (%v, %v), want empty", afterCrashed, lErr)
	}
}

func TestHotcopyFreshIncrementalLocksAndSVNAdminInterop(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	tmpDir := t.TempDir()
	srcDir := filepath.Join(tmpDir, "src-repo")
	srcFS := seedAdminTestRepo(ctx, t, srcDir, 8)
	t.Cleanup(func() { testutil.Close(t, srcFS) })

	if _, err := srcFS.Lock(ctx, "/src/file-0.txt", "", "alice", "keep-locked", time.Time{}, false); err != nil {
		t.Fatalf("Lock: %v", err)
	}
	// Populate db/node-origins cache before hotcopy.
	rRoot, err := srcFS.RevisionRoot(ctx, 3)
	if err != nil {
		t.Fatalf("RevisionRoot(3): %v", err)
	}
	if origRev, oErr := rRoot.NodeOrigin(ctx, "/src/file-0.txt"); oErr != nil || origRev != 1 {
		t.Fatalf("NodeOrigin = (%d, %v), want (1, nil)", origRev, oErr)
	}

	// Self-hotcopy rejected.
	if err = srcFS.Hotcopy(ctx, srcDir, fs.HotcopyOptions{}); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("Hotcopy(self) = %v, want ErrIncorrectParams", err)
	}

	// Fresh hotcopy.
	dstDir := filepath.Join(tmpDir, "dst-repo")
	if err = srcFS.Hotcopy(ctx, dstDir, fs.HotcopyOptions{}); err != nil {
		t.Fatalf("Hotcopy(fresh): %v", err)
	}
	// Non-incremental onto existing target fails with os.ErrExist.
	if err = srcFS.Hotcopy(ctx, dstDir, fs.HotcopyOptions{Incremental: false}); !errors.Is(err, os.ErrExist) {
		t.Fatalf("Hotcopy(existing non-incremental) = %v, want ErrExist", err)
	}

	// Edit revprop on an already-hotcopied revision (r1) AND commit 2 new
	// revisions in srcFS; incremental Hotcopy must refresh r1's revprop and
	// advance dstDir to r5.
	if err = srcFS.ChangeRevisionProp(ctx, 1, "svn:log", []byte("updated-r1-log"), nil, true); err != nil {
		t.Fatalf("ChangeRevisionProp(r1): %v", err)
	}
	for i := range 2 {
		base, _ := srcFS.YoungestRevision(ctx)
		tx, bErr := srcFS.BeginTxn(ctx, base)
		if bErr != nil {
			t.Fatalf("BeginTxn(inc): %v", bErr)
		}
		txRoot, _ := tx.Root(ctx)
		name := fmt.Sprintf("/src/inc-%d.txt", i)
		if err = txRoot.MakeFile(ctx, name); err != nil {
			t.Fatal(err)
		}
		if err = txRoot.ApplyText(ctx, name, strings.NewReader("incremental payload\n")); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Commit(ctx, nil, false); err != nil {
			t.Fatalf("Commit(inc): %v", err)
		}
	}
	if err = srcFS.Hotcopy(ctx, dstDir, fs.HotcopyOptions{Incremental: true}); err != nil {
		t.Fatalf("Hotcopy(incremental): %v", err)
	}

	dstFS, err := Open(ctx, dstDir)
	if err != nil {
		t.Fatalf("Open(dstDir): %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, dstFS) })

	dstYoungest, err := dstFS.YoungestRevision(ctx)
	if err != nil || dstYoungest != 5 {
		t.Fatalf("dstFS.YoungestRevision = (%d, %v), want (5, nil)", dstYoungest, err)
	}
	if err = dstFS.VerifyWithOptions(ctx, 0, 5, fs.VerifyOptions{}); err != nil {
		t.Fatalf("dstFS.VerifyWithOptions(0..5): %v", err)
	}
	locks, err := dstFS.GetLocks(ctx, "/src", svn.DepthInfinity)
	if err != nil || locks["/src/file-0.txt"] == nil || locks["/src/file-0.txt"].Owner != "alice" {
		t.Fatalf("dstFS.GetLocks = (%v, %v), want alice lock on /src/file-0.txt", locks, err)
	}
	r1Props, err := dstFS.RevisionProps(ctx, 1)
	if err != nil || string(r1Props["svn:log"]) != "updated-r1-log" {
		t.Fatalf("dstFS.RevisionProps(1) = (%q, %v), want updated-r1-log", r1Props["svn:log"], err)
	}

	if _, lookErr := exec.LookPath("svnadmin"); lookErr == nil {
		cmd, cErr := testutil.SVNCommand(ctx, "svnadmin", "verify", dstDir)
		if cErr != nil {
			t.Fatalf("SVNCommand: %v", cErr)
		}
		if out, vErr := cmd.CombinedOutput(); vErr != nil {
			t.Fatalf("svnadmin verify(hotcopy dst) failed (%v):\n%s", vErr, out)
		}
	}
}
