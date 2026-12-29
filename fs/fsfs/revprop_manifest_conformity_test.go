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
	"github.com/otuschhoff/go-svn/svn/hashfile"
)

func TestRevpropManifestCacheCoherenceSplitAndValidation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "repo")
	// RevPropPackSize = 1 KiB via fsfs.conf so an oversized ChangeRevisionProp
	// splits the revprop pack and rewrites db/revprops/0.pack/manifest.
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8, ShardSize: 4})
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		tx, txErr := fsys.BeginTxn(ctx, svn.Revnum(i-1))
		if txErr != nil {
			t.Fatal(txErr)
		}
		if pErr := tx.ChangeProperty(ctx, "svn:log", []byte("initial-"+strconv.Itoa(i))); pErr != nil {
			t.Fatal(pErr)
		}
		tr, rErr := tx.Root(ctx)
		if rErr != nil {
			t.Fatal(rErr)
		}
		if mkErr := tr.MakeDir(ctx, "/d"+strconv.Itoa(i)); mkErr != nil {
			t.Fatal(mkErr)
		}
		if _, cErr := tx.Commit(ctx, nil, false); cErr != nil {
			t.Fatal(cErr)
		}
	}
	testutil.Close(t, fsys)

	// Configure 1 KiB revprop-pack-size and pack r1..r3 into 0.pack/1.0.
	if err = os.WriteFile(filepath.Join(dir, "db", "fsfs.conf"), []byte("[packed-revprops]\ncompress-packed-revprops = false\nrevprop-pack-size = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var values [][]byte
	for rev := 1; rev <= 3; rev++ {
		var raw bytes.Buffer
		if err = hashfile.Write(&raw, svn.Props{
			"svn:log": []byte("initial-" + strconv.Itoa(rev)),
		}); err != nil {
			t.Fatal(err)
		}
		values = append(values, raw.Bytes())
	}
	packBytes, err := encodeRevpropPack(1, values, false, maxPackedRevpropExpansionFactor)
	if err != nil {
		t.Fatal(err)
	}
	packDir := filepath.Join(dir, "db", "revprops", "0.pack")
	if err = os.MkdirAll(packDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(packDir, "1.0"), packBytes, 0o444); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(packDir, "manifest"), []byte("1.0\n1.0\n1.0\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "db", "min-unpacked-rev"), []byte("4\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	sharedCache := NewCache(CacheConfig{Size: 16, RevProps: true})
	reader, err := OpenWithCache(ctx, dir, sharedCache)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, reader) })

	// Populate revpropManifests cache on r1..r3.
	for rev := svn.Revnum(1); rev <= 3; rev++ {
		props, pErr := reader.RevisionProps(ctx, rev)
		if pErr != nil || string(props["svn:log"]) != "initial-"+strconv.Itoa(int(rev)) {
			t.Fatalf("RevisionProps(%d) = (%v, %v)", rev, props, pErr)
		}
	}

	// Trigger a pack split on r2 via a second handle; reader must observe the
	// updated manifest and new property without stale cached manifest slices.
	writer, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, writer) })
	bigLog := []byte(strings.Repeat("split-pack-payload-", 128))
	if err = writer.ChangeRevisionProp(ctx, 2, "svn:log", bigLog, []byte("initial-2"), false); err != nil {
		t.Fatalf("ChangeRevisionProp(split) = %v", err)
	}

	gotR2, err := reader.RevisionProps(ctx, 2)
	if err != nil || !bytes.Equal(gotR2["svn:log"], bigLog) {
		t.Fatalf("reader.RevisionProps(2) after split = (%q, %v)", gotR2["svn:log"], err)
	}
	for _, r := range []svn.Revnum{1, 3} {
		got, pErr := reader.RevisionProps(ctx, r)
		if pErr != nil || string(got["svn:log"]) != "initial-"+strconv.Itoa(int(r)) {
			t.Fatalf("reader.RevisionProps(%d) after split = (%v, %v)", r, got, pErr)
		}
	}

	// Malformed manifest entries (+-prefixed, multi-dot, missing dot) fail with ErrFSCorruptRevpropManifest.
	for _, badManifest := range []string{"+1.0\n", "1.+0\n", "1.0.2\n", "1\n", "../1.0\n"} {
		badFile := filepath.Join(t.TempDir(), "manifest")
		if wErr := os.WriteFile(badFile, []byte(badManifest), 0o600); wErr != nil {
			t.Fatal(wErr)
		}
		if _, _, _, mErr := readRevpropManifestFromDisk(badFile); !errors.Is(mErr, svn.ErrFSCorruptRevpropManifest) {
			t.Fatalf("readRevpropManifestFromDisk(%q) = %v, want ErrFSCorruptRevpropManifest", badManifest, mErr)
		}
	}
}

func TestParseRevpropPackCapBoundAndLargePackGrowth(t *testing.T) {
	// Measure heap allocation before calling t.Parallel() so background parallel
	// tests cannot skew ReadMemStats.TotalAlloc.
	// With len(forged) == 2 MiB and count == 500,000, 4096 < count <= len(data)/2
	// passes the count guard and exercises maxRevpropPackInitialCap (4096 * 8 = 32 KiB
	// vs 4 MiB if make([]int, count) were used).
	forged := make([]byte, 2<<20)
	copy(forged, "1\n500000\ntruncated\n")
	// Warm the bufio.Reader pool once so pool initialization is not charged.
	_, _, _ = parseRevpropPack([]byte("1\n1\n0\n\n"), 1)

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, _, err := parseRevpropPack(forged, 1)
	runtime.ReadMemStats(&after)
	if !errors.Is(err, svn.ErrFSPackedRevpropReadFailure) {
		t.Fatalf("parseRevpropPack(truncated 500k count) = %v, want ErrFSPackedRevpropReadFailure", err)
	}
	allocated := after.TotalAlloc - before.TotalAlloc
	const maxExpectedAllocBytes = 256 << 10
	if allocated > maxExpectedAllocBytes {
		t.Fatalf("parseRevpropPack allocated %d bytes (> %d), expected capped initial slice", allocated, maxExpectedAllocBytes)
	}

	t.Parallel()

	// Valid pack above maxRevpropPackInitialCap (4100 entries > 4096) exercises
	// append growth and round-trips every entry accurately.
	const entryCount = maxRevpropPackInitialCap + 4
	largeValues := make([][]byte, entryCount)
	for i := range largeValues {
		largeValues[i] = []byte("END\n")
	}
	largeValues[0] = []byte("K 1\na\nV 5\nfirst\nEND\n")
	largeValues[entryCount-1] = []byte("K 1\nz\nV 4\nlast\nEND\n")

	encoded, err := encodeRevpropPack(1, largeValues, false, maxPackedRevpropExpansionFactor)
	if err != nil {
		t.Fatalf("encodeRevpropPack(%d entries) = %v", entryCount, err)
	}
	decoded, err := decodePackedString(encoded)
	if err != nil {
		t.Fatalf("decodePackedString(%d entries) = %v", entryCount, err)
	}
	start, parsed, err := parseRevpropPack(decoded, entryCount)
	if err != nil || start != 1 || len(parsed) != entryCount {
		t.Fatalf("parseRevpropPack(%d entries) = (start=%d, len=%d, err=%v)", entryCount, start, len(parsed), err)
	}
	if !bytes.Equal(parsed[0], largeValues[0]) || !bytes.Equal(parsed[entryCount-1], largeValues[entryCount-1]) {
		t.Fatalf("unexpected boundary values in %d-entry pack: [0]=%q [last]=%q", entryCount, parsed[0], parsed[entryCount-1])
	}
}
