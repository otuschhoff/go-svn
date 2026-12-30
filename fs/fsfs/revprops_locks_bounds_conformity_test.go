package fsfs

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestRevpropManifestOffset64BitBoundsPackedCASAndLockBatchRootConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. revpropManifestOffset guards ShardSize <= 0 (divide-by-zero), negative
	// start/count, and 64-bit offsets exceeding int32 range without wraparound.
	linearFS := &FS{format: Format{Number: 2, Layout: LayoutLinear, ShardSize: 0}}
	if _, err := linearFS.revpropManifestOffset([]string{"1.0"}, "1.0", 1, 1); !errors.Is(err, svn.ErrFSCorruptRevpropManifest) {
		t.Fatalf("revpropManifestOffset(ShardSize=0) = %v, want ErrFSCorruptRevpropManifest", err)
	}
	hugeShardFS := &FS{format: Format{Number: 8, Layout: LayoutSharded, ShardSize: 1 << 33}}
	if _, err := hugeShardFS.revpropManifestOffset([]string{"1.0"}, "1.0", 1+(1<<32), 1); !errors.Is(err, svn.ErrFSCorruptRevpropManifest) {
		t.Fatalf("revpropManifestOffset(1<<32 offset) = %v, want ErrFSCorruptRevpropManifest", err)
	}

	// 2. Single-pass packed ChangeRevisionProp enforces CAS (oldValue mismatch
	// vs match), updates compressed packed revprops, and LockBatch(CheckRevision)
	// validates against HEAD cleanly via revisionRootChecked.
	dir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8, ShardSize: 4})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	var rawValues [][]byte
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
		if r < 4 {
			data, dErr := fsys.revisionPropData(ctx, svn.Revnum(r))
			if dErr != nil {
				t.Fatal(dErr)
			}
			rawValues = append(rawValues, data)
		}
	}

	// LockBatch with CheckRevision=true uses revisionRootChecked(head) and GetLocks
	// validates hex child digests without allocation.
	var target fsapi.BatchLockTarget
	target.Path = "/f4.txt"
	target.Token = "urn:uuid:00000000-0000-4000-8000-000000000099"
	target.Revision = 4
	target.CheckRevision = true
	lockRes, err := fsys.LockBatch(ctx, []fsapi.BatchLockTarget{target}, "alice", "check", time.Time{}, false)
	if err != nil || lockRes[0].Err != nil {
		t.Fatalf("LockBatch(CheckRevision) = (%+v, %v)", lockRes, err)
	}
	locks, err := fsys.GetLocks(ctx, "/", svn.DepthInfinity)
	if err != nil || locks["/f4.txt"] == nil {
		t.Fatalf("GetLocks(/) = (%v, %v)", locks, err)
	}

	fsys.config.CompressPackedRevProps = true
	packDir := filepath.Join(dir, "db", "revprops", "0.pack")
	if err = os.MkdirAll(packDir, 0o750); err != nil {
		t.Fatal(err)
	}
	encodedPack, err := encodeRevpropPack(1, rawValues, true, maxPackedRevpropExpansionFactor)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(packDir, "1.0"), encodedPack, 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(packDir, "manifest"), []byte("1.0\n1.0\n1.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "db", "min-unpacked-rev"), []byte("4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fsys.minUnpackedRev.Store(4)

	if casErr := fsys.ChangeRevisionProp(ctx, 2, "svn:author", []byte("bob"), []byte("wrong"), false); !errors.Is(casErr, svn.ErrFSPropBasevalueMismatch) {
		t.Fatalf("ChangeRevisionProp(CAS mismatch) = %v, want ErrFSPropBasevalueMismatch", casErr)
	}
	if err = fsys.ChangeRevisionProp(ctx, 2, "svn:author", []byte("bob"), []byte("alice"), false); err != nil {
		t.Fatalf("ChangeRevisionProp(CAS match): %v", err)
	}
	props2, err := fsys.RevisionProps(ctx, 2)
	if err != nil || string(props2["svn:author"]) != "bob" {
		t.Fatalf("RevisionProps(2) = (%v, %v), want bob", props2, err)
	}
}

func BenchmarkChangePackedRevisionProp(b *testing.B) {
	ctx := b.Context()
	dir := filepath.Join(b.TempDir(), "repo")
	fsys, err := Create(ctx, dir, CreateOptions{Format: 8, ShardSize: 8})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = fsys.Close() })

	// Create 8 revisions and pack revprop shard 0 (compressed).
	var rawValues [][]byte
	for r := 1; r <= 8; r++ {
		tx, bErr := fsys.BeginTxn(ctx, svn.Revnum(r-1))
		if bErr != nil {
			b.Fatal(bErr)
		}
		if pErr := tx.ChangeProperty(ctx, "svn:log", bytes.Repeat([]byte("log-entry-"), 32)); pErr != nil {
			b.Fatal(pErr)
		}
		root, rErr := tx.Root(ctx)
		if rErr != nil {
			b.Fatal(rErr)
		}
		if mErr := root.MakeFile(ctx, "/f"+strconv.Itoa(r)); mErr != nil {
			b.Fatal(mErr)
		}
		if _, cErr := tx.Commit(ctx, nil, false); cErr != nil {
			b.Fatal(cErr)
		}
		if r < 8 {
			data, dErr := fsys.revisionPropData(ctx, svn.Revnum(r))
			if dErr != nil {
				b.Fatal(dErr)
			}
			rawValues = append(rawValues, data)
		}
	}
	fsys.config.CompressPackedRevProps = true
	packDir := filepath.Join(dir, "db", "revprops", "0.pack")
	if err = os.MkdirAll(packDir, 0o750); err != nil {
		b.Fatal(err)
	}
	encodedPack, err := encodeRevpropPack(1, rawValues, true, maxPackedRevpropExpansionFactor)
	if err != nil {
		b.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(packDir, "1.0"), encodedPack, 0o600); err != nil {
		b.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(packDir, "manifest"), []byte("1.0\n1.0\n1.0\n1.0\n1.0\n1.0\n1.0\n"), 0o600); err != nil {
		b.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "db", "min-unpacked-rev"), []byte("8\n"), 0o600); err != nil {
		b.Fatal(err)
	}
	fsys.minUnpackedRev.Store(8)

	valA := []byte("updated-a")
	valB := []byte("updated-b")
	toggle := false
	b.ReportAllocs()
	for b.Loop() {
		v := valA
		if toggle {
			v = valB
		}
		toggle = !toggle
		if cErr := fsys.ChangeRevisionProp(ctx, 4, "svn:author", v, nil, true); cErr != nil {
			b.Fatal(cErr)
		}
	}
}
