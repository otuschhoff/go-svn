package fsfs

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/hashfile"
)

func TestNodeOriginO1NewStyleAndLegacyNodeOriginsCacheConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Format 8 repository: NodeOrigin resolves "/" -> 0 and "<counter>-<rev>"
	// in O(1) across modifications and copies without walking predecessors.
	f8Dir := filepath.Join(t.TempDir(), "f8")
	f8, err := Create(ctx, f8Dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, f8) })

	for rev := range 5 {
		tx, bErr := f8.BeginTxn(ctx, svn.Revnum(rev))
		if bErr != nil {
			t.Fatal(bErr)
		}
		tr, rErr := tx.Root(ctx)
		if rErr != nil {
			t.Fatal(rErr)
		}
		switch rev {
		case 0:
			if err = tr.MakeDir(ctx, "/trunk"); err != nil {
				t.Fatal(err)
			}
			if err = tr.MakeFile(ctx, "/trunk/a.txt"); err != nil {
				t.Fatal(err)
			}
		case 3:
			if err = tr.Copy(ctx, 3, "/trunk", "/branch"); err != nil {
				t.Fatal(err)
			}
		}
		target := "/trunk/a.txt"
		if rev == 4 {
			target = "/branch/a.txt"
		}
		if err = tr.ApplyText(ctx, target, bytes.NewReader([]byte("x\n"))); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Commit(ctx, nil, false); err != nil {
			t.Fatal(err)
		}
	}

	r5, err := f8.RevisionRoot(ctx, 5)
	if err != nil {
		t.Fatal(err)
	}
	if origRoot, rErr := r5.NodeOrigin(ctx, "/"); rErr != nil || origRoot != 0 {
		t.Fatalf("NodeOrigin(/) = (%d, %v), want (0, nil)", origRoot, rErr)
	}
	if origBranch, bErr := r5.NodeOrigin(ctx, "/branch/a.txt"); bErr != nil || origBranch != 1 {
		t.Fatalf("NodeOrigin(/branch/a.txt) = (%d, %v), want (1, nil)", origBranch, bErr)
	}

	// Corrupt new-style node IDs (future origin > node.ID.Revision, zero,
	// non-numeric, empty counter, or int64 overflow) are rejected by NodeOrigin.
	for _, badNodeID := range []string{"0-6", "0-0", "0-abc", "-1", " -1", "0-99999999999999999999999"} {
		corruptRoot := *r5.(*Root)
		corruptRoot.root.ID = ID{Node: badNodeID, Copy: "0", Revision: 5, Item: 2}
		if _, nErr := corruptRoot.NodeOrigin(ctx, "/"); !errors.Is(nErr, svn.ErrFSCorrupt) || !strings.Contains(nErr.Error(), "invalid node-ID origin revision") {
			t.Fatalf("NodeOrigin(bad ID %q) = %v, want ErrFSCorrupt('invalid node-ID origin revision')", badNodeID, nErr)
		}
	}

	// readPredecessor rejects equal/future predecessor revisions independently.
	if _, badErr := r5.(*Root).filesystem.readPredecessor(ctx, 2, ID{Node: "0-1", Copy: "0", Revision: 2, Item: 4}, make(map[ID]struct{})); !errors.Is(badErr, svn.ErrFSCorrupt) {
		t.Fatalf("readPredecessor(same/future rev) = %v, want ErrFSCorrupt", badErr)
	}

	// 2. Legacy format 2 repository: NodeOrigin populates Apache-compatible
	// db/node-origins/<shard> hashfiles, reuses them across fresh *FS opens,
	// detects conflicting on-disk origin records, and tolerates read-only dirs.
	f2Dir := filepath.Join(t.TempDir(), "f2")
	f2, err := Create(ctx, f2Dir, CreateOptions{Format: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, f2) })

	// Create 40 files in r1 so global base-36 node IDs span both 1-char ("1".."z")
	// and 2-char ("10"..) shards, then copy and modify in r2..r3.
	tx1, err := f2.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	r1Tx, err := tx1.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 40 {
		p := "/f-" + strconv.Itoa(i) + ".txt"
		if err = r1Tx.MakeFile(ctx, p); err != nil {
			t.Fatal(err)
		}
		if err = r1Tx.ApplyText(ctx, p, bytes.NewReader([]byte("seed\n"))); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = tx1.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	tx2, err := f2.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	r2Tx, err := tx2.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r2Tx.Copy(ctx, 1, "/f-0.txt", "/copied-0.txt"); err != nil {
		t.Fatal(err)
	}
	if err = r2Tx.Copy(ctx, 1, "/f-38.txt", "/copied-38.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err = tx2.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	tx3, err := f2.BeginTxn(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	r3Tx, err := tx3.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r3Tx.ApplyText(ctx, "/copied-38.txt", bytes.NewReader([]byte("updated\n"))); err != nil {
		t.Fatal(err)
	}
	if _, err = tx3.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	f2R3, err := f2.RevisionRoot(ctx, 3)
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"/copied-0.txt", "/copied-38.txt"} {
		orig, oErr := f2R3.NodeOrigin(ctx, target)
		if oErr != nil || orig != 1 {
			t.Fatalf("legacy NodeOrigin(%s) = (%d, %v), want (1, nil)", target, orig, oErr)
		}
	}

	// Verify Apache shard layout: 1-char node IDs ("0"–"z", e.g. f-0.txt) map to
	// db/node-origins/0 (fs_fs.c:path_node_origin), while 2-char node IDs ("10"–"1z",
	// e.g. f-38.txt) map to db/node-origins/1 without colliding!
	n0, err := f2R3.(*Root).NodeRevisionAt(ctx, "/copied-0.txt")
	if err != nil {
		t.Fatal(err)
	}
	canon0, shard0, ok0 := legacyNodeOriginShard(n0.ID.Node)
	if !ok0 || len(canon0) != 1 || shard0 != "0" {
		t.Fatalf("legacyNodeOriginShard(%q) = (%q, %q, %v), want 1-char ID in shard '0'", n0.ID.Node, canon0, shard0, ok0)
	}

	n38, err := f2R3.(*Root).NodeRevisionAt(ctx, "/copied-38.txt")
	if err != nil {
		t.Fatal(err)
	}
	canon38, shard38, ok := legacyNodeOriginShard(n38.ID.Node)
	if !ok || len(canon38) < 2 || shard38 != canon38[:len(canon38)-1] {
		t.Fatalf("legacyNodeOriginShard(%q) = (%q, %q, %v)", n38.ID.Node, canon38, shard38, ok)
	}
	shardFile := filepath.Join(f2Dir, "db", "node-origins", shard38)
	repoOSRoot, err := os.OpenRoot(f2Dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repoOSRoot.Close() })

	rawShard0, err := repoOSRoot.ReadFile(filepath.Join("db", "node-origins", "0"))
	if err != nil {
		t.Fatalf("expected persisted db/node-origins/0 for 1-char ID %q: %v", canon0, err)
	}
	parsedShard0, err := hashfile.Read(bytes.NewReader(rawShard0))
	if err != nil || !strings.HasPrefix(string(parsedShard0[canon0]), n0.ID.Node+".") {
		t.Fatalf("unexpected db/node-origins/0 contents: (%v, %v)", parsedShard0, err)
	}

	rawShard, err := repoOSRoot.ReadFile(filepath.Join("db", "node-origins", shard38))
	if err != nil {
		t.Fatalf("expected persisted db/node-origins/%s: %v", shard38, err)
	}
	parsedShard, err := hashfile.Read(bytes.NewReader(rawShard))
	if err != nil || !strings.HasPrefix(string(parsedShard[canon38]), n38.ID.Node+".") {
		t.Fatalf("unexpected db/node-origins/%s contents: (%v, %v)", shard38, parsedShard, err)
	}
	if _, collided := parsedShard[canon0]; collided {
		t.Fatalf("1-char ID %q must not be written into 2-char shard db/node-origins/%s: %v", canon0, shard38, parsedShard)
	}

	// Subversion 1.9+ util.c compatibility: if an external svn 1.9+ binary wrote
	// a 1-char key into db/node-origins/<c> when db/node-origins/0 is absent,
	// readLegacyNodeOriginOnDisk still finds it without re-walking history.
	n1, err := f2R3.(*Root).NodeRevisionAt(ctx, "/f-1.txt")
	if err != nil {
		t.Fatal(err)
	}
	canon1, _, ok1 := legacyNodeOriginShard(n1.ID.Node)
	if !ok1 || len(canon1) != 1 || canon1 == "0" {
		t.Fatalf("expected non-zero 1-char ID for /f-1.txt, got %q", n1.ID.Node)
	}
	var svn19Buf bytes.Buffer
	if err = hashfile.Write(&svn19Buf, svn.Props{canon1: []byte(n1.ID.String())}); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(f2Dir, "db", "node-origins", canon1), svn19Buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	gotRev, gotFound, err := readLegacyNodeOriginOnDisk(filepath.Join(f2Dir, "db", "node-origins"), "0", canon1, n1.ID)
	if err != nil || !gotFound || gotRev != 1 {
		t.Fatalf("readLegacyNodeOriginOnDisk(svn 1.9+ shard %q) = (%d, %v, %v), want (1, true, nil)", canon1, gotRev, gotFound, err)
	}

	// Reopening with a fresh Cache reads directly from db/node-origins/<shard>.
	reopened, err := Open(ctx, f2Dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, reopened) })
	reR3, err := reopened.RevisionRoot(ctx, 3)
	if err != nil {
		t.Fatal(err)
	}
	if orig, oErr := reR3.NodeOrigin(ctx, "/copied-38.txt"); oErr != nil || orig != 1 {
		t.Fatalf("reopened legacy NodeOrigin = (%d, %v), want (1, nil)", orig, oErr)
	}

	// Conflicting existing entry in db/node-origins/<shard> is rejected with ErrFSCorrupt.
	if pErr := persistNodeOriginToFile(shardFile, canon38, n38.ID.Node+".0.r2/999"); !errors.Is(pErr, svn.ErrFSCorrupt) || !strings.Contains(pErr.Error(), "conflicting value") {
		t.Fatalf("persistNodeOriginToFile(conflict) = %v, want ErrFSCorrupt('conflicting value')", pErr)
	}

	// Non-permission storage failure (e.g. shardPath is a directory -> EISDIR) is propagated, NOT swallowed!
	badDirShard := filepath.Join(f2Dir, "db", "node-origins", "isdir")
	if err = os.MkdirAll(badDirShard, 0o755); err != nil {
		t.Fatal(err)
	}
	if ioErr := persistNodeOriginToFile(badDirShard, "isdir0", "isdir0.0.r1/10"); ioErr == nil {
		t.Fatal("expected non-permission storage error on directory shardPath to propagate")
	}

	// Concurrent NodeOrigin calls across separate *FS handles for distinct legacy
	// IDs sharing shard "1" ("10", "11", "12", "13" -> f-34..f-37) preserve ALL entries!
	if err = os.RemoveAll(filepath.Join(f2Dir, "db", "node-origins")); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for idx := 34; idx <= 39; idx++ {
		targetPath := "/f-" + strconv.Itoa(idx) + ".txt"
		wg.Go(func() {
			handle, oErr := Open(ctx, f2Dir)
			if oErr != nil {
				t.Errorf("Open: %v", oErr)
				return
			}
			defer func() { _ = handle.Close() }()
			root, rErr := handle.RevisionRoot(ctx, 3)
			if rErr != nil {
				t.Errorf("RevisionRoot: %v", rErr)
				return
			}
			if orig, nErr := root.NodeOrigin(ctx, targetPath); nErr != nil || orig != 1 {
				t.Errorf("concurrent NodeOrigin(%s) = (%d, %v), want (1, nil)", targetPath, orig, nErr)
			}
		})
	}
	wg.Wait()

	mergedRaw, err := repoOSRoot.ReadFile(filepath.Join("db", "node-origins", "1"))
	if err != nil {
		t.Fatal(err)
	}
	mergedMap, err := hashfile.Read(bytes.NewReader(mergedRaw))
	if err != nil {
		t.Fatal(err)
	}
	for idx := 34; idx <= 39; idx++ {
		nr, nErr := f2R3.(*Root).NodeRevisionAt(ctx, "/f-"+strconv.Itoa(idx)+".txt")
		if nErr != nil {
			t.Fatal(nErr)
		}
		canon, shard, _ := legacyNodeOriginShard(nr.ID.Node)
		if shard == "1" && len(mergedMap[canon]) == 0 {
			t.Fatalf("concurrent shard '1' write lost entry %q (got keys %v)", canon, mergedMap)
		}
	}

	// 3. Legacy lineage with > 1,024 copy hops (1,030 sequential copies on a cold
	// cache) succeeds without false cyclic-copy rejection because revisions strictly decrease.
	chainDir := filepath.Join(t.TempDir(), "copy-chain")
	chainFS, err := Create(ctx, chainDir, CreateOptions{Format: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, chainFS) })

	const copyHops = 1030
	ctx0, err := chainFS.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	cr0, err := ctx0.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = cr0.MakeFile(ctx, "/hop-0"); err != nil {
		t.Fatal(err)
	}
	if _, err = ctx0.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	for hop := 1; hop <= copyHops; hop++ {
		tx, bErr := chainFS.BeginTxn(ctx, svn.Revnum(hop))
		if bErr != nil {
			t.Fatal(bErr)
		}
		tr, rErr := tx.Root(ctx)
		if rErr != nil {
			t.Fatal(rErr)
		}
		prev := "/hop-" + strconv.Itoa(hop-1)
		next := "/hop-" + strconv.Itoa(hop)
		if err = tr.Copy(ctx, svn.Revnum(hop), prev, next); err != nil {
			t.Fatal(err)
		}
		if err = tr.Delete(ctx, prev); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Commit(ctx, nil, false); err != nil {
			t.Fatal(err)
		}
	}
	coldChainFS, err := Open(ctx, chainDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, coldChainFS) })
	chainHead, err := coldChainFS.RevisionRoot(ctx, copyHops+1)
	if err != nil {
		t.Fatal(err)
	}
	chainOrigin, err := chainHead.NodeOrigin(ctx, "/hop-"+strconv.Itoa(copyHops))
	if err != nil || chainOrigin != 1 {
		t.Fatalf("NodeOrigin(%d copy hops) = (%d, %v), want (1, nil)", copyHops, chainOrigin, err)
	}

	// 4. Cold-cache stepOriginCopySource resolves CopyFromRev/CopyFromPath directly
	// from copyRoot.nodeAt(copyPath) in O(depth) WITHOUT reading the copy revision's
	// changed-paths block (verified by corrupting r2's changed-paths payload while
	// keeping r2's noderevs and physical trailer intact).
	noChangesDir := filepath.Join(t.TempDir(), "no-changes-scan")
	ncFS, err := Create(ctx, noChangesDir, CreateOptions{Format: 2})
	if err != nil {
		t.Fatal(err)
	}
	txA, err := ncFS.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	rATx, err := txA.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = rATx.MakeFile(ctx, "/orig.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err = txA.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	txB, err := ncFS.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	rBTx, err := txB.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = rBTx.Copy(ctx, 1, "/orig.txt", "/copy.txt"); err != nil {
		t.Fatal(err)
	}
	if err = rBTx.MakeFile(ctx, "/unrelated.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err = txB.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	testutil.Close(t, ncFS)

	// Corrupt the changed-paths section in db/revs/2 (at changesOffset) while
	// preserving all noderevs and the final "<root-offset> <changes-offset>\n" line.
	rev2Rel := filepath.Join("db", "revs", "2")
	ncOSRoot, err := os.OpenRoot(noChangesDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ncOSRoot.Close() })
	rev2Bytes, err := ncOSRoot.ReadFile(rev2Rel)
	if err != nil {
		t.Fatal(err)
	}
	trimmedRev2 := bytes.TrimSuffix(rev2Bytes, []byte("\n"))
	trailerIdx := bytes.LastIndexByte(trimmedRev2, '\n') + 1
	_, chOffBytes, _ := bytes.Cut(trimmedRev2[trailerIdx:], []byte(" "))
	chOff, okOff := parseNonNegInt64(chOffBytes)
	if !okOff || chOff <= 0 || int(chOff)+5 >= trailerIdx {
		t.Fatalf("unexpected r2 trailer %q", trimmedRev2[trailerIdx:])
	}
	copy(rev2Bytes[chOff:int(chOff)+5], "\x00BAD!")
	if err = ncOSRoot.Chmod(rev2Rel, 0o600); err != nil {
		t.Fatal(err)
	}
	if err = ncOSRoot.WriteFile(rev2Rel, rev2Bytes, 0o444); err != nil {
		t.Fatal(err)
	}

	coldNC, err := Open(ctx, noChangesDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, coldNC) })
	ncR2, err := coldNC.RevisionRoot(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	// Confirm reading changed-paths on r2 WOULD fail with ErrFSCorrupt...
	if _, pErr := ncR2.PathsChanged(ctx); !errors.Is(pErr, svn.ErrFSCorrupt) {
		t.Fatalf("expected corrupted r2 PathsChanged to fail with ErrFSCorrupt, got %v", pErr)
	}
	// ...yet cold-cache NodeOrigin(/copy.txt) and NodeHistory(/copy.txt, true)
	// succeed in O(depth) via copyNode.CopyFromRev/CopyFromPath without reading changes!
	ncOrigin, err := ncR2.NodeOrigin(ctx, "/copy.txt")
	if err != nil || ncOrigin != 1 {
		t.Fatalf("cold NodeOrigin(/copy.txt) with corrupted r2 changes = (%d, %v), want (1, nil)", ncOrigin, err)
	}
	ncHist, err := ncR2.NodeHistory(ctx, "/copy.txt", true)
	if err != nil || len(ncHist) != 2 || ncHist[1].Path != "/orig.txt" {
		t.Fatalf("NodeHistory(/copy.txt, true) with corrupted r2 changes = (%v, %v)", ncHist, err)
	}

	// 5. Self-referencing copyfrom header ("copyfrom: 2 /orig.txt" on /copy.txt@2,
	// same byte length as "copyfrom: 1 /orig.txt") is rejected with ErrFSCorrupt
	// by BOTH NodeHistory(..., true) and cold NodeOrigin without recursing infinitely.
	testutil.Close(t, coldNC)
	selfCopyBytes := bytes.Replace(rev2Bytes, []byte("copyfrom: 1 /orig.txt\n"), []byte("copyfrom: 2 /orig.txt\n"), 1)
	if bytes.Equal(selfCopyBytes, rev2Bytes) {
		t.Fatal("expected to patch copyfrom: 1 /orig.txt in r2 noderev")
	}
	if err = ncOSRoot.Chmod(rev2Rel, 0o600); err != nil {
		t.Fatal(err)
	}
	if err = ncOSRoot.WriteFile(rev2Rel, selfCopyBytes, 0o444); err != nil {
		t.Fatal(err)
	}
	if err = os.RemoveAll(filepath.Join(noChangesDir, "db", "node-origins")); err != nil {
		t.Fatal(err)
	}
	selfCopyFS, err := Open(ctx, noChangesDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, selfCopyFS) })
	scR2, err := selfCopyFS.RevisionRoot(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, hErr := scR2.NodeHistory(ctx, "/copy.txt", true); !errors.Is(hErr, svn.ErrFSCorrupt) || !strings.Contains(hErr.Error(), "invalid copy source") {
		t.Fatalf("NodeHistory(self-referencing copyfrom) = %v, want ErrFSCorrupt('invalid copy source')", hErr)
	}
	if _, oErr := scR2.NodeOrigin(ctx, "/copy.txt"); !errors.Is(oErr, svn.ErrFSCorrupt) || !strings.Contains(oErr.Error(), "invalid copy source") {
		t.Fatalf("NodeOrigin(self-referencing copyfrom) = %v, want ErrFSCorrupt('invalid copy source')", oErr)
	}
}
