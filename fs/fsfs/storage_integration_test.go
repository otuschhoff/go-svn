//go:build integration

package fsfs_test

import (
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/fs/fsfs"
	"github.com/otuschhoff/go-svn/repos"
)

func dumpHistory(t *testing.T, data []byte, edits int) *os.File {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "dump")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	fmt.Fprint(f, "SVN-fs-dump-format-version: 2\n\n")
	for i := 0; i <= edits; i++ {
		fmt.Fprintf(f, "Revision-number: %d\nProp-content-length: 10\nContent-length: 10\n\nPROPS-END\n\n", i+1)
		action := "add"
		if i > 0 {
			action = "change"
			copy(data[i*len(data)/(edits+1):], fmt.Sprintf("edit %04d\n", i))
		}
		fmt.Fprintf(f, "Node-path: file\nNode-kind: file\nNode-action: %s\nText-content-length: %d\nContent-length: %d\n\n", action, len(data), len(data))
		if _, err = f.Write(data); err != nil {
			t.Fatal(err)
		}
		fmt.Fprint(f, "\n\n")
	}
	return f
}

func admin(t *testing.T, input io.Reader, args ...string) []byte {
	t.Helper()
	cmd := exec.Command("svnadmin", args...) //nolint:gosec // integration test invokes local svnadmin
	cmd.Stdin = input
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("svnadmin %v: %v: %.500s", args, err, out)
	}
	return out
}

func loadDump(t *testing.T, dump *os.File, format int, compression fsfs.Compression, apache bool) *repos.Repository {
	t.Helper()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "repo")
	r, err := repos.Create(ctx, path, repos.CreateOptions{Format: format, Compression: compression})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = dump.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	if apache {
		admin(t, dump, "load", "-q", path)
	} else if err = r.Load(ctx, dump, repos.LoadOptions{}); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestStorageInterop(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("svnadmin"); err != nil {
		t.Skip(err)
	}
	dump := dumpHistory(t, bytes.Repeat([]byte("storage interop\n"), 12000), 2)
	for _, format := range []int{6, 7, 8} {
		for _, compression := range []fsfs.Compression{"none", "zlib", "zlib-1", "zlib-2", "zlib-3", "zlib-4", "zlib-5", "zlib-6", "zlib-7", "zlib-8", "zlib-9", "lz4"} {
			if format < 8 && compression == "lz4" {
				continue
			}
			t.Run(fmt.Sprintf("%d/%s", format, compression), func(t *testing.T) {
				r := loadDump(t, dump, format, compression, false)
				admin(t, nil, "verify", "-q", r.Path())
				want := admin(t, nil, "dump", "-q", r.Path())
				var got bytes.Buffer
				if err := r.Dump(t.Context(), &got, repos.DumpOptions{}); err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(got.Bytes(), want) {
					t.Fatalf("dumps differ: Go %.550q Apache %.550q", got.Bytes(), want)
				}
			})
		}
	}
}

func revBytes(t *testing.T, r *repos.Repository) int64 {
	var sum int64
	err := filepath.WalkDir(filepath.Join(r.Path(), "db", "revs"), func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err == nil {
			sum += info.Size()
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return sum
}

func TestStorageSize(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("large dump")
	}
	if _, err := exec.LookPath("svnadmin"); err != nil {
		t.Skip(err)
	}
	for _, fixture := range []string{"text", "binary"} {
		t.Run(fixture, func(t *testing.T) {
			data := bytes.Repeat([]byte("a line of text.\n"), 20<<16)
			edits := 50
			if fixture == "binary" {
				data = make([]byte, 2<<20)
				_, _ = rand.NewChaCha8([32]byte{1}).Read(data)
				edits = 5
			}
			dump := dumpHistory(t, data, edits)
			for _, compression := range []fsfs.Compression{"lz4", "none"} {
				t.Run(string(compression), func(t *testing.T) {
					got := revBytes(t, loadDump(t, dump, 8, compression, false))
					want := revBytes(t, loadDump(t, dump, 8, compression, true))
					t.Logf("go=%d apache=%d", got, want)
					if got*10 < want*9 || got*10 > want*11 {
						t.Errorf("outside 10%%")
					}
				})
			}
		})
	}
}
