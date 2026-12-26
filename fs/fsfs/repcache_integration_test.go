//go:build integration

package fsfs_test

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/fs/fsfs"
	"github.com/otuschhoff/go-svn/repos"
)

func TestRepCacheInterop(t *testing.T) {
	t.Parallel()
	for _, tool := range []string{"svnadmin", "svnmucc"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(err)
		}
	}
	ctx := t.Context()
	dir := t.TempDir()
	path := filepath.Join(dir, "repo")
	admin(t, nil, "create", path)
	put := func(name string, data []byte) string {
		file := filepath.Join(dir, name)
		if err := os.WriteFile(file, data, 0o644); err != nil {
			t.Fatal(err)
		}
		return file
	}
	mucc := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, "svnmucc", append([]string{"-m", "add", "-U", "file://" + path}, args...)...) //nolint:gosec // integration test invokes local svnmucc
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	original := make([]byte, 256<<10)
	_, _ = rand.NewChaCha8([32]byte{1}).Read(original)
	file := put("original", original)
	mucc("put", file, "a")
	f, err := fsfs.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := f.BeginTxn(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	root, err := tx.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/b", "/c"} {
		data := original
		if p == "/c" {
			data = []byte("go content")
		}
		if err = root.MakeFile(ctx, p); err != nil {
			t.Fatal(err)
		}
		if err = root.ApplyText(ctx, p, bytes.NewReader(data)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = tx.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	mucc("put", put("other", []byte("go content")), "d")
	head, err := f.RevisionRoot(ctx, 3)
	if err != nil {
		t.Fatal(err)
	}
	text := func(p string) *fsfs.Representation {
		n, nodeErr := head.(*fsfs.Root).NodeRevisionAt(ctx, p)
		if nodeErr != nil {
			t.Fatal(nodeErr)
		}
		return n.Text
	}
	for _, pair := range [][2]string{{"/a", "/b"}, {"/c", "/d"}} {
		a, b := text(pair[0]), text(pair[1])
		if a.Revision != b.Revision || a.Item != b.Item {
			t.Errorf("%v: %+v vs %+v", pair, a, b)
		}
	}
	admin(t, nil, "verify", "-q", path)
	repo, err := repos.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	if err = repo.Dump(ctx, &got, repos.DumpOptions{}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Bytes(), admin(t, nil, "dump", "-q", path)) {
		t.Error("Go and Apache dumps differ")
	}

	// Copy, modify, revert, then duplicate the original across many directories.
	changed := bytes.Clone(original)
	changed[123]++
	mucc("cp", "1", "a", "copy", "put", put("changed", changed), "copy")
	args := make([]string, 0, 3+24*5)
	args = append(args, "put", file, "copy")
	for i := range 24 {
		p := fmt.Sprintf("dir%d", i)
		args = append(args, "mkdir", p, "put", file, p+"/file")
	}
	mucc(args...)
	dump, err := os.Open(put("dump", admin(t, nil, "dump", "-q", path)))
	if err != nil {
		t.Fatal(err)
	}
	defer dump.Close()
	loaded := loadDump(t, dump, 8, "lz4", false)
	admin(t, nil, "verify", "-q", loaded.Path())
	size, want := revBytes(t, loaded), revBytes(t, loadDump(t, dump, 8, "lz4", true))
	t.Logf("Go %d bytes, Apache %d bytes", size, want)
	if size*10 < want*9 || size*10 > want*11 {
		t.Error("outside 10% of Apache")
	}
}
