package fsfs

import (
	"bytes"
	"errors"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"

	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestOpenVersionLineUUIDLineDelimitersPermissionAndIDHelpersConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Registered fs.Opener returns an untyped nil FS interface on failure
	// (never a typed-nil (*FS)(nil) inside fs.FS).
	missingFS, missingErr := fsapi.Open(ctx, filepath.Join(t.TempDir(), "does-not-exist"))
	if missingFS != nil || !errors.Is(missingErr, svn.ErrFSNotFound) {
		t.Fatalf("fs.Open(missing) = (%#v, %v), want (nil, ErrFSNotFound)", missingFS, missingErr)
	}

	// 2. <repo>/format follows Apache svn_io_read_version_file (E125006):
	// multi-line and CRLF "5\r\n" succeed, while leading spaces (" 5\n"),
	// trailing tokens on line 1 ("5 extra\n"), "+5\n", and empty files fail.
	baseDir := filepath.Join(t.TempDir(), "repo")
	created, err := Create(ctx, baseDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	testutil.Close(t, created)

	repoFmtPath := filepath.Join(baseDir, "format")
	for _, validRepoFmt := range []string{
		"5\n",
		"5\r\n",
		"5\r",
		"5\rcomment\n",
		"5\n# trailing comment line\n",
	} {
		if err = os.WriteFile(repoFmtPath, []byte(validRepoFmt), 0o600); err != nil {
			t.Fatal(err)
		}
		f, openErr := Open(ctx, baseDir)
		if openErr != nil {
			t.Fatalf("Open(repo format %q): %v", validRepoFmt, openErr)
		}
		testutil.Close(t, f)
	}
	for _, invalidRepoFmt := range []string{
		"",
		" 5\n",
		"+5\n",
		"5 extra\n",
		"5\x00\n",
	} {
		if err = os.WriteFile(repoFmtPath, []byte(invalidRepoFmt), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, openErr := Open(ctx, baseDir); !errors.Is(openErr, svn.ErrBadVersionFileFormat) {
			t.Fatalf("Open(repo format %q) = %v, want ErrBadVersionFileFormat", invalidRepoFmt, openErr)
		}
	}
	if err = os.WriteFile(repoFmtPath, []byte("5\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 3. db/fs-type rejects NUL bytes and oversized files with ErrFSCorrupt,
	// and db/format > maxSmallMetadataBytes returns ErrFSCorrupt (not ErrFSNotFound).
	fsTypePath := filepath.Join(baseDir, "db", "fs-type")
	if err = os.WriteFile(fsTypePath, []byte("fsfs\x00\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, openErr := Open(ctx, baseDir); !errors.Is(openErr, svn.ErrFSCorrupt) {
		t.Fatalf("Open(fs-type with NUL) = %v, want ErrFSCorrupt", openErr)
	}
	if err = os.WriteFile(fsTypePath, []byte("fsfs\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	repoRoot, err := os.OpenRoot(baseDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repoRoot.Close() })

	dbFmtPath := filepath.Join(baseDir, "db", "format")
	origDBFmt, err := repoRoot.ReadFile("db/format")
	if err != nil {
		t.Fatal(err)
	}
	if err = repoRoot.Chmod("db/format", 0o600); err != nil {
		t.Fatal(err)
	}
	if err = repoRoot.WriteFile("db/format", bytes.Repeat([]byte("8"), int(maxSmallMetadataBytes)+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, openErr := Open(ctx, baseDir); !errors.Is(openErr, svn.ErrFSCorrupt) {
		t.Fatalf("Open(oversized db/format) = %v, want ErrFSCorrupt", openErr)
	}
	if err = repoRoot.WriteFile("db/format", origDBFmt, 0o600); err != nil {
		t.Fatal(err)
	}

	// 4. db/uuid is strictly line-delimited (Apache E200002): space-separated
	// tokens on line 1 or blank leading/middle lines fail with ErrFSCorrupt,
	// while CRLF 1-line and 2-line files succeed.
	uuidPath := filepath.Join(baseDir, "db", "uuid")
	for _, badUUID := range []string{
		"11111111-2222-3333-4444-555555555555 66666666-7777-8888-9999-aaaaaaaaaaaa\n",
		"\n11111111-2222-3333-4444-555555555555\n",
		"11111111-2222-3333-4444-555555555555\n\n66666666-7777-8888-9999-aaaaaaaaaaaa\n",
	} {
		if err = os.WriteFile(uuidPath, []byte(badUUID), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, openErr := Open(ctx, baseDir); !errors.Is(openErr, svn.ErrFSCorrupt) {
			t.Fatalf("Open(db/uuid=%q) = %v, want ErrFSCorrupt", badUUID, openErr)
		}
	}
	for _, validUUID := range []string{
		"11111111-2222-3333-4444-555555555555\n\n",
		"11111111-2222-3333-4444-555555555555\n66666666-7777-8888-9999-aaaaaaaaaaaa\n\n",
		"11111111-2222-3333-4444-555555555555\r\n66666666-7777-8888-9999-aaaaaaaaaaaa\r\n",
	} {
		if err = os.WriteFile(uuidPath, []byte(validUUID), 0o600); err != nil {
			t.Fatal(err)
		}
		fValid, openErr := Open(ctx, baseDir)
		if openErr != nil {
			t.Fatalf("Open(db/uuid=%q): %v", validUUID, openErr)
		}
		testutil.Close(t, fValid)
	}
	fCRLF, err := Open(ctx, baseDir)
	if err != nil {
		t.Fatalf("Open(CRLF db/uuid): %v", err)
	}
	if gotUUID, uErr := fCRLF.UUID(ctx); uErr != nil || gotUUID != "11111111-2222-3333-4444-555555555555" || fCRLF.InstanceID() != "66666666-7777-8888-9999-aaaaaaaaaaaa" {
		t.Fatalf("CRLF UUID/InstanceID = (%q, %q, %v)", gotUUID, fCRLF.InstanceID(), uErr)
	}
	testutil.Close(t, fCRLF)

	// 5. Permission errors on db/format (when running unprivileged on POSIX)
	// surface os.ErrPermission without being masked as ErrFSNotFound.
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		if err = os.Chmod(dbFmtPath, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dbFmtPath, 0o600) })
		_, permErr := fsapi.Open(ctx, baseDir)
		if !errors.Is(permErr, os.ErrPermission) || errors.Is(permErr, svn.ErrFSNotFound) {
			t.Fatalf("fs.Open(chmod 0000 db/format) = %v, want os.ErrPermission (not ErrFSNotFound)", permErr)
		}
		if err = os.Chmod(dbFmtPath, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// 6. Generic parseNonNegInt64 and parseIDBytes boundary checks.
	maxStr := strconv.FormatInt(math.MaxInt64, 10)
	overflowStr := strconv.FormatUint(uint64(math.MaxInt64)+1, 10)
	if v, ok := parseNonNegInt64(maxStr); !ok || v != math.MaxInt64 {
		t.Fatalf("parseNonNegInt64(MaxInt64) = (%d, %v)", v, ok)
	}
	if _, ok := parseNonNegInt64(overflowStr); ok {
		t.Fatalf("parseNonNegInt64(%s) unexpectedly succeeded", overflowStr)
	}
	id, err := parseIDBytes([]byte("0-1._a2.r" + maxStr + "/42"))
	if err != nil || id.Node != "0-1" || id.Copy != "_a2" || id.Revision != svn.Revnum(math.MaxInt64) || id.Item != 42 {
		t.Fatalf("parseIDBytes(valid) = (%+v, %v)", id, err)
	}
}
