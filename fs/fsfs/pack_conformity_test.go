package fsfs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func commitSampleRevisions(ctx context.Context, t *testing.T, fsys *FS, count int, propSize int) {
	t.Helper()
	for i := range count {
		base, err := fsys.YoungestRevision(ctx)
		if err != nil {
			t.Fatalf("YoungestRevision: %v", err)
		}
		tx, err := fsys.BeginTxn(ctx, base)
		if err != nil {
			t.Fatalf("BeginTxn(%d): %v", base, err)
		}
		root, err := tx.Root(ctx)
		if err != nil {
			_ = tx.Abort(ctx)
			t.Fatalf("Root: %v", err)
		}
		if i == 0 {
			if err = root.MakeDir(ctx, "/dir"); err != nil {
				_ = tx.Abort(ctx)
				t.Fatalf("MakeDir: %v", err)
			}
		}
		filePath := fmt.Sprintf("/dir/f-%02d.txt", i)
		if err = root.MakeFile(ctx, filePath); err != nil {
			_ = tx.Abort(ctx)
			t.Fatalf("MakeFile(%s): %v", filePath, err)
		}
		payload := fmt.Sprintf("payload-rev-%d-%s\n", i+1, strings.Repeat("x", 64+i*7))
		if err = root.ApplyText(ctx, filePath, strings.NewReader(payload)); err != nil {
			_ = tx.Abort(ctx)
			t.Fatalf("ApplyText(%s): %v", filePath, err)
		}
		if err = root.ChangeNodeProp(ctx, filePath, "svn:mime-type", []byte("text/plain")); err != nil {
			_ = tx.Abort(ctx)
			t.Fatalf("ChangeNodeProp: %v", err)
		}
		rev, err := tx.Commit(ctx, nil, false)
		if err != nil {
			t.Fatalf("Commit(%d): %v", i+1, err)
		}
		logMsg := bytes.Repeat([]byte("L"), max(propSize, 8))
		if err = fsys.ChangeRevisionProp(ctx, rev, "svn:log", logMsg, nil, true); err != nil {
			t.Fatalf("ChangeRevisionProp(r%d): %v", rev, err)
		}
	}
}

func TestPackActionValidAndUnsupportedFormats(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	for _, action := range []fs.PackAction{
		fs.PackActionStart,
		fs.PackActionEnd,
		fs.PackActionStartRevprop,
		fs.PackActionEndRevprop,
	} {
		if !action.Valid() {
			t.Fatalf("PackAction(%d).Valid() = false, want true", action)
		}
	}
	if fs.PackAction(-1).Valid() || fs.PackAction(99).Valid() {
		t.Fatal("out-of-range PackAction reported Valid() == true")
	}

	var nilFS *FS
	if err := nilFS.Pack(ctx, nil); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("(*FS)(nil).Pack = %v, want ErrIncorrectParams", err)
	}

	// Formats 1–2 (linear layout) reject Pack with ErrFSUnsupportedFormat.
	for _, fmtNum := range []int{1, 2} {
		repoDir := filepath.Join(t.TempDir(), fmt.Sprintf("fmt-%d", fmtNum))
		fsys, err := Create(ctx, repoDir, CreateOptions{Format: fmtNum})
		if err != nil {
			t.Fatalf("Create(format %d): %v", fmtNum, err)
		}
		if pErr := fsys.Pack(ctx, nil); !errors.Is(pErr, svn.ErrFSUnsupportedFormat) {
			_ = fsys.Close()
			t.Fatalf("Pack(format %d) = %v, want ErrFSUnsupportedFormat", fmtNum, pErr)
		}
		_ = fsys.Close()
	}

	// Format 3 (sharded pre-1.6 without min-unpacked-rev) also rejects Pack.
	fmt3Dir := filepath.Join(t.TempDir(), "fmt-3")
	fs3, err := Create(ctx, fmt3Dir, CreateOptions{Format: 3, ShardSize: 2})
	if err != nil {
		t.Fatalf("Create(format 3): %v", err)
	}
	defer testutil.Close(t, fs3)
	if pErr := fs3.Pack(ctx, nil); !errors.Is(pErr, svn.ErrFSUnsupportedFormat) {
		t.Fatalf("Pack(format 3) = %v, want ErrFSUnsupportedFormat", pErr)
	}
}

func TestPackFormats4678ConformityAndSVNAdminInterop(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	_, hasSVNAdminErr := exec.LookPath("svnadmin")

	for _, fmtNum := range []int{4, 6, 7, 8} {
		t.Run(fmt.Sprintf("format_%d", fmtNum), func(t *testing.T) {
			t.Parallel()
			repoDir := filepath.Join(t.TempDir(), "repo")
			fsys, err := Create(ctx, repoDir, CreateOptions{Format: fmtNum, ShardSize: 4})
			if err != nil {
				t.Fatalf("Create(format %d): %v", fmtNum, err)
			}
			t.Cleanup(func() { testutil.Close(t, fsys) })

			// 9 commits => r0..r9 => shards 0 (r0..r3) and 1 (r4..r7) complete,
			// shard 2 (r8..r9) remains unpacked; min-unpacked-rev advances to 8.
			commitSampleRevisions(ctx, t, fsys, 9, 512)

			// Keep an open revisionFile across Pack to verify active readers survive.
			inFlightRoot, err := fsys.RevisionRoot(ctx, 2)
			if err != nil {
				t.Fatalf("RevisionRoot(2) pre-pack: %v", err)
			}

			type event struct {
				shard  int64
				action fs.PackAction
			}
			var events []event
			if err = fsys.Pack(ctx, func(shard int64, action fs.PackAction) error {
				events = append(events, event{shard: shard, action: action})
				return nil
			}); err != nil {
				t.Fatalf("Pack(format %d): %v", fmtNum, err)
			}

			if gotMin := fsys.MinUnpackedRevision(); gotMin != 8 {
				t.Fatalf("MinUnpackedRevision() = %d, want 8", gotMin)
			}

			var wantEvents []event
			if fmtNum >= 6 {
				wantEvents = []event{
					{0, fs.PackActionStart},
					{0, fs.PackActionStartRevprop},
					{0, fs.PackActionEndRevprop},
					{0, fs.PackActionEnd},
					{1, fs.PackActionStart},
					{1, fs.PackActionStartRevprop},
					{1, fs.PackActionEndRevprop},
					{1, fs.PackActionEnd},
				}
			} else {
				wantEvents = []event{
					{0, fs.PackActionStart},
					{0, fs.PackActionEnd},
					{1, fs.PackActionStart},
					{1, fs.PackActionEnd},
				}
			}
			if !slices.Equal(events, wantEvents) {
				t.Fatalf("notify events = %+v, want %+v", events, wantEvents)
			}

			// Second Pack call is an idempotent no-op with zero notifications.
			var secondEvents []event
			if err = fsys.Pack(ctx, func(shard int64, action fs.PackAction) error {
				secondEvents = append(secondEvents, event{shard, action})
				return nil
			}); err != nil || len(secondEvents) != 0 {
				t.Fatalf("idempotent Pack = (%v, %+v), want (nil, empty)", err, secondEvents)
			}

			// Verify loose shard directories 0 and 1 were cleaned up while r0 revprop stays loose.
			for _, shard := range []string{"0", "1"} {
				if _, statErr := os.Stat(filepath.Join(repoDir, "db", "revs", shard)); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("loose db/revs/%s still exists after Pack: %v", shard, statErr)
				}
			}
			if fmtNum >= 6 {
				if _, statErr := os.Stat(filepath.Join(repoDir, "db", "revprops", "0", "0")); statErr != nil {
					t.Fatalf("db/revprops/0/0 must stay unpacked: %v", statErr)
				}
				if _, statErr := os.Stat(filepath.Join(repoDir, "db", "revprops", "1")); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("loose db/revprops/1 still exists after Pack: %v", statErr)
				}
			}

			// Verify pre-pack root and freshly reopened FS read all packed + unpacked revisions & revprops.
			var preBuf bytes.Buffer
			if err = inFlightRoot.FileContents(ctx, "/dir/f-01.txt", &preBuf); err != nil {
				t.Fatalf("inFlightRoot.FileContents after Pack: %v", err)
			}
			reopened, err := Open(ctx, repoDir)
			if err != nil {
				t.Fatalf("Open(reopened): %v", err)
			}
			defer testutil.Close(t, reopened)
			if err = reopened.Verify(ctx, 0, 9); err != nil {
				t.Fatalf("reopened.Verify(0..9): %v", err)
			}
			for r := svn.Revnum(1); r <= 9; r++ {
				rRoot, rErr := reopened.RevisionRoot(ctx, r)
				if rErr != nil {
					t.Fatalf("RevisionRoot(%d): %v", r, rErr)
				}
				var content bytes.Buffer
				target := fmt.Sprintf("/dir/f-%02d.txt", r-1)
				if cErr := rRoot.FileContents(ctx, target, &content); cErr != nil || !strings.HasPrefix(content.String(), fmt.Sprintf("payload-rev-%d-", r)) {
					t.Fatalf("r%d FileContents(%s) = (%q, %v)", r, target, content.String(), cErr)
				}
				props, pErr := reopened.RevisionProps(ctx, r)
				if pErr != nil || len(props["svn:log"]) != 512 {
					t.Fatalf("r%d RevisionProps = (%v, %v), want 512-byte svn:log", r, len(props["svn:log"]), pErr)
				}
			}

			// Cross-verify on-disk binary compatibility with Apache Subversion svnadmin verify when available.
			if hasSVNAdminErr == nil {
				cmd, cErr := testutil.SVNCommand(ctx, "svnadmin", "verify", repoDir)
				if cErr != nil {
					t.Fatalf("SVNCommand(svnadmin verify): %v", cErr)
				}
				if out, vErr := cmd.CombinedOutput(); vErr != nil {
					t.Fatalf("svnadmin verify failed on format-%d Go-packed repo (%v):\n%s", fmtNum, vErr, out)
				}
			}
		})
	}
}

func TestPackRevpropChunkSplittingCancellationAndNotifyAbort(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "pack-revprop-split")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8, ShardSize: 4})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// 4 revisions with 10 KiB log messages (> 16 KiB uncompressed RevPropPackSize)
	// force writeRevpropPackChunksInRoot to split shard 0 across multiple pack files.
	commitSampleRevisions(ctx, t, fsys, 3, 10*1024)

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if cErr := fsys.Pack(canceledCtx, nil); !errors.Is(cErr, context.Canceled) {
		t.Fatalf("Pack(canceled) = %v, want context.Canceled", cErr)
	}

	errStop := errors.New("stop-from-notify")
	if nErr := fsys.Pack(ctx, func(_ int64, _ fs.PackAction) error { return errStop }); !errors.Is(nErr, errStop) {
		t.Fatalf("Pack(notify error) = %v, want errStop", nErr)
	}
	if fsys.MinUnpackedRevision() != 0 {
		t.Fatalf("MinUnpackedRevision after aborted notify = %d, want 0", fsys.MinUnpackedRevision())
	}

	if err = fsys.Pack(ctx, nil); err != nil {
		t.Fatalf("Pack(split revprops): %v", err)
	}
	manifestBytes, err := os.ReadFile(filepath.Join(repoDir, "db", "revprops", "0.pack", "manifest")) //nolint:gosec // test path
	if err != nil {
		t.Fatalf("ReadFile(0.pack/manifest): %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(string(manifestBytes), "\n"), "\n")
	if len(lines) != 3 || lines[0] == lines[2] {
		t.Fatalf("expected 3 manifest lines split across multiple chunks, got %v", lines)
	}
	for r := svn.Revnum(1); r <= 3; r++ {
		props, pErr := fsys.RevisionProps(ctx, r)
		if pErr != nil || len(props["svn:log"]) != 10*1024 {
			t.Fatalf("RevisionProps(r%d) after chunked pack = (%d, %v)", r, len(props["svn:log"]), pErr)
		}
	}

	// ShardSize == 1 special case (revprops.c:325): shard 0 contains only r0 so
	// db/revprops/0.pack is omitted while db/revprops/1.pack packs r1.
	ss1Dir := filepath.Join(t.TempDir(), "pack-shardsize-1")
	ss1FS, err := Create(ctx, ss1Dir, CreateOptions{Format: 8, ShardSize: 1})
	if err != nil {
		t.Fatalf("Create(ShardSize=1): %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, ss1FS) })
	commitSampleRevisions(ctx, t, ss1FS, 2, 64)
	if err = ss1FS.Pack(ctx, nil); err != nil {
		t.Fatalf("Pack(ShardSize=1): %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(ss1Dir, "db", "revprops", "0.pack")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("ShardSize=1 must not create db/revprops/0.pack for r0: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(ss1Dir, "db", "revprops", "1.pack", "manifest")); statErr != nil {
		t.Fatalf("ShardSize=1 expected db/revprops/1.pack/manifest: %v", statErr)
	}
	if _, lookErr := exec.LookPath("svnadmin"); lookErr == nil {
		cmd, cErr := testutil.SVNCommand(ctx, "svnadmin", "verify", ss1Dir)
		if cErr != nil {
			t.Fatalf("SVNCommand: %v", cErr)
		}
		if out, vErr := cmd.CombinedOutput(); vErr != nil {
			t.Fatalf("svnadmin verify(ShardSize=1) failed (%v):\n%s", vErr, out)
		}
	}

	// Symlinked loose revision in unpacked shard must fail Pack with ErrFSCorrupt
	// without advancing min-unpacked-rev.
	tamperDir := filepath.Join(t.TempDir(), "pack-tamper-symlink")
	tamperFS, err := Create(ctx, tamperDir, CreateOptions{Format: 8, ShardSize: 2})
	if err != nil {
		t.Fatalf("Create(tamper): %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, tamperFS) })
	commitSampleRevisions(ctx, t, tamperFS, 2, 32)
	r1Loose := filepath.Join(tamperDir, "db", "revs", "0", "1")
	_ = os.Chmod(r1Loose, 0o600)
	if err = os.Remove(r1Loose); err != nil {
		t.Fatalf("Remove(r1): %v", err)
	}
	if err = os.Symlink("0", r1Loose); err == nil {
		if pErr := tamperFS.Pack(ctx, nil); !errors.Is(pErr, svn.ErrFSCorrupt) {
			t.Fatalf("Pack(symlinked r1) = %v, want ErrFSCorrupt", pErr)
		}
		if tamperFS.MinUnpackedRevision() != 0 {
			t.Fatalf("MinUnpackedRevision after failed Pack = %d, want 0", tamperFS.MinUnpackedRevision())
		}
	}

	// Corrupted loose logical index MD5 must fail Pack with ErrFSCorrupt rather
	// than being silently re-indexed into the pack file.
	badIdxDir := filepath.Join(t.TempDir(), "pack-corrupt-l2p")
	badIdxFS, err := Create(ctx, badIdxDir, CreateOptions{Format: 8, ShardSize: 2})
	if err != nil {
		t.Fatalf("Create(badIdx): %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, badIdxFS) })
	commitSampleRevisions(ctx, t, badIdxFS, 2, 32)
	r1Path := filepath.Join(badIdxDir, "db", "revs", "0", "1")
	_ = os.Chmod(r1Path, 0o600)
	r1Raw, err := os.ReadFile(r1Path) //nolint:gosec // test fixture
	if err != nil {
		t.Fatalf("ReadFile(r1): %v", err)
	}
	fParsed, err := parseLogicalFooter(r1Raw)
	if err != nil {
		t.Fatalf("parseLogicalFooter: %v", err)
	}
	r1Raw[fParsed.p2lOffset-1] ^= 0x01
	if err = os.WriteFile(r1Path, r1Raw, 0o600); err != nil { //nolint:gosec // test fixture
		t.Fatalf("WriteFile(corrupt r1): %v", err)
	}
	if pErr := badIdxFS.Pack(ctx, nil); !errors.Is(pErr, svn.ErrFSCorrupt) {
		t.Fatalf("Pack(corrupt loose index MD5) = %v, want ErrFSCorrupt", pErr)
	}

	verifyPrivateShardPermPreservation(ctx, t)
}

func verifyPrivateShardPermPreservation(ctx context.Context, t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	privDir := filepath.Join(t.TempDir(), "pack-private-perms")
	privFS, cErr := Create(ctx, privDir, CreateOptions{Format: 8, ShardSize: 2})
	if cErr != nil {
		t.Fatalf("Create(privFS): %v", cErr)
	}
	t.Cleanup(func() { testutil.Close(t, privFS) })
	commitSampleRevisions(ctx, t, privFS, 2, 32)
	_ = os.Chmod(filepath.Join(privDir, "db", "revs", "0"), 0o700)
	_ = os.Chmod(filepath.Join(privDir, "db", "revs", "0", "0"), 0o400)
	_ = os.Chmod(filepath.Join(privDir, "db", "revs", "0", "1"), 0o400)
	_ = os.Chmod(filepath.Join(privDir, "db", "revprops", "0"), 0o700)
	_ = os.Chmod(filepath.Join(privDir, "db", "revprops", "0", "1"), 0o600)
	if pErr := privFS.Pack(ctx, nil); pErr != nil {
		t.Fatalf("Pack(private perms): %v", pErr)
	}
	packStat, sErr := os.Stat(filepath.Join(privDir, "db", "revs", "0.pack", "pack"))
	if sErr != nil || packStat.Mode().Perm()&0o077 != 0 {
		t.Fatalf("0.pack/pack mode = (%v, %v), want no group/other bits", packStat.Mode().Perm(), sErr)
	}
	rpStat, sErr := os.Stat(filepath.Join(privDir, "db", "revprops", "0.pack", "1.0"))
	if sErr != nil || rpStat.Mode().Perm()&0o077 != 0 {
		t.Fatalf("revprops/0.pack/1.0 mode = (%v, %v), want no group/other bits", rpStat.Mode().Perm(), sErr)
	}
}
