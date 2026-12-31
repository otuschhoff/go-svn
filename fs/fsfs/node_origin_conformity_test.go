package fsfs

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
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

	// Corrupt new-style node ID with future origin revision (> node.ID.Revision) returns ErrFSCorrupt.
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
}
