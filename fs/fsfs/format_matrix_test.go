package fsfs

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

// TestFSFSFormatAndCompressionMatrix verifies creating, committing duplicate
// and unique payloads (exercising rep-sharing), setting node/revprops, and
// reopening across supported FSFS formats (4, 6, 7, 8) and compression modes.
func TestFSFSFormatAndCompressionMatrix(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		format      int
		compression Compression
		shardSize   int64
	}{
		{"fmt4_zlib", 4, CompressionZlib, 4},
		{"fmt6_none", 6, CompressionNone, 4},
		{"fmt7_zlib", 7, CompressionZlib, 4},
		{"fmt8_zlib", 8, CompressionZlib, 4},
		{"fmt8_lz4", 8, CompressionLZ4, 4},
		{"fmt8_none", 8, CompressionNone, 4},
	}

	payload := bytes.Repeat([]byte("go-svn-format-matrix-0123456789\n"), 256)
	wantSHA := sha256.Sum256(payload)

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			dir := filepath.Join(t.TempDir(), "repo")
			filesystem, err := Create(ctx, dir, CreateOptions{
				Format:      tc.format,
				ShardSize:   tc.shardSize,
				Compression: tc.compression,
			})
			if err != nil {
				t.Fatalf("Create(%s): %v", tc.name, err)
			}
			t.Cleanup(func() {
				if closeErr := filesystem.Close(); closeErr != nil {
					t.Errorf("close created filesystem(%s): %v", tc.name, closeErr)
				}
			})

			// Commit two files with identical payload (exercises rep-sharing)
			// plus node properties across two revisions.
			for revIdx := range 2 {
				txn, beginErr := filesystem.BeginTxn(ctx, svn.Revnum(revIdx))
				if beginErr != nil {
					t.Fatal(beginErr)
				}
				if propErr := txn.ChangeProperty(ctx, "svn:log", fmt.Appendf(nil, "rev %d", revIdx+1)); propErr != nil {
					t.Fatal(propErr)
				}
				root, rootErr := txn.Root(ctx)
				if rootErr != nil {
					t.Fatal(rootErr)
				}
				p := fmt.Sprintf("/f%d.bin", revIdx)
				if mkErr := root.MakeFile(ctx, p); mkErr != nil {
					t.Fatal(mkErr)
				}
				if applyErr := root.ApplyText(ctx, p, bytes.NewReader(payload)); applyErr != nil {
					t.Fatal(applyErr)
				}
				if npErr := root.ChangeNodeProp(ctx, p, "svn:mime-type", []byte("application/octet-stream")); npErr != nil {
					t.Fatal(npErr)
				}
				rev, commitErr := txn.Commit(ctx, nil, false)
				if commitErr != nil || rev != svn.Revnum(revIdx+1) {
					t.Fatalf("Commit %d = (%d, %v)", revIdx+1, rev, commitErr)
				}
			}

			// Reopen fresh handle to ensure on-disk persistence (not just in-memory cache).
			reopened, err := Open(ctx, dir)
			if err != nil {
				t.Fatalf("reopen(%s): %v", tc.name, err)
			}
			t.Cleanup(func() {
				if closeErr := reopened.Close(); closeErr != nil {
					t.Errorf("close reopened filesystem(%s): %v", tc.name, closeErr)
				}
			})
			head, err := reopened.YoungestRevision(ctx)
			if err != nil || head != 2 {
				t.Fatalf("YoungestRevision = (%d, %v), want 2", head, err)
			}
			headRoot, err := reopened.RevisionRoot(ctx, head)
			if err != nil {
				t.Fatal(err)
			}
			for revIdx := range 2 {
				p := fmt.Sprintf("/f%d.bin", revIdx)
				var got bytes.Buffer
				if readErr := headRoot.FileContents(ctx, p, &got); readErr != nil {
					t.Fatalf("read %s: %v", p, readErr)
				}
				if gotSHA := sha256.Sum256(got.Bytes()); gotSHA != wantSHA {
					t.Fatalf("%s SHA-256 mismatch: got %x, want %x", p, gotSHA, wantSHA)
				}
				props, propErr := headRoot.NodeProps(ctx, p)
				if propErr != nil || string(props["svn:mime-type"]) != "application/octet-stream" {
					t.Fatalf("%s props = %v, %v", p, props, propErr)
				}
			}
			a := cacheNode(t, reopened, head, "/f0.bin").Text
			b := cacheNode(t, reopened, head, "/f1.bin").Text
			if a == nil || b == nil || a.Revision != b.Revision || a.Item != b.Item {
				t.Fatalf("identical payloads did not share a text representation: %#v vs %#v", a, b)
			}
			revProps, err := reopened.RevisionProps(ctx, 2)
			if err != nil || strings.TrimSpace(string(revProps["svn:log"])) != "rev 2" {
				t.Fatalf("r2 svn:log = %q, %v", revProps["svn:log"], err)
			}
		})
	}
}
