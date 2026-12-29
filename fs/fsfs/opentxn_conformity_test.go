package fsfs

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestTxnTokenValidatorsMatchReferenceRegexes(t *testing.T) {
	t.Parallel()
	refTxnName := regexp.MustCompile(`^[0-9]+-[0-9a-z]+$`)
	refTxnPart := regexp.MustCompile(`^(_[0-9a-z]+|[0-9a-z]+(-[0-9]+)?)$`)

	samples := []string{
		"", "-", "_", "0", "a", "0-0", "123-abc9", "0-A", "A-0", "-0", "0-", "0-0-0",
		"0-0\n", "0-0\x00", "_0", "_az9", "_A", "_0-1", "_", "0-12", "az-99",
		"az-9a", "az-", "-9", "az-1-2", "a\x00b", "0_1",
	}
	for _, s := range samples {
		if got, want := validTxnName(s), refTxnName.MatchString(s); got != want {
			t.Fatalf("validTxnName(%q) = %v, want %v", s, got, want)
		}
		if got, want := validTxnPart(s), refTxnPart.MatchString(s); got != want {
			t.Fatalf("validTxnPart(%q) = %v, want %v", s, got, want)
		}
	}
}

func TestOpenTxnNextIDsPersistenceBoundsChildrenNULAndNilRepGuards(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	// Nil *Representation guards in representationBase and readRepresentation.
	if base, baseErr := fsys.representationBase(ctx, nil); base != nil || baseErr != nil {
		t.Fatalf("representationBase(nil) = (%v, %v), want (nil, nil)", base, baseErr)
	}
	if _, readErr := fsys.readRepresentation(ctx, nil); !errors.Is(readErr, svn.ErrIncorrectParams) {
		t.Fatalf("readRepresentation(nil) = %v, want ErrIncorrectParams", readErr)
	}

	// Create a transaction with both un-appended and incrementally appended
	// .children files, reopen via OpenTxn, and verify persistedNextNode/Copy
	// prevent redundant next-ids rewrites on property-only edits.
	tx, err := fsys.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := tx.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = tr.MakeDir(ctx, "/dir"); err != nil {
		t.Fatal(err)
	}
	if err = tr.MakeFile(ctx, "/dir/a.txt"); err != nil {
		t.Fatal(err)
	}
	if err = tr.MakeFile(ctx, "/dir/b.txt"); err != nil {
		t.Fatal(err)
	}
	if err = tr.Delete(ctx, "/dir/b.txt"); err != nil {
		t.Fatal(err)
	}

	resumed, err := fsys.OpenTxn(ctx, tx.Name())
	if err != nil {
		t.Fatalf("OpenTxn = %v", err)
	}
	rawResumed := resumed.(*Transaction)
	if rawResumed.persistedNextNode != rawResumed.nextNode || rawResumed.persistedNextCopy != rawResumed.nextCopy {
		t.Fatalf("persistedNext* = (%d, %d), want (%d, %d)",
			rawResumed.persistedNextNode, rawResumed.persistedNextCopy, rawResumed.nextNode, rawResumed.nextCopy)
	}
	resumedRoot, err := resumed.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := resumedRoot.DirEntries(ctx, "/dir")
	if err != nil || len(entries) != 1 || entries[0].Name != "a.txt" {
		t.Fatalf("resumed DirEntries(/dir) = (%+v, %v), want [a.txt]", entries, err)
	}

	// Property edit on existing node must not rewrite next-ids when counters are unchanged.
	nextIDsPath := rawResumed.path("next-ids")
	if err = os.Chmod(nextIDsPath, 0o400); err != nil {
		t.Fatal(err)
	}
	if err = resumedRoot.ChangeNodeProp(ctx, "/dir/a.txt", "k", []byte("v")); err != nil {
		_ = os.Chmod(nextIDsPath, 0o600)
		t.Fatalf("ChangeNodeProp needlessly rewrote read-only next-ids: %v", err)
	}
	if err = os.Chmod(nextIDsPath, 0o600); err != nil {
		t.Fatal(err)
	}

	// Corrupt next-ids values (+-prefixed, uppercase, MaxInt64) must fail with ErrFSCorrupt.
	maxBase36 := strconv.FormatInt(math.MaxInt64, 36)
	for _, badNextIDs := range []string{
		"+1 0\n\x00",
		"0 +1\n\x00",
		"1A 0\n\x00",
		maxBase36 + " 0\n\x00",
		"0 " + maxBase36 + "\n\x00",
	} {
		if wErr := os.WriteFile(nextIDsPath, []byte(badNextIDs), 0o600); wErr != nil {
			t.Fatal(wErr)
		}
		if _, oErr := fsys.OpenTxn(ctx, tx.Name()); !errors.Is(oErr, svn.ErrFSCorrupt) {
			t.Fatalf("OpenTxn(next-ids=%q) = %v, want ErrFSCorrupt", badNextIDs, oErr)
		}
	}
	// Restore valid next-ids.
	if err = os.WriteFile(nextIDsPath, fmt.Appendf(nil, "%s %s\n\x00",
		strconv.FormatInt(rawResumed.nextNode, 36), strconv.FormatInt(rawResumed.nextCopy, 36)), 0o600); err != nil {
		t.Fatal(err)
	}

	// NUL byte inside .children entry key must fail with ErrFSCorrupt.
	txnDirRoot, err := os.OpenRoot(rawResumed.directory())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = txnDirRoot.Close() }()
	origChildren, err := txnDirRoot.ReadFile("node.0.0.children")
	if err != nil {
		t.Fatal(err)
	}
	var nulChildren bytes.Buffer
	nulKey := "a\x00b"
	val := "dir _0.0.t" + tx.Name()
	fmt.Fprintf(&nulChildren, "K %d\n%s\nV %d\n%s\nEND\n", len(nulKey), nulKey, len(val), val)
	if err = txnDirRoot.WriteFile("node.0.0.children", nulChildren.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = fsys.OpenTxn(ctx, tx.Name()); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("OpenTxn(NUL child key) = %v, want ErrFSCorrupt", err)
	}

	if err = txnDirRoot.WriteFile("node.0.0.children", origChildren, 0o600); err != nil {
		t.Fatal(err)
	}

	// Append-only .children logs exceeding maxTxnNodeFileBytes (16 MiB) due to
	// repeated add/delete churn must still stream and reopen cleanly via OpenTxn
	// even when the final live directory is small (review comment 5090844582).
	var churnChunk bytes.Buffer
	churnVal := "file _0.0.t" + tx.Name()
	fmt.Fprintf(&churnChunk, "K 9\nchurn.txt\nV %d\n%s\nD 9\nchurn.txt\n", len(churnVal), churnVal)
	chunk := churnChunk.Bytes()
	reps := int(maxTxnNodeFileBytes)/len(chunk) + 64
	fChurn, err := txnDirRoot.OpenFile("node.0.0.children", os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	bigBuf := bytes.Repeat(chunk, 1024)
	for full := reps / 1024; full > 0; full-- {
		if _, wErr := fChurn.Write(bigBuf); wErr != nil {
			_ = fChurn.Close()
			t.Fatal(wErr)
		}
	}
	for rem := reps % 1024; rem > 0; rem-- {
		if _, wErr := fChurn.Write(chunk); wErr != nil {
			_ = fChurn.Close()
			t.Fatal(wErr)
		}
	}
	if closeErr := fChurn.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	churnResumed, err := fsys.OpenTxn(ctx, tx.Name())
	if err != nil {
		t.Fatalf("OpenTxn(>16 MiB incremental .children churn log) = %v", err)
	}
	churnRoot, err := churnResumed.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rootEntries, err := churnRoot.DirEntries(ctx, "/")
	if err != nil || len(rootEntries) != 1 || rootEntries[0].Name != "dir" {
		t.Fatalf("OpenTxn DirEntries(/) after >16 MiB churn = (%+v, %v), want [dir]", rootEntries, err)
	}

	_ = txnDirRoot.Close()
	if err = tx.Abort(ctx); err != nil {
		t.Fatal(err)
	}
}
