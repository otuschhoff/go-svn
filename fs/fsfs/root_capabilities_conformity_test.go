package fsfs

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestRootCopiedFromCompareNodeAndStoredFileInfoConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Nil receiver and canceled context guards.
	var nilRoot *Root
	if _, _, err := nilRoot.CopiedFrom(ctx, "/a"); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilRoot.CopiedFrom = %v, want ErrIncorrectParams", err)
	}
	if _, _, _, err := nilRoot.CompareNode(ctx, "/a", nilRoot, "/a", true); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilRoot.CompareNode = %v, want ErrIncorrectParams", err)
	}
	if _, _, _, _, err := nilRoot.StoredFileInfo(ctx, "/a"); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilRoot.StoredFileInfo = %v, want ErrIncorrectParams", err)
	}

	f8Dir := filepath.Join(t.TempDir(), "f8")
	f8, err := Create(ctx, f8Dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, f8) })

	// r1: /empty.txt, /src.txt ("payload\n" + prop), /unrelated.txt ("payload\n" — shares rep storage via rep-cache!).
	tx1, err := f8.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	r1Tx, err := tx1.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r1Tx.MakeFile(ctx, "/empty.txt"); err != nil {
		t.Fatal(err)
	}
	if err = r1Tx.MakeFile(ctx, "/src.txt"); err != nil {
		t.Fatal(err)
	}
	if err = r1Tx.ApplyText(ctx, "/src.txt", bytes.NewReader([]byte("payload\n"))); err != nil {
		t.Fatal(err)
	}
	if err = r1Tx.ChangeNodeProp(ctx, "/src.txt", "k", []byte("v")); err != nil {
		t.Fatal(err)
	}
	if err = r1Tx.MakeFile(ctx, "/unrelated.txt"); err != nil {
		t.Fatal(err)
	}
	if err = r1Tx.ApplyText(ctx, "/unrelated.txt", bytes.NewReader([]byte("payload\n"))); err != nil {
		t.Fatal(err)
	}
	if _, err = tx1.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	// r2: copy /src.txt -> /copied.txt (preserves Text+Properties representation keys & uniquifiers),
	// and re-write /src.txt with identical bytes (shares rep-cache Item/Rev but gets a NEW uniquifier!).
	tx2, err := f8.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	r2Tx, err := tx2.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r2Tx.Copy(ctx, 1, "/src.txt", "/copied.txt"); err != nil {
		t.Fatal(err)
	}
	if err = r2Tx.ApplyText(ctx, "/src.txt", bytes.NewReader([]byte("payload\n"))); err != nil {
		t.Fatal(err)
	}
	if _, err = tx2.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}

	r1Iface, err := f8.RevisionRoot(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	r2Iface, err := f8.RevisionRoot(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	r1, r2 := r1Iface.(*Root), r2Iface.(*Root)

	// 2. CopiedFrom returns (1, "/src.txt") on /copied.txt and (InvalidRevnum, "") on non-copied /src.txt.
	cfRev, cfPath, err := r2.CopiedFrom(ctx, "/copied.txt")
	if err != nil || cfRev != 1 || cfPath != "/src.txt" {
		t.Fatalf("CopiedFrom(/copied.txt) = (%d, %q, %v), want (1, /src.txt, nil)", cfRev, cfPath, err)
	}
	cfRev, cfPath, err = r1.CopiedFrom(ctx, "/src.txt")
	if err != nil || cfRev != svn.InvalidRevnum || cfPath != "" {
		t.Fatalf("CopiedFrom(/src.txt) = (%d, %q, %v), want (-1, '', nil)", cfRev, cfPath, err)
	}
	if _, _, err = r2.CopiedFrom(ctx, "/missing"); !errors.Is(err, svn.ErrFSNotFound) {
		t.Fatalf("CopiedFrom(/missing) = %v, want ErrFSNotFound", err)
	}

	// 3. CompareNode distinguishes identical noderev, copied-unchanged rep keys,
	// rep-shared rewrite (distinct Uniquifier -> unchanged=false!), unrelated nodes,
	// checkRepKeys=false, and foreign *FS instances (matched=false).
	rel, unch, matched, err := r1.CompareNode(ctx, "/empty.txt", r2, "/empty.txt", false)
	if err != nil || !matched || !rel || !unch {
		t.Fatalf("CompareNode(identical noderev) = (%v, %v, %v, %v)", rel, unch, matched, err)
	}
	rel, unch, matched, err = r1.CompareNode(ctx, "/src.txt", r2, "/copied.txt", true)
	if err != nil || !matched || !rel || !unch {
		t.Fatalf("CompareNode(copied unchanged) = (%v, %v, %v, %v), want (true, true, true, nil)", rel, unch, matched, err)
	}
	rel, unch, matched, err = r1.CompareNode(ctx, "/src.txt", r2, "/copied.txt", false)
	if err != nil || !matched || !rel || unch {
		t.Fatalf("CompareNode(copied checkRepKeys=false) = (%v, %v, %v, %v), want (true, false, true, nil)", rel, unch, matched, err)
	}
	// Re-applying identical bytes to /src.txt in r2 allocates a distinct Uniquifier -> unchanged must be false!
	rel, unch, matched, err = r1.CompareNode(ctx, "/src.txt", r2, "/src.txt", true)
	if err != nil || !matched || !rel || unch {
		t.Fatalf("CompareNode(rep-shared rewrite with new uniquifier) = (%v, %v, %v, %v), want (true, false, true, nil)", rel, unch, matched, err)
	}
	rel, unch, matched, err = r1.CompareNode(ctx, "/src.txt", r1, "/unrelated.txt", true)
	if err != nil || !matched || rel || unch {
		t.Fatalf("CompareNode(unrelated) = (%v, %v, %v, %v), want (false, false, true, nil)", rel, unch, matched, err)
	}

	otherFS, err := Create(ctx, filepath.Join(t.TempDir(), "other"), CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, otherFS) })
	otherR0, err := otherFS.RevisionRoot(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _, matched, err = r1.CompareNode(ctx, "/", otherR0, "/", true)
	if err != nil || matched {
		t.Fatalf("CompareNode(different *FS) = (matched=%v, err=%v), want (false, nil)", matched, err)
	}

	// 4. StoredFileInfo handles empty files, format-8 stored MD5+SHA1+size, directory rejection,
	// and format-2 files (MD5 only, no SHA1 -> complete=false).
	md5Sum, sha1Sum, size, complete, err := r1.StoredFileInfo(ctx, "/empty.txt")
	if err != nil || !complete || size != 0 || md5Sum == nil || sha1Sum == nil || !bytes.Equal(md5Sum.Digest, svn.EmptyMD5.Digest) || !bytes.Equal(sha1Sum.Digest, svn.EmptySHA1.Digest) {
		t.Fatalf("StoredFileInfo(/empty.txt) = (%v, %v, %d, %v, %v)", md5Sum, sha1Sum, size, complete, err)
	}
	// Mutating returned empty-file digest slices must never alias svn.EmptyMD5 / svn.EmptySHA1.
	md5Sum.Digest[0] ^= 0xff
	sha1Sum.Digest[0] ^= 0xff
	md5Again, sha1Again, _, _, err := r1.StoredFileInfo(ctx, "/empty.txt")
	if err != nil || md5Again.Digest[0] == md5Sum.Digest[0] || sha1Again.Digest[0] == sha1Sum.Digest[0] {
		t.Fatalf("StoredFileInfo(/empty.txt) aliased global empty digest backing array: (%v, %v, %v)", md5Again, sha1Again, err)
	}
	md5Sum, sha1Sum, size, complete, err = r1.StoredFileInfo(ctx, "/src.txt")
	if err != nil || !complete || size != 8 || md5Sum == nil || sha1Sum == nil {
		t.Fatalf("StoredFileInfo(/src.txt) = (%v, %v, %d, %v, %v)", md5Sum, sha1Sum, size, complete, err)
	}
	if _, _, _, _, err = r1.StoredFileInfo(ctx, "/"); !errors.Is(err, svn.ErrFSNotFile) {
		t.Fatalf("StoredFileInfo(/) = %v, want ErrFSNotFile", err)
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, _, _, err = r1.StoredFileInfo(canceledCtx, "/src.txt"); !errors.Is(err, context.Canceled) {
		t.Fatalf("StoredFileInfo(canceled) = %v, want context.Canceled", err)
	}

	f2, err := Create(ctx, filepath.Join(t.TempDir(), "f2"), CreateOptions{Format: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, f2) })
	ltx, err := f2.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	lr, err := ltx.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = lr.MakeFile(ctx, "/legacy.txt"); err != nil {
		t.Fatal(err)
	}
	if err = lr.ApplyText(ctx, "/legacy.txt", bytes.NewReader([]byte("v1\n"))); err != nil {
		t.Fatal(err)
	}
	if _, err = ltx.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	f2R1, err := f2.RevisionRoot(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	_, _, size, complete, err = f2R1.(*Root).StoredFileInfo(ctx, "/legacy.txt")
	if err != nil || complete || size != -1 {
		t.Fatalf("format-2 StoredFileInfo = (size=%d, complete=%v, err=%v), want (-1, false, nil)", size, complete, err)
	}
}
