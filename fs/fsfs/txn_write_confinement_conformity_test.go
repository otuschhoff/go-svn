package fsfs

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestTxnWriteAndProtorevConfinementAndReadOnlyReplace(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Non-regular directory at db/txn-current fails BeginTxn with ErrFSCorrupt.
	dir := filepath.Join(t.TempDir(), "txn-current-dir")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })
	txnCurPath := filepath.Join(dir, "db", "txn-current")
	_ = os.Remove(txnCurPath)
	if err = os.MkdirAll(txnCurPath, 0o750); err != nil {
		t.Fatalf("MkdirAll(txn-current): %v", err)
	}
	if _, err = fsys.BeginTxn(ctx, 0); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("BeginTxn(directory at db/txn-current) = %v, want ErrFSCorrupt", err)
	}

	verifyStaleReadOnlyRevisionReplacedOnCommit(t)
	verifyFinalizePublishProtorevSwapGuard(t)
	verifyStagedMetadataAndTxnHashSwapGuard(t)
	if runtime.GOOS != "windows" {
		verifyTxnAndProtorevSymlinkConfinement(t)
		verifyFinalizeRollbackProtorevSwapGuard(t)
	}
}

func verifyStaleReadOnlyRevisionReplacedOnCommit(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "stale-ro-rev")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// Pre-plant a read-only (0444) unpublished revision file at db/revs/0/1 (simulating
	// an earlier commit that crashed after finalize before updating db/current): the
	// next Commit must replace it cleanly on both POSIX and Windows.
	dbRoot, err := os.OpenRoot(filepath.Join(repoDir, "db"))
	if err != nil {
		t.Fatalf("OpenRoot(db): %v", err)
	}
	if err = dbRoot.WriteFile("revs/0/1", []byte("stale-unpublished"), 0o444); err != nil {
		_ = dbRoot.Close()
		t.Fatalf("WriteFile(stale r1): %v", err)
	}
	_ = dbRoot.Close()

	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn: %v", err)
	}
	tr, err := tx.Root(ctx)
	if err != nil {
		t.Fatalf("Root: %v", err)
	}
	if err = tr.MakeFile(ctx, "/published.txt"); err != nil {
		t.Fatalf("MakeFile: %v", err)
	}
	if err = tr.ApplyText(ctx, "/published.txt", strings.NewReader("fresh\n")); err != nil {
		t.Fatalf("ApplyText: %v", err)
	}
	if rev, cErr := tx.Commit(ctx, nil, false); cErr != nil || rev != 1 {
		t.Fatalf("Commit over read-only stale r1 = (%d, %v), want (1, nil)", rev, cErr)
	}
}

func verifyTxnAndProtorevSymlinkConfinement(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "txn-symlink")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	outsideDir := t.TempDir()
	outsideRoot, err := os.OpenRoot(outsideDir)
	if err != nil {
		t.Fatalf("OpenRoot(outside): %v", err)
	}
	defer func() { _ = outsideRoot.Close() }()
	if err = outsideRoot.WriteFile("secret", []byte("do-not-touch\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(secret): %v", err)
	}
	secretPath := filepath.Join(outsideDir, "secret")

	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn: %v", err)
	}
	defer func() { _ = tx.Abort(ctx) }()
	tr, err := tx.Root(ctx)
	if err != nil {
		t.Fatalf("Root: %v", err)
	}
	if err = tr.MakeFile(ctx, "/f.txt"); err != nil {
		t.Fatalf("MakeFile: %v", err)
	}

	txImpl := tx.(*Transaction)

	dbRoot, err := os.OpenRoot(filepath.Join(repoDir, "db"))
	if err != nil {
		t.Fatalf("OpenRoot(db): %v", err)
	}
	defer func() { _ = dbRoot.Close() }()

	// 1. Symlinked .txn/props is rejected by Properties() and ChangeProperty() without touching external target.
	propsRel := txImpl.txnFileRelative("props")
	propsPath := txImpl.path("props")
	origProps, err := dbRoot.ReadFile(propsRel)
	if err != nil {
		t.Fatalf("ReadFile(props): %v", err)
	}
	_ = dbRoot.Remove(propsRel)
	if err = os.Symlink(secretPath, propsPath); err != nil {
		t.Fatalf("Symlink(props): %v", err)
	}
	if _, err = tx.Properties(ctx); err == nil {
		t.Fatal("Properties() succeeded across escaping .txn/props symlink")
	}
	if err = tx.ChangeProperty(ctx, "svn:log", []byte("blocked")); err == nil {
		t.Fatal("ChangeProperty() succeeded across escaping .txn/props symlink")
	}
	_ = os.Remove(propsPath)
	if err = dbRoot.WriteFile(propsRel, origProps, 0o600); err != nil {
		t.Fatalf("restore props: %v", err)
	}

	// 2. Symlinked protorev (both escaping AND in-root "../current") and in-root
	// symlinked .txn/next-ids -> "../../current" are rejected without truncating db/current.
	nextIDsRel := txImpl.txnFileRelative("next-ids")
	nextIDsPath := txImpl.path("next-ids")
	origNextIDs, err := dbRoot.ReadFile(nextIDsRel)
	if err != nil {
		t.Fatalf("ReadFile(next-ids): %v", err)
	}
	_ = dbRoot.Remove(nextIDsRel)
	if err = os.Symlink("../../current", nextIDsPath); err != nil {
		t.Fatalf("Symlink(in-root next-ids -> ../../current): %v", err)
	}
	if err = tr.MakeFile(ctx, "/inroot-nextids.txt"); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("MakeFile(in-root next-ids symlink) = %v, want ErrFSCorrupt", err)
	}
	_ = os.Remove(nextIDsPath)
	if err = dbRoot.WriteFile(nextIDsRel, origNextIDs, 0o600); err != nil {
		t.Fatalf("restore next-ids: %v", err)
	}

	protoPath := txImpl.protorevPath()
	_ = os.Remove(protoPath)
	if err = os.Symlink("../current", protoPath); err != nil {
		t.Fatalf("Symlink(in-root protorev -> ../current): %v", err)
	}
	if err = tr.ApplyText(ctx, "/f.txt", strings.NewReader("payload\n")); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("ApplyText(in-root protorev -> ../current) = %v, want ErrFSCorrupt", err)
	}
	curBytes, err := dbRoot.ReadFile("current")
	if err != nil || string(curBytes) != "0\n" {
		t.Fatalf("db/current after rejected in-root symlinks = %q (err=%v), want \"0\\n\"", curBytes, err)
	}

	_ = os.Remove(protoPath)
	if err = os.Symlink(secretPath, protoPath); err != nil {
		t.Fatalf("Symlink(protorev): %v", err)
	}
	if err = tr.ApplyText(ctx, "/f.txt", strings.NewReader("payload\n")); err == nil {
		t.Fatal("ApplyText() succeeded across escaping protorev symlink")
	}
	if _, err = tx.Commit(ctx, nil, false); err == nil {
		t.Fatal("Commit() succeeded across escaping protorev symlink")
	}

	gotSecret, err := outsideRoot.ReadFile("secret")
	if err != nil || string(gotSecret) != "do-not-touch\n" {
		t.Fatalf("outside secret = %q (err=%v), want do-not-touch", gotSecret, err)
	}
}

func verifyFinalizeRollbackProtorevSwapGuard(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	injected := errors.New("injected finalize fault after protorev swap")

	for _, phase := range []string{"sync", "rename"} {
		repoDir := filepath.Join(t.TempDir(), "rollback-"+phase)
		fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
		if err != nil {
			t.Fatalf("Create(%s): %v", phase, err)
		}
		t.Cleanup(func() { testutil.Close(t, fsys) })

		// Seed r1 so db/current is "1\n" (2 bytes > empty fresh protorev protoSize == 0).
		seedTx, err := fsys.BeginTxn(ctx, 0)
		if err != nil {
			t.Fatalf("BeginTxn(seed): %v", err)
		}
		seedRoot, err := seedTx.Root(ctx)
		if err != nil {
			t.Fatalf("Root(seed): %v", err)
		}
		if err = seedRoot.MakeDir(ctx, "/seed"); err != nil {
			t.Fatalf("MakeDir(seed): %v", err)
		}
		if _, err = seedTx.Commit(ctx, nil, false); err != nil {
			t.Fatalf("Commit(seed): %v", err)
		}

		dbRoot, err := os.OpenRoot(filepath.Join(repoDir, "db"))
		if err != nil {
			t.Fatalf("OpenRoot(db): %v", err)
		}
		if err = dbRoot.Chmod("current", 0o640); err != nil {
			_ = dbRoot.Close()
			t.Fatalf("Chmod(current): %v", err)
		}

		tx, err := fsys.BeginTxn(ctx, 1)
		if err != nil {
			_ = dbRoot.Close()
			t.Fatalf("BeginTxn(r2): %v", err)
		}
		tr, err := tx.Root(ctx)
		if err != nil {
			_ = dbRoot.Close()
			t.Fatalf("Root(r2): %v", err)
		}
		if err = tr.MakeDir(ctx, "/dir-only"); err != nil {
			_ = dbRoot.Close()
			t.Fatalf("MakeDir(r2): %v", err)
		}

		txImpl := tx.(*Transaction)
		protoPath := txImpl.protorevPath()
		swapToCurrent := func() {
			_ = os.Remove(protoPath)
			_ = os.Symlink("../current", protoPath)
		}
		hooks := &faultCommitIO{err: injected}
		if phase == "sync" {
			hooks.failSync = func(p string) bool {
				if strings.HasSuffix(p, ".rev") {
					swapToCurrent()
					return true
				}
				return false
			}
		} else {
			hooks.failRename = func(_, dst string) bool {
				if strings.Contains(filepath.ToSlash(dst), "/revs/") {
					swapToCurrent()
					return true
				}
				return false
			}
		}
		txImpl.io = hooks

		if _, cErr := tx.Commit(ctx, nil, false); !errors.Is(cErr, injected) {
			_ = dbRoot.Close()
			t.Fatalf("Commit(%s) = %v, want %v", phase, cErr, injected)
		}
		curBytes, rErr := dbRoot.ReadFile("current")
		curInfo, sErr := dbRoot.Stat("current")
		_ = dbRoot.Close()
		if rErr != nil || string(curBytes) != "1\n" {
			t.Fatalf("db/current after %s rollback = %q (err=%v), want \"1\\n\"", phase, curBytes, rErr)
		}
		if sErr != nil || curInfo.Mode().Perm() != 0o640 {
			t.Fatalf("db/current mode after %s rollback = %04o (err=%v), want 0640", phase, curInfo.Mode().Perm(), sErr)
		}
	}
}

func verifyFinalizePublishProtorevSwapGuard(t *testing.T) {
	t.Helper()
	ctx := t.Context()

	type swapCase struct {
		name     string
		posix    bool
		makeHook func(protoPath string) *faultCommitIO
	}
	cases := []swapCase{
		{
			name:  "sync-success-swaps-symlink",
			posix: true,
			makeHook: func(protoPath string) *faultCommitIO {
				return &faultCommitIO{
					failSync: func(p string) bool {
						if strings.HasSuffix(p, ".rev") {
							_ = os.Remove(protoPath)
							_ = os.Symlink("../current", protoPath)
						}
						return false
					},
				}
			},
		},
		{
			name:  "sync-success-swaps-regular-file",
			posix: true,
			makeHook: func(protoPath string) *faultCommitIO {
				return &faultCommitIO{
					failSync: func(p string) bool {
						if strings.HasSuffix(p, ".rev") {
							_ = os.Remove(protoPath)
							_ = os.WriteFile(protoPath, []byte("forged-revision\n"), 0o444)
						}
						return false
					},
				}
			},
		},
		{
			name:  "rename-prehook-swaps-regular-file",
			posix: false,
			makeHook: func(protoPath string) *faultCommitIO {
				return &faultCommitIO{
					failRename: func(_, dst string) bool {
						if strings.Contains(filepath.ToSlash(dst), "/revs/") {
							_ = os.Chmod(protoPath, 0o600)
							_ = os.Remove(protoPath)
							_ = os.WriteFile(protoPath, []byte("forged-revision\n"), 0o444)
						}
						return false
					},
				}
			},
		},
		{
			name:  "inode-reuse-spray-pinned-across-publication",
			posix: false,
			makeHook: func(protoPath string) *faultCommitIO {
				return &faultCommitIO{
					failRename: func(_, dst string) bool {
						if !strings.Contains(filepath.ToSlash(dst), "/revs/") {
							return false
						}
						origInfo, stErr := os.Lstat(protoPath)
						if stErr != nil {
							t.Errorf("Lstat(orig proto): %v", stErr)
							return false
						}
						_ = os.Chmod(protoPath, 0o600)
						_ = os.Remove(protoPath)
						parent := filepath.Dir(protoPath)
						for i := range 32 {
							probe := filepath.Join(parent, "reuse-probe-"+strconv.Itoa(i))
							if wErr := os.WriteFile(probe, []byte("forged\n"), 0o600); wErr == nil {
								if pInfo, pErr := os.Lstat(probe); pErr == nil && os.SameFile(origInfo, pInfo) {
									t.Errorf("probe %d reused pinned protorev inode while finalize was active", i)
								}
								_ = os.Remove(probe)
							}
						}
						_ = os.WriteFile(protoPath, []byte("forged-same-slot\n"), 0o444)
						if fInfo, fErr := os.Lstat(protoPath); fErr == nil && os.SameFile(origInfo, fInfo) {
							t.Error("replacement protorev reused pinned inode while finalize was active")
						}
						return false
					},
				}
			},
		},
	}

	for _, tc := range cases {
		if tc.posix && runtime.GOOS == "windows" {
			continue
		}
		repoDir := filepath.Join(t.TempDir(), tc.name)
		fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
		if err != nil {
			t.Fatalf("Create(%s): %v", tc.name, err)
		}
		t.Cleanup(func() { testutil.Close(t, fsys) })
		if fsys.config.VerifyBeforeCommit {
			t.Fatalf("VerifyBeforeCommit(%s) = true, want default false", tc.name)
		}

		seedTx, err := fsys.BeginTxn(ctx, 0)
		if err != nil {
			t.Fatalf("BeginTxn(seed %s): %v", tc.name, err)
		}
		seedRoot, err := seedTx.Root(ctx)
		if err != nil {
			t.Fatalf("Root(seed %s): %v", tc.name, err)
		}
		if err = seedRoot.MakeDir(ctx, "/seed"); err != nil {
			t.Fatalf("MakeDir(seed %s): %v", tc.name, err)
		}
		if _, err = seedTx.Commit(ctx, nil, false); err != nil {
			t.Fatalf("Commit(seed %s): %v", tc.name, err)
		}

		tx, err := fsys.BeginTxn(ctx, 1)
		if err != nil {
			t.Fatalf("BeginTxn(r2 %s): %v", tc.name, err)
		}
		tr, err := tx.Root(ctx)
		if err != nil {
			t.Fatalf("Root(r2 %s): %v", tc.name, err)
		}
		if err = tr.MakeDir(ctx, "/swapped"); err != nil {
			t.Fatalf("MakeDir(r2 %s): %v", tc.name, err)
		}

		txImpl := tx.(*Transaction)
		txImpl.io = tc.makeHook(txImpl.protorevPath())

		if _, cErr := tx.Commit(ctx, nil, false); !errors.Is(cErr, svn.ErrFSCorrupt) {
			t.Fatalf("Commit(%s) = %v, want ErrFSCorrupt", tc.name, cErr)
		}

		dbRoot, err := os.OpenRoot(filepath.Join(repoDir, "db"))
		if err != nil {
			t.Fatalf("OpenRoot(db %s): %v", tc.name, err)
		}
		curBytes, rErr := dbRoot.ReadFile("current")
		_, revStatErr := dbRoot.Lstat("revs/0/2")
		_ = dbRoot.Close()
		if rErr != nil || string(curBytes) != "1\n" {
			t.Fatalf("db/current(%s) = %q (err=%v), want \"1\\n\"", tc.name, curBytes, rErr)
		}
		if !errors.Is(revStatErr, os.ErrNotExist) {
			t.Fatalf("Lstat(revs/0/2 %s) err = %v, want ErrNotExist", tc.name, revStatErr)
		}
	}
}

func verifyStagedMetadataAndTxnHashSwapGuard(t *testing.T) {
	t.Helper()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "staged-swap")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// 1. SyncFile swapping .tmp-* before db/current publication rejects before Rename,
	// preserving the existing regular db/current ("0\n").
	syncSwapHook := &faultCommitIO{
		failSync: func(p string) bool {
			if strings.Contains(filepath.Base(p), ".tmp-") {
				_ = os.Remove(p)
				_ = os.WriteFile(p, []byte("999\n"), 0o600)
			}
			return false
		},
	}
	if runtime.GOOS != "windows" {
		err = fsys.replaceDBFileAtomicWith("current", []byte("1\n"), txnFileMode, syncSwapHook)
		if !errors.Is(err, svn.ErrFSCorrupt) {
			t.Fatalf("replaceDBFileAtomicWith(sync swap) = %v, want ErrFSCorrupt", err)
		}
		if got := string(testutil.ReadFile(t, filepath.Join(repoDir, "db", "current"))); got != "0\n" {
			t.Fatalf("db/current after sync swap = %q, want \"0\\n\"", got)
		}
	}

	// 2. Fault-injection Rename swapping .tmp-* rejects post-rename:
	//    - when replacing an existing file (txn-current), the previous regular file ("0\n") is preserved;
	//    - when creating a brand-new file (new-meta), the substituted target is removed.
	renameSwapHook := &faultCommitIO{
		failRename: func(src, _ string) bool {
			_ = os.Remove(src)
			_ = os.WriteFile(src, []byte("999\n"), 0o600)
			return false
		},
	}
	origTxnCurInfo, err := os.Lstat(filepath.Join(repoDir, "db", "txn-current"))
	if err != nil {
		t.Fatalf("Lstat(orig txn-current): %v", err)
	}
	err = fsys.replaceDBFileAtomicWith("txn-current", []byte("1\n"), txnFileMode, renameSwapHook)
	if !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("replaceDBFileAtomicWith(rename swap existing) = %v, want ErrFSCorrupt", err)
	}
	afterTxnCurInfo, err := os.Lstat(filepath.Join(repoDir, "db", "txn-current"))
	if err != nil || !os.SameFile(origTxnCurInfo, afterTxnCurInfo) {
		t.Fatalf("txn-current inode after substituted rename = (%v, %v), want preserved original inode", afterTxnCurInfo, err)
	}
	if got := string(testutil.ReadFile(t, filepath.Join(repoDir, "db", "txn-current"))); got != "0\n" {
		t.Fatalf("txn-current content after substituted rename = %q, want \"0\\n\"", got)
	}

	err = fsys.replaceDBFileAtomicWith("new-meta", []byte("1\n"), txnFileMode, renameSwapHook)
	if !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("replaceDBFileAtomicWith(rename swap new) = %v, want ErrFSCorrupt", err)
	}
	if _, statErr := os.Lstat(filepath.Join(repoDir, "db", "new-meta")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("Lstat(new-meta after substituted rename) = %v, want ErrNotExist", statErr)
	}

	verifyRootedPinnedTxnHashAndDescriptorRollback(t, fsys, repoDir)
}

func verifyRootedPinnedTxnHashAndDescriptorRollback(t *testing.T, fsys *FS, repoDir string) {
	t.Helper()
	ctx := t.Context()

	dbRoot, err := fsys.openDBRoot()
	if err != nil {
		t.Fatalf("openDBRoot: %v", err)
	}
	defer func() { _ = dbRoot.Close() }()

	// 1. Rooted (hooks == nil) publishPinnedInRoot rejects substituted .tmp-*
	// while keeping the staged file pinned so inode reuse cannot occur.
	dstInfo, err := dbRoot.Lstat("txn-current")
	if err != nil {
		t.Fatalf("Lstat(txn-current): %v", err)
	}
	tmp, tmpRel, err := openTempInDBRoot(dbRoot, ".", txnTempFileMode)
	if err != nil {
		t.Fatalf("openTempInDBRoot: %v", err)
	}
	tmpInfo, err := stageDBTemp(tmp, tmpRel, []byte("5\n"), dstInfo, syncFile)
	if err != nil {
		t.Fatalf("stageDBTemp: %v", err)
	}
	_ = dbRoot.Remove(tmpRel)
	if err = dbRoot.WriteFile(tmpRel, []byte("forged\n"), txnTempFileMode); err != nil {
		_ = tmp.Close()
		t.Fatalf("WriteFile(forged tmp): %v", err)
	}
	if err = publishPinnedInRoot(dbRoot, "", tmpRel, "txn-current", tmp, tmpInfo, dstInfo, nil, "staged metadata file changed during publication"); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("publishPinnedInRoot(rooted foreign file) = %v, want ErrFSCorrupt", err)
	}
	_ = dbRoot.Remove(tmpRel)
	if got, rErr := dbRoot.ReadFile("txn-current"); rErr != nil || string(got) != "0\n" {
		t.Fatalf("txn-current after rooted swap = (%q, %v), want \"0\\n\"", got, rErr)
	}

	// 2. Transaction hashfile (.txn/props): verify both pre-rename .t* swap and
	// post-rename destination swap preserve the previous hashfile content and inode.
	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatalf("BeginTxn: %v", err)
	}
	if err = tx.ChangeProperty(ctx, "custom:key", []byte("preserved-v1")); err != nil {
		t.Fatalf("ChangeProperty: %v", err)
	}
	txImpl := tx.(*Transaction)
	propsRel := filepath.Join("transactions", txImpl.name+".txn", "props")
	propsBeforeBytes, err := dbRoot.ReadFile(propsRel)
	if err != nil {
		t.Fatalf("ReadFile(props before): %v", err)
	}
	propsInfo, err := dbRoot.Lstat(propsRel)
	if err != nil {
		t.Fatalf("Lstat(props): %v", err)
	}
	hf, hTmpRel, err := openTxnHashTempInRoot(dbRoot, propsRel, txnTempFileMode)
	if err != nil {
		t.Fatalf("openTxnHashTempInRoot: %v", err)
	}
	hTmpInfo, err := stageTxnHashTemp(hf, hTmpRel, []byte("END\n"), propsInfo)
	if err != nil {
		t.Fatalf("stageTxnHashTemp: %v", err)
	}
	renameSwapHook := &faultCommitIO{
		failRename: func(src, _ string) bool {
			_ = os.Remove(src)
			_ = os.WriteFile(src, []byte("END\n"), 0o600)
			return false
		},
	}
	err = publishPinnedInRoot(dbRoot, filepath.Join(repoDir, "db"), hTmpRel, propsRel, hf, hTmpInfo, propsInfo, renameSwapHook, "staged transaction hashfile changed during publication")
	if !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("publishPinnedInRoot(props post-rename swap) = %v, want ErrFSCorrupt", err)
	}
	propsAfterInfo, err := dbRoot.Lstat(propsRel)
	if err != nil || !os.SameFile(propsInfo, propsAfterInfo) {
		t.Fatalf("Lstat(props after restore) = (%v, %v), want preserved inode", propsAfterInfo, err)
	}
	if gotBytes, rErr := dbRoot.ReadFile(propsRel); rErr != nil || string(gotBytes) != string(propsBeforeBytes) {
		t.Fatalf("props content after restore = (%q, %v), want %q", gotBytes, rErr, propsBeforeBytes)
	}

	verifyCopyBackupFallbackAndDestSwapGuard(t, dbRoot, repoDir, propsRel, propsBeforeBytes)

	if runtime.GOOS == "windows" {
		return
	}
	propsInfo, err = dbRoot.Lstat(propsRel)
	if err != nil {
		t.Fatalf("Lstat(refreshed props): %v", err)
	}
	propsBeforeBytes, err = dbRoot.ReadFile(propsRel)
	if err != nil {
		t.Fatalf("ReadFile(refreshed props): %v", err)
	}
	verifyPOSIXSymlinkSwapAfterInitialGuard(t, dbRoot, txImpl, repoDir, propsRel, propsInfo, propsBeforeBytes)
}

func verifyCopyBackupFallbackAndDestSwapGuard(
	t *testing.T,
	dbRoot *os.Root,
	repoDir, propsRel string,
	propsBeforeBytes []byte,
) {
	t.Helper()
	noHardlinks := func(_, _ string) error { return errors.New("hardlinks unsupported") }
	renameSwapHook := &faultCommitIO{
		failRename: func(src, _ string) bool {
			_ = os.Remove(src)
			_ = os.WriteFile(src, []byte("END\n"), 0o600)
			return false
		},
	}

	// 1. Copy-backup fallback when hardlinks fail restores props contents on post-rename mismatch.
	propsInfo, err := dbRoot.Lstat(propsRel)
	if err != nil {
		t.Fatalf("Lstat(props for copy fallback): %v", err)
	}
	hf, hTmpRel, err := openTxnHashTempInRoot(dbRoot, propsRel, txnTempFileMode)
	if err != nil {
		t.Fatalf("openTxnHashTempInRoot(copy fallback): %v", err)
	}
	hTmpInfo, err := stageTxnHashTemp(hf, hTmpRel, []byte("END\n"), propsInfo)
	if err != nil {
		t.Fatalf("stageTxnHashTemp(copy fallback): %v", err)
	}
	err = publishPinnedWithBackupLinkInRoot(
		dbRoot,
		filepath.Join(repoDir, "db"),
		hTmpRel,
		propsRel,
		hf,
		hTmpInfo,
		propsInfo,
		renameSwapHook,
		noHardlinks,
		"staged transaction hashfile changed during publication",
	)
	if !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("publishPinnedWithBackupLinkInRoot(copy fallback) = %v, want ErrFSCorrupt", err)
	}
	if gotBytes, rErr := dbRoot.ReadFile(propsRel); rErr != nil || string(gotBytes) != string(propsBeforeBytes) {
		t.Fatalf("props content after copy-backup restore = (%q, %v), want %q", gotBytes, rErr, propsBeforeBytes)
	}

	// 2. If destination changes before backup can be staged (hardlinks unavailable),
	// publication aborts BEFORE Rename runs so the destination is never overwritten.
	hf2, hTmpRel2, err := openTxnHashTempInRoot(dbRoot, propsRel, txnTempFileMode)
	if err != nil {
		t.Fatalf("openTxnHashTempInRoot(backup abort): %v", err)
	}
	hTmpInfo2, err := stageTxnHashTemp(hf2, hTmpRel2, []byte("END\n"), propsInfo)
	if err != nil {
		t.Fatalf("stageTxnHashTemp(backup abort): %v", err)
	}
	// Replace props with a fresh inode ("replaced-props") so dstInfo (propsInfo) no longer matches.
	if err = writeTxnHashInRoot(dbRoot, propsRel, svn.Props{"custom:key": []byte("preserved-v1")}); err != nil {
		_ = hf2.Close()
		t.Fatalf("writeTxnHashInRoot(refresh inode): %v", err)
	}
	renameCalled := false
	trackRename := &faultCommitIO{
		failRename: func(_, _ string) bool {
			renameCalled = true
			return false
		},
	}
	err = publishPinnedWithBackupLinkInRoot(
		dbRoot,
		filepath.Join(repoDir, "db"),
		hTmpRel2,
		propsRel,
		hf2,
		hTmpInfo2,
		propsInfo,
		trackRename,
		noHardlinks,
		"staged transaction hashfile changed during publication",
	)
	if !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("publishPinnedWithBackupLinkInRoot(stale dstInfo) = %v, want ErrFSCorrupt", err)
	}
	if renameCalled {
		t.Fatal("Rename ran despite failed destination backup verification")
	}

	// 3. Windows read-only destination attribute helper rejects swapped destination
	// without clearing read-only attributes on the replacement target. Keep origHold
	// open across removal/recreate so file-ID/inode reuse cannot defeat SameFile.
	if err = dbRoot.WriteFile("ro-dst", []byte("orig"), 0o444); err != nil {
		t.Fatalf("WriteFile(ro-dst): %v", err)
	}
	roDstInfo, err := dbRoot.Lstat("ro-dst")
	if err != nil {
		t.Fatalf("Lstat(ro-dst): %v", err)
	}
	origHold, err := dbRoot.Open("ro-dst")
	if err != nil {
		t.Fatalf("Open(ro-dst pin): %v", err)
	}
	defer func() { _ = origHold.Close() }()
	if _, err = setWindowsReadOnlyInRoot(dbRoot, "ro-dst", roDstInfo, false); err != nil {
		t.Fatalf("clear ro-dst before removal: %v", err)
	}
	if err = dbRoot.Remove("ro-dst"); err != nil {
		t.Fatalf("Remove(ro-dst): %v", err)
	}
	if err = dbRoot.WriteFile("ro-dst", []byte("swapped-ro"), 0o444); err != nil {
		t.Fatalf("WriteFile(swapped ro-dst): %v", err)
	}
	if runtime.GOOS == "windows" {
		if _, attrErr := setWindowsReadOnlyInRoot(dbRoot, "ro-dst", roDstInfo, false); !errors.Is(attrErr, svn.ErrFSCorrupt) {
			t.Fatalf("setWindowsReadOnlyInRoot(swapped regular) = %v, want ErrFSCorrupt", attrErr)
		}
		afterRO, stErr := dbRoot.Lstat("ro-dst")
		if stErr != nil || afterRO.Mode().Perm()&0o200 != 0 {
			t.Fatalf("swapped ro-dst mode = (%v, %v), want read-only preserved", afterRO, stErr)
		}
	}
	_ = origHold.Close()
	if err = removeInDBRootIfExists(dbRoot, "ro-dst"); err != nil {
		t.Fatalf("removeInDBRootIfExists(ro-dst): %v", err)
	}

	verifyReadOnlyCopyBackupCleanupAndFailedRestorePreservation(t)
}

func verifyReadOnlyCopyBackupCleanupAndFailedRestorePreservation(t *testing.T) {
	t.Helper()
	noHardlinks := func(_, _ string) error { return errors.New("hardlinks unsupported") }
	subDir := filepath.Join(t.TempDir(), "ro-copy-bak")
	if err := os.MkdirAll(subDir, 0o750); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	dirRoot, err := os.OpenRoot(subDir)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer func() { _ = dirRoot.Close() }()

	// 1. Successful replacement of a 0444 read-only file with copy-backup fallback
	// removes the 0444 copy-backup .tmp-* cleanly (zero leaked temp files).
	if err = dirRoot.WriteFile("revprop", []byte("old-ro\n"), 0o444); err != nil {
		t.Fatalf("WriteFile(revprop): %v", err)
	}
	dstInfo, err := dirRoot.Lstat("revprop")
	if err != nil {
		t.Fatalf("Lstat(revprop): %v", err)
	}
	tmp, tmpRel, err := openTempInDBRoot(dirRoot, ".", txnTempFileMode)
	if err != nil {
		t.Fatalf("openTempInDBRoot: %v", err)
	}
	tmpInfo, err := stageDBTemp(tmp, tmpRel, []byte("new-ro\n"), dstInfo, syncFile)
	if err != nil {
		t.Fatalf("stageDBTemp: %v", err)
	}
	if err = publishPinnedWithBackupLinkInRoot(dirRoot, subDir, tmpRel, "revprop", tmp, tmpInfo, dstInfo, nil, noHardlinks, "corrupt"); err != nil {
		t.Fatalf("publishPinnedWithBackupLinkInRoot(0444 success): %v", err)
	}
	entries, err := os.ReadDir(subDir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "revprop" {
		t.Fatalf("entries after 0444 copy-backup success = (%v, %v), want only [revprop]", entries, err)
	}

	// 2. If backup restoration itself cannot overwrite rel (e.g. rel replaced by a
	// non-empty directory), the verified backup file is preserved on disk and the
	// restoration error is joined into the returned error.
	dstInfo2, err := dirRoot.Lstat("revprop")
	if err != nil {
		t.Fatalf("Lstat(revprop2): %v", err)
	}
	tmp2, tmpRel2, err := openTempInDBRoot(dirRoot, ".", txnTempFileMode)
	if err != nil {
		t.Fatalf("openTempInDBRoot2: %v", err)
	}
	tmpInfo2, err := stageDBTemp(tmp2, tmpRel2, []byte("unreached\n"), dstInfo2, syncFile)
	if err != nil {
		t.Fatalf("stageDBTemp2: %v", err)
	}
	dirBlockHook := &faultCommitIO{
		failRename: func(src, dst string) bool {
			_ = removeIfExists(src)
			_ = removeIfExists(dst)
			_ = os.MkdirAll(filepath.Join(dst, "blocker"), 0o750)
			return false
		},
	}
	pubErr := publishPinnedWithBackupLinkInRoot(dirRoot, subDir, tmpRel2, "revprop", tmp2, tmpInfo2, dstInfo2, dirBlockHook, noHardlinks, "corrupt")
	if pubErr == nil || !strings.Contains(pubErr.Error(), "restore backup") {
		t.Fatalf("publishPinnedWithBackupLinkInRoot(blocked restore) = %v, want joined restore backup error", pubErr)
	}
	foundBackup := false
	afterEntries, err := os.ReadDir(subDir)
	if err != nil {
		t.Fatalf("ReadDir(after blocked restore): %v", err)
	}
	for _, e := range afterEntries {
		if strings.HasPrefix(e.Name(), ".tmp-") {
			if got, rErr := dirRoot.ReadFile(e.Name()); rErr == nil && string(got) == "new-ro\n" {
				foundBackup = true
			}
			_ = removeInDBRootIfExists(dirRoot, e.Name())
		}
	}
	if !foundBackup {
		t.Fatal("expected verified backup copy of revprop to be preserved when restoration failed")
	}
}

func verifyPOSIXSymlinkSwapAfterInitialGuard(
	t *testing.T,
	dbRoot *os.Root,
	txImpl *Transaction,
	repoDir, propsRel string,
	propsInfo os.FileInfo,
	propsBeforeBytes []byte,
) {
	t.Helper()

	// 1. Pre-rename symlink swap on props.t* while hf is pinned rejects and preserves props.
	hf, hTmpRel, err := openTxnHashTempInRoot(dbRoot, propsRel, txnTempFileMode)
	if err != nil {
		t.Fatalf("openTxnHashTempInRoot(symlink): %v", err)
	}
	hTmpInfo, err := stageTxnHashTemp(hf, hTmpRel, []byte("END\n"), propsInfo)
	if err != nil {
		t.Fatalf("stageTxnHashTemp(symlink): %v", err)
	}
	hTmpAbs := filepath.Join(repoDir, "db", hTmpRel)
	_ = os.Remove(hTmpAbs)
	if err = os.Symlink("../../current", hTmpAbs); err != nil {
		_ = hf.Close()
		t.Fatalf("Symlink(props.t*): %v", err)
	}
	if err = publishPinnedInRoot(dbRoot, "", hTmpRel, propsRel, hf, hTmpInfo, propsInfo, nil, "staged transaction hashfile changed during publication"); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("publishPinnedInRoot(props.t* symlink) = %v, want ErrFSCorrupt", err)
	}
	if gotBytes, rErr := dbRoot.ReadFile(propsRel); rErr != nil || string(gotBytes) != string(propsBeforeBytes) {
		t.Fatalf("props after symlink swap = (%q, %v), want preserved", gotBytes, rErr)
	}
	if _, leftErr := dbRoot.Lstat(hTmpRel); !errors.Is(leftErr, os.ErrNotExist) {
		t.Fatalf("Lstat(props.t* after cleanup) = %v, want ErrNotExist", leftErr)
	}

	// 2. Direct rollbackProtorevDescriptorInRoot after initial origInfo capture:
	// replacing a 0444 protorev with a symlink to ../current (0640) must NOT alter
	// db/current's permissions or contents (no path-based dbRoot.Chmod).
	if err = dbRoot.Chmod("current", 0o640); err != nil {
		t.Fatalf("Chmod(current 0640): %v", err)
	}
	protoRel := txImpl.protoRelative()
	if err = dbRoot.Chmod(protoRel, 0o444); err != nil {
		t.Fatalf("Chmod(protoRel 0444): %v", err)
	}
	origProtoInfo, err := dbRoot.Lstat(protoRel)
	if err != nil {
		t.Fatalf("Lstat(protoRel): %v", err)
	}
	protoAbs := txImpl.protorevPath()
	_ = os.Chmod(protoAbs, 0o600)
	_ = os.Remove(protoAbs)
	if err = os.Symlink("../current", protoAbs); err != nil {
		t.Fatalf("Symlink(protoAbs -> ../current): %v", err)
	}
	txImpl.rollbackProtorevDescriptorInRoot(dbRoot, protoRel, origProtoInfo)

	curInfo, err := dbRoot.Stat("current")
	if err != nil || curInfo.Mode().Perm() != 0o640 {
		t.Fatalf("db/current mode after descriptor rollback guard = (%v, %v), want 0640", curInfo, err)
	}
	if curBytes, rErr := dbRoot.ReadFile("current"); rErr != nil || string(curBytes) != "0\n" {
		t.Fatalf("db/current content after descriptor rollback guard = (%q, %v), want \"0\\n\"", curBytes, rErr)
	}
}
