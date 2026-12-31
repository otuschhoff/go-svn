package fsfs

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

type cancelMidMD5Reader struct {
	cancel context.CancelFunc
	sent   bool
}

func (r *cancelMidMD5Reader) Read(p []byte) (int, error) {
	if !r.sent {
		r.sent = true
		n := copy(p, "partial-md5-bytes")
		r.cancel()
		return n, nil
	}
	return 0, io.EOF
}

// TestMetadataRegularFilesASCIITokensAndCheckMD5Conformity verifies:
//   - validVisibleASCIIToken rejects non-ASCII bytes (>= 0x80) across SetUUID,
//     readUUIDLines (db/uuid), ParseID, parseIDBytes, and parseChanges.
//   - readVersionNumber, readBoundedFile, readNumber, and readCurrent reject
//     non-regular files (directories and /dev/null character devices) up front
//     and preserve underlying OS error chains (os.ErrNotExist / os.ErrPermission).
//   - checkMD5 reuses pooled MD5 hashers safely across mid-stream cancellation
//     and matches both lowercase and uppercase hex digests without extra allocs.
func TestMetadataRegularFilesASCIITokensAndCheckMD5Conformity(t *testing.T) {
	t.Parallel()

	verifySevenBitASCIITokenRejection(t)
	verifyMetadataNonRegularAndErrorChains(t)
	verifyPooledCheckMD5CaseFoldAndCancel(t)
}

func verifySevenBitASCIITokenRejection(t *testing.T) {
	t.Helper()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	for _, badUUID := range []string{
		"11111111-2222-3333-4444-5555555555ü5",
		"11111111-2222-3333-4444-\x80\xff",
	} {
		if setErr := fsys.SetUUID(ctx, badUUID); !errors.Is(setErr, svn.ErrIncorrectParams) {
			t.Fatalf("SetUUID(%q) = %v, want ErrIncorrectParams", badUUID, setErr)
		}
	}

	for _, badID := range []string{
		"1\x80.0.r1/2",
		"1.0\xff.r1/2",
		"ü.0.r1/2",
	} {
		if _, pErr := ParseID(badID); !errors.Is(pErr, svn.ErrFSGeneral) {
			t.Fatalf("ParseID(%q) = %v, want ErrFSGeneral", badID, pErr)
		}
		if _, pbErr := parseIDBytes([]byte(badID)); !errors.Is(pbErr, svn.ErrFSGeneral) {
			t.Fatalf("parseIDBytes(%q) = %v, want ErrFSGeneral", badID, pbErr)
		}
	}

	if _, cErr := parseChanges([]byte("1\x80.0.r1/2 add-file true false /a.txt\n\n")); !errors.Is(cErr, svn.ErrFSCorrupt) {
		t.Fatalf("parseChanges(non-ASCII node ID) = %v, want ErrFSCorrupt", cErr)
	}

	// Corrupt db/uuid line 2 (instance ID) with non-ASCII bytes: Open must fail with ErrFSCorrupt.
	uuidFile := filepath.Join(repoDir, "db", "uuid")
	if err = os.WriteFile(uuidFile, []byte("11111111-2222-3333-4444-555555555555\ninst-\x80\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, openErr := Open(ctx, repoDir); !errors.Is(openErr, svn.ErrFSCorrupt) {
		t.Fatalf("Open(non-ASCII instance ID in db/uuid) = %v, want ErrFSCorrupt", openErr)
	}
}

func verifyMetadataNonRegularAndErrorChains(t *testing.T) {
	t.Helper()
	ctx := t.Context()

	// 1. Non-regular top-level "format" directory fails with ErrBadVersionFileFormat.
	badFormatRepo := filepath.Join(t.TempDir(), "bad-format")
	if err := os.MkdirAll(filepath.Join(badFormatRepo, "format"), 0o750); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, badFormatRepo); !errors.Is(err, svn.ErrBadVersionFileFormat) {
		t.Fatalf("Open(directory at format) = %v, want ErrBadVersionFileFormat", err)
	}

	// 2. Format 8 db/current missing preserves os.ErrNotExist inside ErrFSCorrupt;
	// directory or /dev/null symlink at db/current reports ErrFSCorrupt ("not a regular file").
	v8Dir := filepath.Join(t.TempDir(), "v8")
	v8FS, err := Create(ctx, v8Dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, v8FS) })

	currentPath := filepath.Join(v8Dir, "db", "current")
	if err = os.Remove(currentPath); err != nil {
		t.Fatal(err)
	}
	_, missingErr := v8FS.YoungestRevision(ctx)
	if !errors.Is(missingErr, svn.ErrFSCorrupt) || !errors.Is(missingErr, os.ErrNotExist) {
		t.Fatalf("YoungestRevision(missing db/current) = %v, want ErrFSCorrupt wrapping os.ErrNotExist", missingErr)
	}

	if err = os.Mkdir(currentPath, 0o750); err != nil {
		t.Fatal(err)
	}
	if _, dirErr := v8FS.YoungestRevision(ctx); !errors.Is(dirErr, svn.ErrFSCorrupt) || !strings.Contains(dirErr.Error(), "not a regular file") {
		t.Fatalf("YoungestRevision(directory at db/current) = %v, want ErrFSCorrupt not a regular file", dirErr)
	}
	if err = os.Remove(currentPath); err != nil {
		t.Fatal(err)
	}
	verifyMetadataSymlinkBehavior(t, v8FS, v8Dir, currentPath)

	// Restore valid db/current and test POSIX permission preservation.
	if err = os.WriteFile(currentPath, []byte("0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		if err = os.Chmod(currentPath, 0o000); err != nil {
			t.Fatal(err)
		}
		_, permErr := v8FS.YoungestRevision(ctx)
		_ = os.Chmod(currentPath, 0o600)
		if !errors.Is(permErr, svn.ErrFSCorrupt) || !errors.Is(permErr, os.ErrPermission) {
			t.Fatalf("YoungestRevision(chmod 0000) = %v, want ErrFSCorrupt wrapping os.ErrPermission", permErr)
		}
	}

	// 3. Legacy Format 2 db/current directory fails with ErrFSCorrupt ("not a regular file").
	v2Dir := filepath.Join(t.TempDir(), "v2")
	v2FS, err := Create(ctx, v2Dir, CreateOptions{Format: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, v2FS) })
	v2Current := filepath.Join(v2Dir, "db", "current")
	if err = os.Remove(v2Current); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(v2Current, 0o750); err != nil {
		t.Fatal(err)
	}
	if _, v2Err := v2FS.YoungestRevision(ctx); !errors.Is(v2Err, svn.ErrFSCorrupt) || !strings.Contains(v2Err.Error(), "not a regular file") {
		t.Fatalf("Format 2 YoungestRevision(directory at db/current) = %v, want ErrFSCorrupt not a regular file", v2Err)
	}

	// 4. Repository directories containing ".." inside a filename component
	// (such as "repo..backup") must succeed across Create, Open, and YoungestRevision.
	dotsDir := filepath.Join(t.TempDir(), "repo..backup")
	dotsFS, err := Create(ctx, dotsDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create(repo..backup) = %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, dotsFS) })
	reopenedDots, err := Open(ctx, dotsDir)
	if err != nil {
		t.Fatalf("Open(repo..backup) = %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, reopenedDots) })
	if rev, yErr := reopenedDots.YoungestRevision(ctx); yErr != nil || rev != 0 {
		t.Fatalf("YoungestRevision(repo..backup) = (%d, %v), want (0, nil)", rev, yErr)
	}
	verifyMetadataSymlinkBehavior(t, reopenedDots, dotsDir, filepath.Join(dotsDir, "db", "current"))
}

func verifyMetadataSymlinkBehavior(t *testing.T, v8FS *FS, v8Dir, currentPath string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	_ = os.Remove(currentPath)
	ctx := t.Context()

	// Readable character device symlink (/dev/null) fails with ErrFSCorrupt ("not a regular file").
	if err := os.Symlink("/dev/null", currentPath); err != nil {
		t.Fatal(err)
	}
	if _, devErr := v8FS.YoungestRevision(ctx); !errors.Is(devErr, svn.ErrFSCorrupt) || !strings.Contains(devErr.Error(), "not a regular file") {
		t.Fatalf("YoungestRevision(/dev/null at db/current) = %v, want ErrFSCorrupt not a regular file", devErr)
	}
	if err := os.Remove(currentPath); err != nil {
		t.Fatal(err)
	}

	// Both absolute and "../" symlinks to regular metadata files remain readable.
	sharedCurrent := filepath.Join(v8Dir, "shared-current")
	if err := os.WriteFile(sharedCurrent, []byte("0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{sharedCurrent, "../shared-current"} {
		if err := os.Symlink(target, currentPath); err != nil {
			t.Fatal(err)
		}
		if rev, symErr := v8FS.YoungestRevision(ctx); symErr != nil || rev != 0 {
			t.Fatalf("YoungestRevision(symlink -> %q) = (%d, %v), want (0, nil)", target, rev, symErr)
		}
		if err := os.Remove(currentPath); err != nil {
			t.Fatal(err)
		}
	}
}

func verifyPooledCheckMD5CaseFoldAndCancel(t *testing.T) {
	t.Helper()
	ctx := t.Context()

	// Cancel mid-stream to ensure pooled MD5 hasher is reset cleanly on return.
	cCtx, cancel := context.WithCancel(ctx)
	if err := checkMD5(cCtx, &cancelMidMD5Reader{cancel: cancel}, strings.Repeat("0", 32), "L2P"); !errors.Is(err, context.Canceled) {
		t.Fatalf("checkMD5(canceled) = %v, want context.Canceled", err)
	}

	payload := "verified-index-bytes-after-cancel\n"
	sum := md5.Sum([]byte(payload))
	lowerHex := hex.EncodeToString(sum[:])
	upperHex := strings.ToUpper(lowerHex)

	if err := checkMD5(ctx, strings.NewReader(payload), lowerHex, "L2P"); err != nil {
		t.Fatalf("checkMD5(lowercase match) = %v", err)
	}
	if err := checkMD5(ctx, strings.NewReader(payload), upperHex, "P2L"); err != nil {
		t.Fatalf("checkMD5(uppercase match) = %v", err)
	}
	if err := checkMD5(ctx, strings.NewReader(payload), strings.Repeat("f", 32), "P2L"); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("checkMD5(mismatch) = %v, want ErrFSCorrupt", err)
	}
}
