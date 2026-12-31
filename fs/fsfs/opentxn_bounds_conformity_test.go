package fsfs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

// TestOpenTxnApacheEmptyDirConformity verifies that OpenTxn resumes a
// transaction containing newly created empty directories written in Apache
// Subversion 1.15.0 libsvn_fs_fs/dag.c:make_entry format (pred == nil,
// data_rep == NULL, no .children file yet) and supports DirEntries, child
// additions, and Commit cleanly.
func TestOpenTxnApacheEmptyDirConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	root, err := tx.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = root.MakeDir(ctx, "/populated"); err != nil {
		t.Fatal(err)
	}
	if err = root.MakeDir(ctx, "/apache-empty"); err != nil {
		t.Fatal(err)
	}

	// Rewrite both new-dir noderevs into Apache dag.c:make_entry on-disk form:
	// omit "text: -1" and remove their .children files.
	rawTx := tx.(*Transaction)
	withOpenRoot(t, rawTx.directory(), func(txnDir *os.Root) {
		for _, id := range []string{"_0", "_1"} {
			nodeName := "node." + id + ".0"
			data, readErr := txnDir.ReadFile(nodeName)
			if readErr != nil {
				t.Fatal(readErr)
			}
			stripped := strings.ReplaceAll(string(data), "text: -1\n", "")
			if writeErr := txnDir.WriteFile(nodeName, []byte(stripped), 0o600); writeErr != nil {
				t.Fatal(writeErr)
			}
			if rmErr := txnDir.Remove(nodeName + ".children"); rmErr != nil {
				t.Fatal(rmErr)
			}
		}
	})

	resumed, err := fsys.OpenTxn(ctx, tx.Name())
	if err != nil {
		t.Fatalf("OpenTxn(Apache empty dirs) = %v", err)
	}
	resumedRoot, err := resumed.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := resumedRoot.DirEntries(ctx, "/apache-empty")
	if err != nil || len(entries) != 0 {
		t.Fatalf("DirEntries(/apache-empty) = (%v, %v), want empty", entries, err)
	}
	// Adding a child to /populated materializes .children, while /apache-empty stays empty.
	if err = resumedRoot.MakeFile(ctx, "/populated/hello.txt"); err != nil {
		t.Fatalf("MakeFile under Apache-style empty dir: %v", err)
	}
	if err = resumedRoot.ApplyText(ctx, "/populated/hello.txt", strings.NewReader("hi\n")); err != nil {
		t.Fatal(err)
	}
	rev, err := resumed.Commit(ctx, nil, false)
	if err != nil || rev != 1 {
		t.Fatalf("Commit(resumed Apache empty dirs) = (%d, %v), want (1, nil)", rev, err)
	}
	if err = fsys.Verify(ctx, 0, 1); err != nil {
		t.Fatalf("Verify(0..1) = %v", err)
	}
	if svnadmin, lookErr := exec.LookPath("svnadmin"); lookErr == nil {
		if out, cmdErr := exec.CommandContext(ctx, svnadmin, "verify", repoDir).CombinedOutput(); cmdErr != nil { //nolint:gosec // test temp dir
			t.Fatalf("svnadmin verify: %v\n%s", cmdErr, out)
		}
	}
}

func TestOpenTxnMutableNoderevRepInvariantsConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// Seed r1 with /dir/existing.txt (non-empty text + node property) and /other.txt.
	seedTxn, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	seedRoot, err := seedTxn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = seedRoot.MakeDir(ctx, "/dir"); err != nil {
		t.Fatal(err)
	}
	if err = seedRoot.ChangeNodeProp(ctx, "/dir", "svn:ignore", []byte("*.tmp\n")); err != nil {
		t.Fatal(err)
	}
	if err = seedRoot.MakeFile(ctx, "/dir/existing.txt"); err != nil {
		t.Fatal(err)
	}
	if err = seedRoot.ApplyText(ctx, "/dir/existing.txt", strings.NewReader("committed-v1\n")); err != nil {
		t.Fatal(err)
	}
	if err = seedRoot.ChangeNodeProp(ctx, "/dir/existing.txt", "k", []byte("v1")); err != nil {
		t.Fatal(err)
	}
	if err = seedRoot.MakeFile(ctx, "/other.txt"); err != nil {
		t.Fatal(err)
	}
	if err = seedRoot.ApplyText(ctx, "/other.txt", strings.NewReader("different-rep-content\n")); err != nil {
		t.Fatal(err)
	}
	if _, err = seedTxn.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	r1RootIface, err := fsys.RevisionRoot(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	r1Root := r1RootIface.(*Root)
	dirNR, err := r1Root.NodeRevisionAt(ctx, "/dir")
	if err != nil {
		t.Fatal(err)
	}
	otherNR, err := r1Root.NodeRevisionAt(ctx, "/other.txt")
	if err != nil {
		t.Fatal(err)
	}

	verifyCorruptClonedDirAndFileReps(t, fsys, &dirNR, &otherNR)
	verifyCorruptNewNodeCommittedReps(t, fsys, &dirNR)
}

func formatCommittedRepLine(rep *Representation) string {
	var b strings.Builder
	b.Grow(96)
	fmt.Fprintf(&b, "%d %d %d %d %s", rep.Revision, rep.Item, rep.Length, rep.ExpandedSize, rep.MD5)
	if rep.SHA1 != "" || rep.Uniquifier != "" {
		sha := rep.SHA1
		if sha == "" {
			sha = "-"
		}
		uniq := rep.Uniquifier
		if uniq == "" {
			uniq = "-"
		}
		fmt.Fprintf(&b, " %s %s", sha, uniq)
	}
	return b.String()
}

func verifyCorruptClonedDirAndFileReps(t *testing.T, fsys *FS, dirNR, otherNR *NodeRevision) {
	t.Helper()
	ctx := t.Context()

	tx, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	root, err := tx.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Clone /dir and /dir/existing.txt without modifying their text/props directly
	// by adding a sibling under /dir and copying/touching existing.txt.
	if err = root.MakeFile(ctx, "/dir/new.txt"); err != nil {
		t.Fatal(err)
	}
	if err = root.ChangeNodeProp(ctx, "/dir/existing.txt", "k2", []byte("v2")); err != nil {
		t.Fatal(err)
	}
	rawTx := tx.(*Transaction)
	txnDir, err := os.OpenRoot(rawTx.directory())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = txnDir.Close() }()
	dirNodeName := "node." + dirNR.ID.Node + "." + dirNR.ID.Copy
	origDirBytes, err := txnDir.ReadFile(dirNodeName)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Cloned non-empty directory with text: omitted must fail with ErrFSCorrupt.
	noTextDir := strings.ReplaceAll(string(origDirBytes), "text: -1\n", "")
	if err = txnDir.WriteFile(dirNodeName, []byte(noTextDir), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = fsys.OpenTxn(ctx, tx.Name()); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("OpenTxn(cloned non-empty dir missing text:) = %v, want ErrFSCorrupt", err)
	}

	// 2. Cloned directory with committed text: differing from pred.Text must fail with ErrFSCorrupt.
	forgedTextDir := strings.ReplaceAll(string(origDirBytes), "text: -1\n", "text: "+formatCommittedRepLine(otherNR.Text)+"\n")
	if err = txnDir.WriteFile(dirNodeName, []byte(forgedTextDir), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = fsys.OpenTxn(ctx, tx.Name()); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("OpenTxn(cloned dir forged committed text:) = %v, want ErrFSCorrupt", err)
	}

	// 3. Cloned directory with props: stripped despite pred.Properties != nil must fail with ErrFSCorrupt.
	var strippedPropsLines []string
	for line := range strings.SplitSeq(string(origDirBytes), "\n") {
		if strings.HasPrefix(line, "props: ") {
			continue
		}
		strippedPropsLines = append(strippedPropsLines, line)
	}
	if err = txnDir.WriteFile(dirNodeName, []byte(strings.Join(strippedPropsLines, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = fsys.OpenTxn(ctx, tx.Name()); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("OpenTxn(cloned dir missing props:) = %v, want ErrFSCorrupt", err)
	}
	if err = txnDir.WriteFile(dirNodeName, origDirBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// 4. Cloned non-empty file with text: stripped must fail with ErrFSCorrupt.
	existingNRName := "node." + findChildMutableFile(t, rawTx.directory(), "/dir/existing.txt")
	origFileBytes, err := txnDir.ReadFile(existingNRName)
	if err != nil {
		t.Fatal(err)
	}
	var noTextFileLines []string
	for line := range strings.SplitSeq(string(origFileBytes), "\n") {
		if strings.HasPrefix(line, "text: ") {
			continue
		}
		noTextFileLines = append(noTextFileLines, line)
	}
	if err = txnDir.WriteFile(existingNRName, []byte(strings.Join(noTextFileLines, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = fsys.OpenTxn(ctx, tx.Name()); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("OpenTxn(cloned non-empty file missing text:) = %v, want ErrFSCorrupt", err)
	}
	if err = txnDir.WriteFile(existingNRName, origFileBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = fsys.OpenTxn(ctx, tx.Name()); err != nil {
		t.Fatalf("OpenTxn(restored valid txn) = %v", err)
	}
}

func findChildMutableFile(t *testing.T, txnDir, cpath string) string {
	t.Helper()
	entries, err := os.ReadDir(txnDir)
	if err != nil {
		t.Fatal(err)
	}
	needle := "cpath: " + cpath + "\n"
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "node.") || strings.HasSuffix(name, ".children") || strings.HasSuffix(name, ".props") {
			continue
		}
		raw, rErr := os.ReadFile(filepath.Join(txnDir, name)) //nolint:gosec // test temp dir
		if rErr == nil && strings.Contains(string(raw), needle) {
			return strings.TrimPrefix(name, "node.")
		}
	}
	t.Fatalf("mutable node for %s not found in %s", cpath, txnDir)
	return ""
}

func verifyCorruptNewNodeCommittedReps(t *testing.T, fsys *FS, dirNR *NodeRevision) {
	t.Helper()
	ctx := t.Context()

	tx, err := fsys.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	root, err := tx.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = root.MakeDir(ctx, "/fresh-dir"); err != nil {
		t.Fatal(err)
	}
	rawTx := tx.(*Transaction)
	txnDir, err := os.OpenRoot(rawTx.directory())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = txnDir.Close() }()
	origFresh, err := txnDir.ReadFile("node._0.0")
	if err != nil {
		t.Fatal(err)
	}

	// Brand-new directory with committed text: rep must fail with ErrFSCorrupt.
	badText := strings.ReplaceAll(string(origFresh), "text: -1\n", "text: "+formatCommittedRepLine(dirNR.Text)+"\n")
	if err = txnDir.WriteFile("node._0.0", []byte(badText), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = fsys.OpenTxn(ctx, tx.Name()); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("OpenTxn(new dir with committed text:) = %v, want ErrFSCorrupt", err)
	}

	// Brand-new directory with committed props: rep must fail with ErrFSCorrupt.
	badProps := strings.TrimSuffix(string(origFresh), "\n") + "props: " + formatCommittedRepLine(dirNR.Properties) + "\n\n"
	if err = txnDir.WriteFile("node._0.0", []byte(badProps), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = fsys.OpenTxn(ctx, tx.Name()); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("OpenTxn(new dir with committed props:) = %v, want ErrFSCorrupt", err)
	}
}

// TestOpenTxnProtorevEntryAndFramingBoundsConformity verifies that restoreFileText
// bounds mutable file representations to their own p2lEntry [offset, offset+size)
// span on logical-addressed repositories (rather than the total protorev length)
// and enforces minimum header+ENDREP framing bytes across both addressing modes.
func TestOpenTxnProtorevEntryAndFramingBoundsConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Format 8 (logical addressing): two files in protorev so entry[0] is
	// strictly smaller than protoSize. Inflating f1's rep.Length past entry[0].size
	// while keeping it <= protoSize - offset must fail OpenTxn with ErrFSCorrupt.
	logDir := filepath.Join(t.TempDir(), "log-repo")
	logFS, err := Create(ctx, logDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, logFS) })

	logTx, err := logFS.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	logRoot, err := logTx.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct{ p, body string }{
		{"/f1.txt", "alpha-payload\n"},
		{"/f2.txt", strings.Repeat("beta-trailing-container-bytes\n", 4)},
	} {
		if err = logRoot.MakeFile(ctx, item.p); err != nil {
			t.Fatal(err)
		}
		if err = logRoot.ApplyText(ctx, item.p, strings.NewReader(item.body)); err != nil {
			t.Fatal(err)
		}
	}
	rawLogTx := logTx.(*Transaction)
	logTxnDir, err := os.OpenRoot(rawLogTx.directory())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = logTxnDir.Close() }()
	f1NodeName := "node." + findChildMutableFile(t, rawLogTx.directory(), "/f1.txt")
	origF1, err := logTxnDir.ReadFile(f1NodeName)
	if err != nil {
		t.Fatal(err)
	}
	// Overrun entry[0] by 1 byte into entry[1] while staying well below protoSize.
	entry0 := rawLogTx.entries[0]
	overrunLen := entry0.size - minProtorevRepFraming + 1
	corruptF1 := replaceNodeTextLength(t, string(origF1), overrunLen)
	if err = logTxnDir.WriteFile(f1NodeName, []byte(corruptF1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = logFS.OpenTxn(ctx, logTx.Name()); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("OpenTxn(logical p2lEntry overrun len=%d, protoSize=%d) = %v, want ErrFSCorrupt",
			overrunLen, rawLogTx.protoSize, err)
	}
	if err = logTxnDir.WriteFile(f1NodeName, origF1, 0o600); err != nil {
		t.Fatal(err)
	}
	resumedLog, err := logFS.OpenTxn(ctx, logTx.Name())
	if err != nil {
		t.Fatalf("OpenTxn(restored logical txn) = %v", err)
	}
	// Verify textReps candidate end equals entry0.offset + entry0.size, not protoSize.
	rawResumedLog := resumedLog.(*Transaction)
	for _, cand := range rawResumedLog.textReps {
		if cand.offset == entry0.offset && cand.end != entry0.offset+entry0.size {
			t.Fatalf("textReps[f1].end = %d, want %d", cand.end, entry0.offset+entry0.size)
		}
	}

	// 2. Format 6 (physical addressing): inflating rep.Length to protoSize - offset
	// (leaving 0 bytes for header + ENDREP framing) must fail OpenTxn with ErrFSCorrupt.
	physDir := filepath.Join(t.TempDir(), "phys-repo")
	physFS, err := Create(ctx, physDir, CreateOptions{Format: 6})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, physFS) })

	physTx, err := physFS.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	physRoot, err := physTx.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = physRoot.MakeFile(ctx, "/p.txt"); err != nil {
		t.Fatal(err)
	}
	if err = physRoot.ApplyText(ctx, "/p.txt", strings.NewReader("phys-payload\n")); err != nil {
		t.Fatal(err)
	}
	rawPhysTx := physTx.(*Transaction)
	physTxnDir, err := os.OpenRoot(rawPhysTx.directory())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = physTxnDir.Close() }()
	pNodeName := "node." + findChildMutableFile(t, rawPhysTx.directory(), "/p.txt")
	origP, err := physTxnDir.ReadFile(pNodeName)
	if err != nil {
		t.Fatal(err)
	}
	noFramingLen := rawPhysTx.protoSize - minProtorevRepFraming + 1
	if err = physTxnDir.WriteFile(pNodeName, []byte(replaceNodeTextLength(t, string(origP), noFramingLen)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = physFS.OpenTxn(ctx, physTx.Name()); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("OpenTxn(physical framing overrun len=%d, protoSize=%d) = %v, want ErrFSCorrupt",
			noFramingLen, rawPhysTx.protoSize, err)
	}

	// 3. restoreChildren checks ctx.Err() across directory entries.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	state := &txnRestoreState{seen: make(map[ID]bool)}
	if err = rawLogTx.restoreChildren(canceledCtx, rawLogTx.root.node, state, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("restoreChildren(canceled) = %v, want context.Canceled", err)
	}

	verifyBasedDeltaAndPaddedPlainHeaderBounds(t)
}

func withOpenRoot(t *testing.T, dir string, fn func(*os.Root)) {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if closeErr := root.Close(); closeErr != nil {
			t.Fatal(closeErr)
		}
	}()
	fn(root)
}

func verifyBasedDeltaAndPaddedPlainHeaderBounds(t *testing.T) {
	t.Helper()
	ctx := t.Context()

	// A. Based DELTA header ("DELTA 1 <item> <len>\n", > 6 bytes) on logical addressing:
	// inflating rep.Length by 1 byte stays <= entry.size - 13 (so a fixed 13-byte
	// check would miss it), yet actualHeaderLen + rep.Length + 7 > entry.size must
	// fail OpenTxn with ErrFSCorrupt.
	deltaDir := filepath.Join(t.TempDir(), "based-delta-repo")
	deltaFS, err := Create(ctx, deltaDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, deltaFS) })

	tx1, err := deltaFS.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	r1, err := tx1.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	baseBody := strings.Repeat("deltifiable-committed-base-line\n", 8)
	if err = r1.MakeFile(ctx, "/based.txt"); err != nil {
		t.Fatal(err)
	}
	if err = r1.ApplyText(ctx, "/based.txt", strings.NewReader(baseBody)); err != nil {
		t.Fatal(err)
	}
	if _, err = tx1.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	tx2, err := deltaFS.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := tx2.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r2.ApplyText(ctx, "/based.txt", strings.NewReader(baseBody+"delta-edit\n")); err != nil {
		t.Fatal(err)
	}
	if err = r2.MakeFile(ctx, "/trailing.txt"); err != nil {
		t.Fatal(err)
	}
	if err = r2.ApplyText(ctx, "/trailing.txt", strings.NewReader(strings.Repeat("trailing\n", 6))); err != nil {
		t.Fatal(err)
	}
	rawTx2 := tx2.(*Transaction)
	basedNodeName := "node." + findChildMutableFile(t, rawTx2.directory(), "/based.txt")
	withOpenRoot(t, rawTx2.directory(), func(txnDir *os.Root) {
		origBased, rErr := txnDir.ReadFile(basedNodeName)
		if rErr != nil {
			t.Fatal(rErr)
		}
		origLen := extractNodeTextLength(t, string(origBased))
		// +1 byte still satisfies origLen+1 <= entry.size - 13 because "DELTA 1 ..." > 6 bytes!
		if wErr := txnDir.WriteFile(basedNodeName, []byte(replaceNodeTextLength(t, string(origBased), origLen+1)), 0o600); wErr != nil {
			t.Fatal(wErr)
		}
	})
	if _, err = deltaFS.OpenTxn(ctx, tx2.Name()); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("OpenTxn(based DELTA +1 byte length overrun) = %v, want ErrFSCorrupt", err)
	}

	// B. Padded PLAIN header ("PLAIN      \n", 12 bytes) on physical addressing:
	// rep.Length = protoSize - 14 satisfies rep.Length <= protoSize - 13, yet
	// 12 + rep.Length + 7 > protoSize must fail OpenTxn with ErrFSCorrupt.
	padDir := filepath.Join(t.TempDir(), "padded-plain-repo")
	padFS, err := Create(ctx, padDir, CreateOptions{Format: 6})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, padFS) })

	padTx, err := padFS.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	padRoot, err := padTx.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = padRoot.MakeFile(ctx, "/pad.txt"); err != nil {
		t.Fatal(err)
	}
	if err = padRoot.ApplyText(ctx, "/pad.txt", strings.NewReader("0123456789abcdef\n")); err != nil {
		t.Fatal(err)
	}
	rawPadTx := padTx.(*Transaction)
	paddedContainer := []byte("PLAIN      \n0123456789abcdef\nENDREP\n")
	if err = os.WriteFile(rawPadTx.protorevPath(), paddedContainer, 0o600); err != nil {
		t.Fatal(err)
	}
	padNodeName := "node." + findChildMutableFile(t, rawPadTx.directory(), "/pad.txt")
	// Set rep.Length = len(paddedContainer) - 14 (<= protoSize - 13, but > protoSize - 12 - 7).
	sneakyLen := int64(len(paddedContainer)) - 14
	withOpenRoot(t, rawPadTx.directory(), func(txnDir *os.Root) {
		origPad, rErr := txnDir.ReadFile(padNodeName)
		if rErr != nil {
			t.Fatal(rErr)
		}
		if wErr := txnDir.WriteFile(padNodeName, []byte(replaceNodeTextLength(t, string(origPad), sneakyLen)), 0o600); wErr != nil {
			t.Fatal(wErr)
		}
	})
	if _, err = padFS.OpenTxn(ctx, padTx.Name()); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("OpenTxn(padded PLAIN framing overrun len=%d, protoSize=%d) = %v, want ErrFSCorrupt",
			sneakyLen, len(paddedContainer), err)
	}

	// C. Concurrent OpenTxn calls across transactions with protorev headers must
	// not race on pooled repBufReaders buffers.
	var txnNames [8]string
	for i := range txnNames {
		cTx, bErr := deltaFS.BeginTxn(ctx, 1)
		if bErr != nil {
			t.Fatal(bErr)
		}
		cRoot, rErr := cTx.Root(ctx)
		if rErr != nil {
			t.Fatal(rErr)
		}
		if aErr := cRoot.ApplyText(ctx, "/based.txt", strings.NewReader(baseBody+strconv.Itoa(i)+"\n")); aErr != nil {
			t.Fatal(aErr)
		}
		txnNames[i] = cTx.Name()
	}
	var wg sync.WaitGroup
	for _, name := range txnNames {
		wg.Go(func() {
			for range 4 {
				if _, oErr := deltaFS.OpenTxn(ctx, name); oErr != nil {
					t.Errorf("concurrent OpenTxn(%s) = %v", name, oErr)
					return
				}
			}
		})
	}
	wg.Wait()
}

func extractNodeTextLength(t *testing.T, record string) int64 {
	t.Helper()
	for line := range strings.SplitSeq(record, "\n") {
		if after, ok := strings.CutPrefix(line, "text: "); ok {
			fields := strings.Fields(after)
			if len(fields) < 5 {
				t.Fatalf("unexpected text line: %q", line)
			}
			n, err := strconv.ParseInt(fields[2], 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			return n
		}
	}
	t.Fatalf("missing text: header in:\n%s", record)
	return 0
}

func replaceNodeTextLength(t *testing.T, record string, newLength int64) string {
	t.Helper()
	var lines []string
	replaced := false
	for line := range strings.SplitSeq(record, "\n") {
		if after, ok := strings.CutPrefix(line, "text: "); ok {
			fields := strings.Fields(after)
			if len(fields) < 5 {
				t.Fatalf("unexpected text line: %q", line)
			}
			fields[2] = strconv.FormatInt(newLength, 10)
			lines = append(lines, "text: "+strings.Join(fields, " "))
			replaced = true
			continue
		}
		lines = append(lines, line)
	}
	if !replaced {
		t.Fatalf("missing text: header in:\n%s", record)
	}
	return strings.Join(lines, "\n")
}
