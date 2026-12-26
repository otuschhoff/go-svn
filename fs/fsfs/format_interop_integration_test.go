//go:build integration

package fsfs

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

// TestFSFSApacheVerifyAndPackInterop verifies that repositories created and
// mutated by go-svn across formats 4/6/7/8 and none/zlib/lz4 compression pass
// Apache `svnadmin verify`, survive Apache `svnadmin pack`, remain readable by
// go-svn with exact SHA-256 content, and accept further go-svn commits on top
// of Apache-packed shards.
func TestFSFSApacheVerifyAndPackInterop(t *testing.T) {
	svnadmin := testutil.RequireTool(t, "svnadmin", "GOSVN_SVNADMIN")

	cases := []struct {
		name        string
		format      int
		compression Compression
	}{
		{"fmt4_zlib", 4, CompressionZlib},
		{"fmt6_none", 6, CompressionNone},
		{"fmt7_zlib", 7, CompressionZlib},
		{"fmt8_zlib", 8, CompressionZlib},
		{"fmt8_lz4", 8, CompressionLZ4},
	}

	payload := bytes.Repeat([]byte("fsfs-apache-pack-verify-0123456789\n"), 128)
	wantSHA := sha256.Sum256(payload)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir := filepath.Join(t.TempDir(), "repo")
			filesystem, err := Create(ctx, dir, CreateOptions{
				Format:      tc.format,
				ShardSize:   2,
				Compression: tc.compression,
			})
			if err != nil {
				t.Fatalf("Create(%s): %v", tc.name, err)
			}
			fsClosed := false
			t.Cleanup(func() {
				if !fsClosed {
					if closeErr := filesystem.Close(); closeErr != nil {
						t.Errorf("close created FSFS: %v", closeErr)
					}
				}
			})

			// Commit 5 revisions across 2+ shards so `svnadmin pack` actually packs shards.
			for r := range 5 {
				txn, beginErr := filesystem.BeginTxn(ctx, svn.Revnum(r))
				if beginErr != nil {
					t.Fatal(beginErr)
				}
				root, rootErr := txn.Root(ctx)
				if rootErr != nil {
					t.Fatal(rootErr)
				}
				p := fmt.Sprintf("/rev-%d.bin", r+1)
				if mkErr := root.MakeFile(ctx, p); mkErr != nil {
					t.Fatal(mkErr)
				}
				if txtErr := root.ApplyText(ctx, p, bytes.NewReader(payload)); txtErr != nil {
					t.Fatal(txtErr)
				}
				if _, commitErr := txn.Commit(ctx, nil, false); commitErr != nil {
					t.Fatal(commitErr)
				}
			}

			// 1. Apache svnadmin verify on go-svn-created shards.
			if out, vErr := exec.CommandContext(ctx, svnadmin, "verify", "-q", dir).CombinedOutput(); vErr != nil { //nolint:gosec // integration test invokes local svnadmin
				t.Fatalf("svnadmin verify (pre-pack) failed: %v\n%s", vErr, out)
			}

			// Close before invoking svnadmin pack so cached loose-revision file
			// handles are released deterministically (required on Windows).
			if err = filesystem.Close(); err != nil {
				t.Fatalf("close filesystem before pack: %v", err)
			}
			fsClosed = true

			// 2. Apache svnadmin pack.
			if out, pErr := exec.CommandContext(ctx, svnadmin, "pack", dir).CombinedOutput(); pErr != nil { //nolint:gosec // integration test invokes local svnadmin
				t.Fatalf("svnadmin pack failed: %v\n%s", pErr, out)
			}

			// 3. Reopen packed repo with go-svn and verify every packed revision.
			reopened, err := Open(ctx, dir)
			if err != nil {
				t.Fatalf("Open packed repo: %v", err)
			}
			t.Cleanup(func() {
				if closeErr := reopened.Close(); closeErr != nil {
					t.Errorf("close reopened FSFS: %v", closeErr)
				}
			})
			headRoot, err := reopened.RevisionRoot(ctx, 5)
			if err != nil {
				t.Fatal(err)
			}
			for r := range 5 {
				p := fmt.Sprintf("/rev-%d.bin", r+1)
				var got bytes.Buffer
				if readErr := headRoot.FileContents(ctx, p, &got); readErr != nil {
					t.Fatalf("read packed %s: %v", p, readErr)
				}
				if gotSHA := sha256.Sum256(got.Bytes()); gotSHA != wantSHA {
					t.Fatalf("packed %s SHA-256 mismatch: got %x, want %x", p, gotSHA, wantSHA)
				}
			}

			// 4. Commit r6 on top of Apache-packed shards and re-verify with Apache svnadmin.
			txn, err := reopened.BeginTxn(ctx, 5)
			if err != nil {
				t.Fatal(err)
			}
			root, err := txn.Root(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err = root.MakeFile(ctx, "/post-pack.bin"); err != nil {
				t.Fatal(err)
			}
			if err = root.ApplyText(ctx, "/post-pack.bin", bytes.NewReader(payload)); err != nil {
				t.Fatal(err)
			}
			if rev, commitErr := txn.Commit(ctx, nil, false); commitErr != nil || rev != 6 {
				t.Fatalf("post-pack commit = (%d, %v), want 6", rev, commitErr)
			}
			if out, vErr := exec.CommandContext(ctx, svnadmin, "verify", "-q", dir).CombinedOutput(); vErr != nil { //nolint:gosec // integration test invokes local svnadmin
				t.Fatalf("svnadmin verify (post-pack) failed: %v\n%s", vErr, out)
			}
		})
	}
}
