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

	// Verify Apache shard layout: 1-char node ID "1" -> db/node-origins/1,
	// 2-char node ID "13" -> db/node-origins/1 (prefix[:-1]).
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
	rawShard, err := repoOSRoot.ReadFile(filepath.Join("db", "node-origins", shard38))
	if err != nil {
		t.Fatalf("expected persisted db/node-origins/%s: %v", shard38, err)
	}
	parsedShard, err := hashfile.Read(bytes.NewReader(rawShard))
	if err != nil || !strings.HasPrefix(string(parsedShard[canon38]), n38.ID.Node+".") {
		t.Fatalf("unexpected db/node-origins/%s contents: (%v, %v)", shard38, parsedShard, err)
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
}
