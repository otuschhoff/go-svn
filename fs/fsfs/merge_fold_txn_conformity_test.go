package fsfs

import (
	"context"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestMergeApacheFileAndDirStructureConflictConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "repo")
	f, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, f) })

	// Seed r1 with /f.txt and /dir/existing.txt.
	seed, err := f.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	sr, err := seed.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = sr.MakeFile(ctx, "/f.txt"); err != nil {
		t.Fatal(err)
	}
	if err = sr.ApplyText(ctx, "/f.txt", strings.NewReader("v1\n")); err != nil {
		t.Fatal(err)
	}
	if err = sr.MakeDir(ctx, "/dir"); err != nil {
		t.Fatal(err)
	}
	if err = sr.MakeFile(ctx, "/dir/existing.txt"); err != nil {
		t.Fatal(err)
	}
	if err = sr.ApplyText(ctx, "/dir/existing.txt", strings.NewReader("e1\n")); err != nil {
		t.Fatal(err)
	}
	if _, err = seed.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	// 1a. Orthogonal file text + property edits merge cleanly, while concurrent
	// file replacement vs property edit conflicts at '/f.txt'.
	localPropTxn, err := f.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	localPropRoot, err := localPropTxn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = localPropRoot.ChangeNodeProp(ctx, "/f.txt", "my:prop", []byte("val")); err != nil {
		t.Fatal(err)
	}

	upTextTxn, err := f.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	upTextRoot, err := upTextTxn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = upTextRoot.ApplyText(ctx, "/f.txt", strings.NewReader("v2\n")); err != nil {
		t.Fatal(err)
	}
	if _, err = upTextTxn.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	rev3, err := localPropTxn.Commit(ctx, nil, false)
	if err != nil || rev3 != 3 {
		t.Fatalf("orthogonal file prop + text Commit = (%d, %v), want (3, nil)", rev3, err)
	}

	// 1b. Concurrent file replacement (Delete+MakeFile) vs upstream modification conflicts at '/f.txt'.
	localReplaceTxn, err := f.BeginTxn(ctx, 3)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = localReplaceTxn.Abort(ctx) }()
	localReplaceRoot, err := localReplaceTxn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = localReplaceRoot.Delete(ctx, "/f.txt"); err != nil {
		t.Fatal(err)
	}
	if err = localReplaceRoot.MakeFile(ctx, "/f.txt"); err != nil {
		t.Fatal(err)
	}

	upPropTxn, err := f.BeginTxn(ctx, 3)
	if err != nil {
		t.Fatal(err)
	}
	upPropRoot, err := upPropTxn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = upPropRoot.ChangeNodeProp(ctx, "/f.txt", "up:prop", []byte("1")); err != nil {
		t.Fatal(err)
	}
	if _, err = upPropTxn.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	if _, err = localReplaceTxn.Commit(ctx, nil, false); !errors.Is(err, svn.ErrFSConflict) || !strings.Contains(err.Error(), "'/f.txt'") {
		t.Fatalf("concurrent file replace vs prop Commit = %v, want ErrFSConflict at '/f.txt'", err)
	}

	// 2a. Directory propchange vs upstream in-place child content edit SUCCEEDS
	// (Apache compare_dir_structure == FALSE because /dir/existing.txt keeps its node+copy ID).
	dirPropOKTxn, err := f.BeginTxn(ctx, 4)
	if err != nil {
		t.Fatal(err)
	}
	dirPropOKRoot, err := dirPropOKTxn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = dirPropOKRoot.ChangeNodeProp(ctx, "/dir", "dir:ok", []byte("yes")); err != nil {
		t.Fatal(err)
	}

	upChildModTxn, err := f.BeginTxn(ctx, 4)
	if err != nil {
		t.Fatal(err)
	}
	upChildModRoot, err := upChildModTxn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = upChildModRoot.ApplyText(ctx, "/dir/existing.txt", strings.NewReader("e2\n")); err != nil {
		t.Fatal(err)
	}
	if _, err = upChildModTxn.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	rev6, err := dirPropOKTxn.Commit(ctx, nil, false)
	if err != nil || rev6 != 6 {
		t.Fatalf("dir propchange + upstream child content edit = (%d, %v), want (6, nil)", rev6, err)
	}

	// 2b. Directory propchange vs upstream child addition CONFLICTS at '/dir' (Issues #418, #2751).
	dirPropBadTxn, err := f.BeginTxn(ctx, 6)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dirPropBadTxn.Abort(ctx) }()
	dirPropBadRoot, err := dirPropBadTxn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = dirPropBadRoot.ChangeNodeProp(ctx, "/dir", "dir:bad", []byte("no")); err != nil {
		t.Fatal(err)
	}

	upChildAddTxn, err := f.BeginTxn(ctx, 6)
	if err != nil {
		t.Fatal(err)
	}
	upChildAddRoot, err := upChildAddTxn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = upChildAddRoot.MakeFile(ctx, "/dir/added.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err = upChildAddTxn.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	if _, err = dirPropBadTxn.Commit(ctx, nil, false); !errors.Is(err, svn.ErrFSConflict) || !strings.Contains(err.Error(), "'/dir'") {
		t.Fatalf("dir propchange vs upstream child add Commit = %v, want ErrFSConflict at '/dir'", err)
	}

	// 2c. Directory propchange when an intermediate revision adds /dir/tmp and
	// a later revision deletes /dir/tmp SUCCEEDS because HEAD's child structure
	// matches the base revision (Apache tree.c:merge compares ancestor vs HEAD).
	dirPropTransientTxn, err := f.BeginTxn(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	dirPropTransientRoot, err := dirPropTransientTxn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = dirPropTransientRoot.ChangeNodeProp(ctx, "/dir", "dir:transient-ok", []byte("1")); err != nil {
		t.Fatal(err)
	}
	addTmpTxn, err := f.BeginTxn(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	addTmpRoot, err := addTmpTxn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = addTmpRoot.MakeFile(ctx, "/dir/tmp.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err = addTmpTxn.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	delTmpTxn, err := f.BeginTxn(ctx, 8)
	if err != nil {
		t.Fatal(err)
	}
	delTmpRoot, err := delTmpTxn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = delTmpRoot.Delete(ctx, "/dir/tmp.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err = delTmpTxn.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	rev10, err := dirPropTransientTxn.Commit(ctx, nil, false)
	if err != nil || rev10 != 10 {
		t.Fatalf("dir propchange after transient add+delete Commit = (%d, %v), want (10, nil)", rev10, err)
	}

	// 2d. Empty transaction opened at r1 rebases cleanly onto HEAD (r10) and commits r11.
	emptyTxn, err := f.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err = emptyTxn.ChangeProperty(ctx, "svn:log", []byte("empty rebase")); err != nil {
		t.Fatal(err)
	}
	rev11, err := emptyTxn.Commit(ctx, nil, false)
	if err != nil || rev11 != 11 {
		t.Fatalf("empty txn rebase Commit = (%d, %v), want (11, nil)", rev11, err)
	}
	r11, err := f.RevisionRoot(ctx, 11)
	if err != nil {
		t.Fatal(err)
	}
	if kind, cErr := r11.CheckPath(ctx, "/dir/added.txt"); cErr != nil || kind != svn.NodeFile {
		t.Fatalf("r11 CheckPath(/dir/added.txt) = (%v, %v), want (NodeFile, nil)", kind, cErr)
	}

	// 2e. Mid-merge cancellation after upstream both deletes an existing child
	// (/dir/added.txt) and adds a new child (/dir/new-up.txt) while local txn
	// adds /dir/local-retry.txt AND modifies a later sibling /zz-sub/leaf.txt
	// leaves the transaction untouched so a retry Commit with a live ctx succeeds.
	setupZTxn, err := f.BeginTxn(ctx, 11)
	if err != nil {
		t.Fatal(err)
	}
	szRoot, err := setupZTxn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = szRoot.MakeDir(ctx, "/zz-sub"); err != nil {
		t.Fatal(err)
	}
	if err = szRoot.MakeFile(ctx, "/zz-sub/leaf.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err = setupZTxn.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	retryTxn, err := f.BeginTxn(ctx, 12)
	if err != nil {
		t.Fatal(err)
	}
	retryRoot, err := retryTxn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = retryRoot.MakeFile(ctx, "/dir/local-retry.txt"); err != nil {
		t.Fatal(err)
	}
	if err = retryRoot.ApplyText(ctx, "/zz-sub/leaf.txt", strings.NewReader("local-z\n")); err != nil {
		t.Fatal(err)
	}

	upDelAddTxn, err := f.BeginTxn(ctx, 12)
	if err != nil {
		t.Fatal(err)
	}
	upDelAddRoot, err := upDelAddTxn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = upDelAddRoot.Delete(ctx, "/dir/added.txt"); err != nil {
		t.Fatal(err)
	}
	if err = upDelAddRoot.MakeFile(ctx, "/dir/new-up.txt"); err != nil {
		t.Fatal(err)
	}
	if err = upDelAddRoot.MakeFile(ctx, "/zz-sub/up-sibling.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err = upDelAddTxn.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	// Simulate mergeTxnNode failing/canceling in /zz-sub AFTER /dir's deletions
	// and additions have already been processed by mergeTxnChildren.
	latest13, err := f.revisionRootChecked(ctx, 13)
	if err != nil {
		t.Fatal(err)
	}
	stepCtx := &nthErrContext{Context: ctx, failAt: 5}
	if mErr := mergeTxnNode(stepCtx, retryTxn.(*Transaction).root.node, latest13, latest13.root, "/", 0); !errors.Is(mErr, context.Canceled) {
		t.Fatalf("canceled mergeTxnNode = %v, want context.Canceled", mErr)
	}
	canceledSubCtx, cancelSub := context.WithCancel(ctx)
	cancelSub()
	if subErr := mergeTxnNode(canceledSubCtx, retryTxn.(*Transaction).root.node.children["zz-sub"], latest13, latest13.root, "/zz-sub", 1); !errors.Is(subErr, context.Canceled) {
		t.Fatalf("canceled subdir mergeTxnNode = %v, want context.Canceled", subErr)
	}

	// Retrying Commit with a live context succeeds without false ErrFSConflict
	// on /dir/added.txt (deleted upstream) or /dir/new-up.txt (added upstream).
	rev14, err := retryTxn.Commit(ctx, nil, false)
	if err != nil || rev14 != 14 {
		t.Fatalf("retry Commit after canceled merge = (%d, %v), want (14, nil)", rev14, err)
	}
	r14, err := f.RevisionRoot(ctx, 14)
	if err != nil {
		t.Fatal(err)
	}
	if kind, cErr := r14.CheckPath(ctx, "/dir/added.txt"); cErr != nil || kind != svn.NodeNone {
		t.Fatalf("r14 /dir/added.txt = (%v, %v), want (NodeNone, nil)", kind, cErr)
	}
	for _, present := range []string{"/dir/new-up.txt", "/dir/local-retry.txt", "/zz-sub/up-sibling.txt"} {
		if kind, cErr := r14.CheckPath(ctx, present); cErr != nil || kind != svn.NodeFile {
			t.Fatalf("r14 %s = (%v, %v), want (NodeFile, nil)", present, kind, cErr)
		}
	}
	if svnadmin, lookErr := exec.LookPath("svnadmin"); lookErr == nil {
		if out, vErr := svnCommand(t, svnadmin, "verify", "-q", repoDir).CombinedOutput(); vErr != nil {
			t.Fatalf("svnadmin verify after merges: %v\n%s", vErr, out)
		}
	}
}

func TestFoldChangeOrderingResetReplaceAndTxnSequenceBounds(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Apache fold_change / process_changes conformity.
	newRoot := func() *TxnRoot {
		return &TxnRoot{transaction: &Transaction{
			changes:   make(map[string]fsapi.PathChange),
			legacyIDs: map[string]string{"/reset-me": "1.0.t0-1"},
		}}
	}

	// Non-add change following delete is rejected as ErrFSCorrupt.
	tr1 := newRoot()
	if err := tr1.recordChange(fsapi.PathChange{Path: "/p", Kind: fsapi.ChangeDelete, NodeKind: svn.NodeFile}); err != nil {
		t.Fatal(err)
	}
	if err := tr1.recordChange(fsapi.PathChange{Path: "/p", Kind: fsapi.ChangeModify, NodeKind: svn.NodeFile, TextModified: true}); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("modify after delete = %v, want ErrFSCorrupt", err)
	}

	// Add on preexisting non-deleted path is rejected as ErrFSCorrupt.
	for _, prior := range []fsapi.ChangeKind{fsapi.ChangeAdd, fsapi.ChangeModify, fsapi.ChangeReplace} {
		tr := newRoot()
		if err := tr.recordChange(fsapi.PathChange{Path: "/p", Kind: prior, NodeKind: svn.NodeFile}); err != nil {
			t.Fatal(err)
		}
		if err := tr.recordChange(fsapi.PathChange{Path: "/p", Kind: fsapi.ChangeAdd, NodeKind: svn.NodeFile}); !errors.Is(err, svn.ErrFSCorrupt) {
			t.Fatalf("add after %s = %v, want ErrFSCorrupt", prior, err)
		}
	}

	// Replacing a directory with a file prunes prior descendant changes, and
	// ChangeReset drops changes, deletions, and legacyIDs.
	tr2 := newRoot()
	for _, ch := range []fsapi.PathChange{
		{Path: "/dir/sub", Kind: fsapi.ChangeModify, NodeKind: svn.NodeFile, TextModified: true},
		{Path: "/dir", Kind: fsapi.ChangeReplace, NodeKind: svn.NodeFile, TextModified: true},
		{Path: "/reset-me", Kind: fsapi.ChangeAdd, NodeKind: svn.NodeFile},
		{Path: "/reset-me", Kind: fsapi.ChangeReset, NodeKind: svn.NodeFile},
	} {
		if err := tr2.recordChange(ch); err != nil {
			t.Fatal(err)
		}
	}
	if _, leaked := tr2.transaction.changes["/dir/sub"]; leaked {
		t.Fatalf("expected ChangeReplace(NodeFile) on /dir to prune /dir/sub: %+v", tr2.transaction.changes)
	}
	if _, exists := tr2.transaction.changes["/reset-me"]; exists {
		t.Fatalf("expected ChangeReset to remove /reset-me: %+v", tr2.transaction.changes)
	}
	if _, exists := tr2.transaction.legacyIDs["/reset-me"]; exists {
		t.Fatalf("expected ChangeReset to remove legacyIDs[/reset-me]: %+v", tr2.transaction.legacyIDs)
	}

	// parseChanges (root == nil) also folds ChangeReset instead of emitting a reset entry.
	parsed, err := parseChanges([]byte("0.0.r1/1 add-file true false /tmp\n\n0.0.r1/1 reset-file false false /tmp\n\n\n"))
	if err != nil || len(parsed) != 0 {
		t.Fatalf("parseChanges(add + reset) = (%v, %v), want empty map", parsed, err)
	}

	// 2. Transaction nextNode/nextCopy sequence overflow guards and OpenTxn checks:
	// both MaxInt64 and MaxInt64-1 are rejected before incrementing so a committed
	// next-ids or mutable copy ID never reaches MaxInt64.
	for _, ceiling := range []int64{math.MaxInt64 - 1, math.MaxInt64} {
		overflowTxn := &Transaction{nextNode: ceiling, nextCopy: ceiling}
		if _, nErr := overflowTxn.nextTempNodeID(); !errors.Is(nErr, svn.ErrFSCorrupt) {
			t.Fatalf("nextTempNodeID(%d) = %v, want ErrFSCorrupt", ceiling, nErr)
		}
		if _, cErr := overflowTxn.nextTempCopyID(); !errors.Is(cErr, svn.ErrFSCorrupt) {
			t.Fatalf("nextTempCopyID(%d) = %v, want ErrFSCorrupt", ceiling, cErr)
		}
	}

	// OpenTxn rejects mutable node with copyfrom but missing pred, and rejects
	// mutable copy IDs at MaxInt64-1 that would push nextCopy to MaxInt64.
	repoDir := filepath.Join(t.TempDir(), "opentxn-repo")
	f, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, f) })

	seed, err := f.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	sr, err := seed.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = sr.MakeDir(ctx, "/src"); err != nil {
		t.Fatal(err)
	}
	if _, err = seed.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	txn, err := f.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = txn.Abort(ctx) }()
	tr, err := txn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = tr.MakeDir(ctx, "/badcopy"); err != nil {
		t.Fatal(err)
	}

	rawTxn := txn.(*Transaction)
	badChildNode := rawTxn.root.node.children["badcopy"]
	badNodePath := rawTxn.nodePath(badChildNode)
	badRecord := "id: " + rawTxn.txnNodeID(badChildNode) + "\ntype: dir\ncount: 0\ntext: -1\ncpath: /badcopy\ncopyfrom: 1 /src\n\n"
	if err = os.WriteFile(badNodePath, []byte(badRecord), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, oErr := f.OpenTxn(ctx, txn.Name()); !errors.Is(oErr, svn.ErrFSCorrupt) {
		t.Fatalf("OpenTxn(copyfrom without pred) = %v, want ErrFSCorrupt", oErr)
	}

	// restoreNodeMetadata rejects _<MaxInt64-1> mutable copy IDs.
	maxMinusOneBase36 := "_" + strconv.FormatInt(math.MaxInt64-1, txnSequenceBase)
	metaErr := rawTxn.restoreNodeMetadata(&txnNode{}, &NodeRevision{
		ID:          ID{Node: "0", Copy: maxMinusOneBase36, Revision: svn.InvalidRevnum},
		Predecessor: &ID{Node: "0", Copy: "0", Revision: 1, Item: 2},
	})
	if !errors.Is(metaErr, svn.ErrFSCorrupt) {
		t.Fatalf("restoreNodeMetadata(copy=%s) = %v, want ErrFSCorrupt", maxMinusOneBase36, metaErr)
	}
}

type nthErrContext struct {
	context.Context //nolint:containedctx // deterministic step-counting cancellation test helper
	calls           int
	failAt          int
}

func (c *nthErrContext) Err() error {
	c.calls++
	if c.calls >= c.failAt {
		return context.Canceled
	}
	return c.Context.Err()
}
