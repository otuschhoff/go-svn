package repos

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/delta"
	svnprops "github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
)

func TestCommitEditorWildcardZeroChecksumsAndNilBatons(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// Nil *commitDir and *commitFile batons fail cleanly with ErrIncorrectParams instead of panicking.
	var nilDir *commitDir
	var nilFile *commitFile
	if err := nilDir.DeleteEntry(ctx, "a", 0); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilDir.DeleteEntry = %v, want ErrIncorrectParams", err)
	}
	if _, err := nilDir.AddDirectory(ctx, "d", nil); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilDir.AddDirectory = %v, want ErrIncorrectParams", err)
	}
	if _, err := nilDir.OpenDirectory(ctx, "d", 0); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilDir.OpenDirectory = %v, want ErrIncorrectParams", err)
	}
	if err := nilDir.ChangeProp(ctx, "k", []byte("v")); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilDir.ChangeProp = %v, want ErrIncorrectParams", err)
	}
	if _, err := nilDir.AddFile(ctx, "f", nil); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilDir.AddFile = %v, want ErrIncorrectParams", err)
	}
	if _, err := nilDir.OpenFile(ctx, "f", 0); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilDir.OpenFile = %v, want ErrIncorrectParams", err)
	}
	if _, err := nilFile.ApplyTextDelta(ctx, nil); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilFile.ApplyTextDelta = %v, want ErrIncorrectParams", err)
	}
	if err := nilFile.ChangeProp(ctx, "k", []byte("v")); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilFile.ChangeProp = %v, want ErrIncorrectParams", err)
	}
	if err := nilFile.Close(ctx, nil); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("nilFile.Close = %v, want ErrIncorrectParams", err)
	}

	// All-zero MD5 and SHA-1 digests act as wildcard checksums in ApplyTextDelta and Close
	// (matching Apache Subversion's svn_checksum_match), whereas malformed lengths or non-zero
	// mismatches still fail.
	repo, err := Create(ctx, filepath.Join(t.TempDir(), "repo"), CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	ed, err := repo.GetCommitEditor(ctx, CommitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rootDir, err := ed.OpenRoot(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	fe, err := rootDir.AddFile(ctx, "wildcard.txt", nil)
	if err != nil {
		t.Fatal(err)
	}
	zeroMD5 := &svn.Checksum{Kind: svn.ChecksumMD5, Digest: make([]byte, md5.Size)}
	zeroSHA1 := &svn.Checksum{Kind: svn.ChecksumSHA1, Digest: make([]byte, sha1.Size)}
	wh, err := fe.ApplyTextDelta(ctx, zeroMD5)
	if err != nil {
		t.Fatalf("ApplyTextDelta(all-zero MD5) = %v, want nil", err)
	}
	payload := []byte("non-empty content\n")
	if err = wh.Window(&delta.Window{
		TargetLength: len(payload),
		Ops:          []delta.Op{{Kind: delta.OpNew, Length: len(payload)}},
		NewData:      payload,
	}); err != nil {
		t.Fatal(err)
	}
	if err = wh.Close(); err != nil {
		t.Fatal(err)
	}
	if err = fe.Close(ctx, zeroSHA1); err != nil {
		t.Fatalf("Close(all-zero SHA-1) = %v, want nil", err)
	}
	if err = rootDir.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err = ed.CloseEdit(ctx); err != nil {
		t.Fatal(err)
	}

	// Short/empty Digest on Close is NOT treated as a wildcard and fails with ErrChecksumMismatch.
	ed2, err := repo.GetCommitEditor(ctx, CommitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ed2.AbortEdit(ctx) })
	rootDir2, err := ed2.OpenRoot(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	fe2, err := rootDir2.OpenFile(ctx, "wildcard.txt", 1)
	if err != nil {
		t.Fatal(err)
	}
	if err = fe2.Close(ctx, &svn.Checksum{Kind: svn.ChecksumMD5, Digest: []byte{0, 0}}); !errors.Is(err, svn.ErrChecksumMismatch) {
		t.Fatalf("Close(short zero digest) = %v, want ErrChecksumMismatch", err)
	}

	// CommitEditor DirEditor/FileEditor ChangeProp enforces libsvn_repos validate_prop:
	// non-regular svn:wc:*/svn:entry:* writes -> ErrReposBadArgs (while nil deletion is allowed),
	// invalid UTF-8 / CRLF / bad svn:date on svn:* -> ErrBadPropertyValue,
	// malformed svn:mergeinfo (including spaces around commas) -> ErrMergeinfoParseError,
	// while canonicalizable mergeinfo spellings and custom binary/CRLF props succeed.
	if err = rootDir2.ChangeProp(ctx, "svn:entry:committed-rev", []byte("1")); !errors.Is(err, svn.ErrReposBadArgs) {
		t.Fatalf("DirEditor.ChangeProp(svn:entry:* write) = %v, want ErrReposBadArgs", err)
	}
	if err = fe2.ChangeProp(ctx, "svn:wc:ra_dav:version-url", []byte("v")); !errors.Is(err, svn.ErrReposBadArgs) {
		t.Fatalf("FileEditor.ChangeProp(svn:wc:* write) = %v, want ErrReposBadArgs", err)
	}
	if err = fe2.ChangeProp(ctx, "svn:wc:ra_dav:version-url", nil); err != nil {
		t.Fatalf("FileEditor.ChangeProp(svn:wc:* delete) = %v, want nil", err)
	}
	if err = rootDir2.ChangeProp(ctx, "svn:entry:committed-rev", nil); err != nil {
		t.Fatalf("DirEditor.ChangeProp(svn:entry:* delete) = %v, want nil", err)
	}
	if err = fe2.ChangeProp(ctx, "svn:custom", []byte{0xff, 0xfe}); !errors.Is(err, svn.ErrBadPropertyValue) {
		t.Fatalf("FileEditor.ChangeProp(non-UTF-8 svn:*) = %v, want ErrBadPropertyValue", err)
	}
	if err = rootDir2.ChangeProp(ctx, svnprops.Ignore, []byte("*.o\r\n")); !errors.Is(err, svn.ErrBadPropertyValueEol) {
		t.Fatalf("DirEditor.ChangeProp(CRLF svn:ignore) = %v, want ErrBadPropertyValueEol", err)
	}
	if err = fe2.ChangeProp(ctx, svnprops.Date, []byte("not-a-date")); !errors.Is(err, svn.ErrBadPropertyValue) {
		t.Fatalf("FileEditor.ChangeProp(bad svn:date) = %v, want ErrBadPropertyValue", err)
	}
	for _, badMI := range []string{"not-valid-mergeinfo", "\n", "\n/trunk:1", "/trunk:1\n\n/branch:2", "/trunk:1\n\n", "/trunk:1 ,2", "/trunk:1, 2", "/trunk:1,2 ", "/trunk:1,", "/trunk:1,\r\n", "/a/../b:1\n", "/a/./b:1\n", "/trunk:1-5,3*", "/trunk:1\x00\r\n", "bad\r\n"} {
		if err = rootDir2.ChangeProp(ctx, svnprops.Mergeinfo, []byte(badMI)); !errors.Is(err, svn.ErrMergeinfoParseError) {
			t.Fatalf("DirEditor.ChangeProp(bad svn:mergeinfo %q) = %v, want ErrMergeinfoParseError", badMI, err)
		}
		if err = fe2.ChangeProp(ctx, svnprops.Mergeinfo, []byte(badMI)); !errors.Is(err, svn.ErrMergeinfoParseError) {
			t.Fatalf("FileEditor.ChangeProp(bad svn:mergeinfo %q) = %v, want ErrMergeinfoParseError", badMI, err)
		}
	}
	for _, validMI := range []string{"", "/branches/ok:1\n", "trunk:1\n", "/trunk/:1\n", "//trunk: 1,2\n", "/trunk:\v1\n", "/trunk:\f1\n", "/trunk:1,\n"} {
		if err = rootDir2.ChangeProp(ctx, svnprops.Mergeinfo, []byte(validMI)); err != nil {
			t.Fatalf("DirEditor.ChangeProp(valid svn:mergeinfo %q) = %v", validMI, err)
		}
		if err = fe2.ChangeProp(ctx, svnprops.Mergeinfo, []byte(validMI)); err != nil {
			t.Fatalf("FileEditor.ChangeProp(valid svn:mergeinfo %q) = %v", validMI, err)
		}
	}
	if miErr := fe2.ChangeProp(ctx, svnprops.Mergeinfo, []byte("badinfo")); miErr == nil || !strings.Contains(miErr.Error(), "'/wildcard.txt'") {
		t.Fatalf("expected baton path '/wildcard.txt' in mergeinfo error, got %v", miErr)
	}
	if err = fe2.ChangeProp(ctx, "custom:binary", []byte("a\r\n\xff")); err != nil {
		t.Fatalf("FileEditor.ChangeProp(custom binary) = %v", err)
	}

	// LockMany and UnlockMany honor pre-canceled context with unwrapped context.Canceled (Tier 1).
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err = repo.LockMany(canceled, "/", map[string]svn.Revnum{"wildcard.txt": 1}, "alice", "", false, nil); err != context.Canceled { //nolint:errorlint // verifying Tier-1 unwrapped context.Canceled identity
		t.Fatalf("LockMany(canceled) = %v (%T), want exact context.Canceled", err, err)
	}
	if err = repo.UnlockMany(canceled, "/", map[string]string{"wildcard.txt": "opaquelocktoken:1"}, false, nil); err != context.Canceled { //nolint:errorlint // verifying Tier-1 unwrapped context.Canceled identity
		t.Fatalf("UnlockMany(canceled) = %v (%T), want exact context.Canceled", err, err)
	}
}
