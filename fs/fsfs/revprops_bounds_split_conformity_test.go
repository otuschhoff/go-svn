package fsfs

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

// TestChangeRevisionPropBoundsAndSplitPackCleanupConformity verifies:
//   - changeRevisionPropWithLimits rejects loose and packed revprop edits that
//     would exceed read limits, keeping existing on-disk revprops readable.
//   - writeRevpropPack cleans up newly written earlier split pack files (1.1)
//     when a later split pack fails, leaving 0.pack/ free of orphan pack files.
func TestChangeRevisionPropBoundsAndSplitPackCleanupConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	dir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8, ShardSize: 4})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	for r := 1; r <= 4; r++ {
		tx, bErr := fsys.BeginTxn(ctx, svn.Revnum(r-1))
		if bErr != nil {
			t.Fatal(bErr)
		}
		if pErr := tx.ChangeProperty(ctx, "svn:author", []byte("alice")); pErr != nil {
			t.Fatal(pErr)
		}
		root, rErr := tx.Root(ctx)
		if rErr != nil {
			t.Fatal(rErr)
		}
		if mErr := root.MakeFile(ctx, "/f"+strconv.Itoa(r)+".txt"); mErr != nil {
			t.Fatal(mErr)
		}
		if _, cErr := tx.Commit(ctx, nil, false); cErr != nil {
			t.Fatal(cErr)
		}
	}

	verifyLooseRevpropLimitBoundary(t, fsys)
	verifyPackedSplitCleanupAndPackBounds(t, fsys, dir)
}

func verifyLooseRevpropLimitBoundary(t *testing.T, fsys *FS) {
	t.Helper()
	ctx := t.Context()

	beforeProps, err := fsys.RevisionProps(ctx, 4)
	if err != nil {
		t.Fatal(err)
	}
	beforeProps["svn:log"] = bytes.Repeat([]byte("x"), 64)
	exactLimit := serializedPropsBytes(beforeProps)

	// 1 byte over exactLimit must fail with ErrIncorrectParams and leave r4 untouched.
	oversize := bytes.Repeat([]byte("x"), 65)
	err = fsys.changeRevisionPropWithLimits(ctx, 4, "svn:log", oversize, nil, true, exactLimit, maxPackedRevpropBytes)
	if !errors.Is(err, svn.ErrIncorrectParams) || !strings.Contains(err.Error(), "revision properties exceed maximum size") {
		t.Fatalf("changeRevisionPropWithLimits(oversize loose) = %v, want ErrIncorrectParams", err)
	}
	curProps, err := fsys.RevisionProps(ctx, 4)
	if err != nil || curProps["svn:log"] != nil {
		t.Fatalf("RevisionProps(4) after rejected oversize edit = (%v, %v)", curProps, err)
	}

	// Exact boundary succeeds and remains readable.
	exactVal := bytes.Repeat([]byte("x"), 64)
	if err = fsys.changeRevisionPropWithLimits(ctx, 4, "svn:log", exactVal, nil, true, exactLimit, maxPackedRevpropBytes); err != nil {
		t.Fatalf("changeRevisionPropWithLimits(exact boundary) = %v", err)
	}
	curProps, err = fsys.RevisionProps(ctx, 4)
	if err != nil || !bytes.Equal(curProps["svn:log"], exactVal) {
		t.Fatalf("RevisionProps(4) after exact-limit write = (%v, %v)", curProps, err)
	}
}

func verifyPackedSplitCleanupAndPackBounds(t *testing.T, fsys *FS, repoDir string) {
	t.Helper()
	ctx := t.Context()

	var rawValues [][]byte
	for r := 1; r <= 3; r++ {
		data, err := fsys.revisionPropData(ctx, svn.Revnum(r))
		if err != nil {
			t.Fatal(err)
		}
		rawValues = append(rawValues, data)
	}
	fsys.config.CompressPackedRevProps = false
	fsys.config.RevPropPackSize = 64 // force packEnds to split on edit

	packDir := filepath.Join(repoDir, "db", "revprops", "0.pack")
	if err := os.MkdirAll(packDir, 0o750); err != nil {
		t.Fatal(err)
	}
	packRoot, err := os.OpenRoot(packDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = packRoot.Close() }()

	encoded, err := encodeRevpropPack(1, rawValues, false, maxPackedRevpropExpansionFactor)
	if err != nil {
		t.Fatal(err)
	}
	// Verify shard-1 pack encoding (start=4) round-trips through decodePackedString + parseRevpropPack.
	shard1Pack, err := encodeRevpropPack(4, rawValues[:1], true, maxPackedRevpropExpansionFactor)
	if err != nil {
		t.Fatal(err)
	}
	shard1Raw, err := decodePackedString(shard1Pack)
	if err != nil {
		t.Fatal(err)
	}
	if start, vals, pErr := parseRevpropPack(shard1Raw, 4); pErr != nil || start != 4 || len(vals) != 1 {
		t.Fatalf("parseRevpropPack(start=4) = (%d, %d, %v)", start, len(vals), pErr)
	}

	// Verify exactRevpropPackBytes has zero header overestimation across thousands
	// of entries (where a 12-byte-per-entry heuristic would exceed +256 KiB):
	// an exact-limit pack of 30,000 entries (>256 KiB header) must succeed, while
	// exactLimit-1 fails with ErrIncorrectParams.
	manyEntries := make([][]byte, 30000)
	sampleEntry := []byte("END\n")
	for i := range manyEntries {
		manyEntries[i] = sampleEntry
	}
	exactManyBytes := exactRevpropPackBytes(1, manyEntries)
	if _, manyErr := encodeRevpropPackWithLimit(1, manyEntries, false, maxPackedRevpropExpansionFactor, exactManyBytes); manyErr != nil {
		t.Fatalf("encodeRevpropPackWithLimit(30k entries at exact %d bytes) = %v", exactManyBytes, manyErr)
	}
	if _, manyErr := encodeRevpropPackWithLimit(1, manyEntries, false, maxPackedRevpropExpansionFactor, exactManyBytes-1); !errors.Is(manyErr, svn.ErrIncorrectParams) {
		t.Fatalf("encodeRevpropPackWithLimit(30k entries at exact-1) = %v, want ErrIncorrectParams", manyErr)
	}
	if err = packRoot.WriteFile("1.0", encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	if err = packRoot.WriteFile("manifest", []byte("1.0\n1.0\n1.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(repoDir, "db", "min-unpacked-rev"), []byte("4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fsys.minUnpackedRev.Store(4)

	// Make r3's property edit large enough that split chunk 0 (r1..r2, ~180 B)
	// succeeds under maxPackBytes=260 while split chunk 1 (r3, ~340 B) exceeds
	// maxPackBytes=260 AFTER 1.1 has already been written to disk!
	bigR3Log := bytes.Repeat([]byte("z"), 240)
	err = fsys.changeRevisionPropWithLimits(ctx, 3, "svn:log", bigR3Log, nil, true, maxLooseRevpropBytes, 260)
	if !errors.Is(err, svn.ErrIncorrectParams) || !strings.Contains(err.Error(), "packed revision properties exceed maximum size") {
		t.Fatalf("changeRevisionPropWithLimits(oversize second split chunk) = %v, want ErrIncorrectParams", err)
	}

	// Verify 1.1 was cleaned up and 1.0 + manifest remain intact.
	if _, statErr := packRoot.Stat("1.1"); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected partial split pack 1.1 to be cleaned up, statErr=%v", statErr)
	}
	for r := svn.Revnum(1); r <= 3; r++ {
		props, rErr := fsys.RevisionProps(ctx, r)
		if rErr != nil || string(props["svn:author"]) != "alice" || props["svn:log"] != nil {
			t.Fatalf("RevisionProps(%d) after rolled-back split = (%v, %v)", r, props, rErr)
		}
	}
}

func TestRevpropNonRegularPermissionAndManifestDedupConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Manifest parser deduplicates consecutive identical pack filenames and
	// rejects malformed entries without pinning the raw manifest buffer.
	manifestDir := t.TempDir()
	goodManifest := filepath.Join(manifestDir, "good")
	if err := os.WriteFile(goodManifest, []byte("1.0\n1.0\n1.0\n4.2\n4.2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	files, _, byteCost, err := readRevpropManifestFromDisk(goodManifest)
	if err != nil || len(files) != 5 || byteCost != len("1.0")+len("4.2") {
		t.Fatalf("readRevpropManifestFromDisk(good) = (%v, cost=%d, err=%v)", files, byteCost, err)
	}
	for i, badContent := range []string{".0\n", "1.\n", "1..0\n", "-1.0\n", "1.-2\n", "1.0.2\n"} {
		badPath := filepath.Join(manifestDir, "bad-"+strconv.Itoa(i))
		if wErr := os.WriteFile(badPath, []byte(badContent), 0o600); wErr != nil {
			t.Fatal(wErr)
		}
		if _, _, _, bErr := readRevpropManifestFromDisk(badPath); !errors.Is(bErr, svn.ErrFSCorruptRevpropManifest) {
			t.Fatalf("readRevpropManifestFromDisk(%q) = %v, want ErrFSCorruptRevpropManifest", badContent, bErr)
		}
	}

	// 2. Non-regular directory at loose/packed revprop paths and OS permission error preservation.
	repoDir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8, ShardSize: 4})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	for r := 1; r <= 2; r++ {
		tx, bErr := fsys.BeginTxn(ctx, svn.Revnum(r-1))
		if bErr != nil {
			t.Fatal(bErr)
		}
		root, rErr := tx.Root(ctx)
		if rErr != nil {
			t.Fatal(rErr)
		}
		if mErr := root.MakeFile(ctx, "/f"+strconv.Itoa(r)); mErr != nil {
			t.Fatal(mErr)
		}
		if _, cErr := tx.Commit(ctx, nil, false); cErr != nil {
			t.Fatal(cErr)
		}
	}

	// Permission error on loose revprop file must preserve os.ErrPermission rather than ErrFSNoSuchRevision.
	r2PropPath := fsys.unpackedRevpropPath(2)
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		if err = os.Chmod(r2PropPath, 0o000); err != nil {
			t.Fatal(err)
		}
		_, permErr := fsys.RevisionProps(ctx, 2)
		_ = os.Chmod(r2PropPath, 0o600)
		if !errors.Is(permErr, os.ErrPermission) || errors.Is(permErr, svn.ErrFSNoSuchRevision) {
			t.Fatalf("RevisionProps(chmod 0000) = %v, want os.ErrPermission (not ErrFSNoSuchRevision)", permErr)
		}
	}

	// Directory at loose revprop path -> ErrFSCorrupt.
	if err = os.Remove(r2PropPath); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(r2PropPath, 0o750); err != nil {
		t.Fatal(err)
	}
	if _, dirErr := fsys.RevisionProps(ctx, 2); !errors.Is(dirErr, svn.ErrFSCorrupt) {
		t.Fatalf("RevisionProps(directory at loose revprop) = %v, want ErrFSCorrupt", dirErr)
	}
	if dirErr := fsys.ChangeRevisionProp(ctx, 2, "svn:log", []byte("x"), nil, true); !errors.Is(dirErr, svn.ErrFSCorrupt) {
		t.Fatalf("ChangeRevisionProp(directory at loose revprop) = %v, want ErrFSCorrupt", dirErr)
	}

	// Directory at packed revprop path -> ErrFSPackedRevpropReadFailure ("not a regular file").
	packDir := filepath.Join(repoDir, "db", "revprops", "0.pack")
	if err = os.MkdirAll(filepath.Join(packDir, "1.0"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(packDir, "manifest"), []byte("1.0\n1.0\n1.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(repoDir, "db", "min-unpacked-rev"), []byte("2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fsys.minUnpackedRev.Store(2)
	_, packDirErr := fsys.RevisionProps(ctx, 1)
	if !errors.Is(packDirErr, svn.ErrFSPackedRevpropReadFailure) || !strings.Contains(packDirErr.Error(), "not a regular file") {
		t.Fatalf("RevisionProps(directory at pack path) = %v, want ErrFSPackedRevpropReadFailure not a regular file", packDirErr)
	}
}
