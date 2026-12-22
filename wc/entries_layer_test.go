package wc

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestUpgradeEntriesCopiedReplacement(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	write := func(name, data string) {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(".svn/entries", `<?xml version="1.0"?><wc-entries>
		<entry name="" kind="dir" revision="2" url="file:///repo" repos="file:///repo" uuid="uuid"/>
		<entry name="missing" kind="dir"/>
		<entry name="copy" kind="dir" schedule="add" copyfrom-url="file:///repo/src" copyfrom-rev="1"/>
	</wc-entries>`)
	write("copy/.svn/entries", `<?xml version="1.0"?><wc-entries>
		<entry name="" kind="dir" revision="2" url="file:///repo/copy"/>
		<entry name="f" kind="file" schedule="replace" copyfrom-url="file:///repo/new" copyfrom-rev="3" checksum="`+svn.Sum(svn.ChecksumMD5, []byte("new")).Hex()+`"/>
	</wc-entries>`)
	write("copy/.svn/text-base/f.svn-revert", "old")
	write("copy/.svn/text-base/f.svn-base", "bad")
	type notice struct {
		path    string
		skipped bool
	}
	var notices []notice
	notify := func(path string, skipped bool) {
		notices = append(notices, notice{path, skipped})
	}
	if err := Upgrade(ctx, root, 0, nil, notify); !errors.Is(err, svn.ErrChecksumMismatch) || len(notices) != 0 {
		t.Fatalf("bad pristine: %v, notices %v", err, notices)
	}
	if files, err := os.ReadDir(root); err != nil || len(files) != 2 {
		t.Fatalf("failed upgrade should leave only .svn and copy: %v, %v", files, err)
	}
	write("copy/.svn/text-base/f.svn-base", "new")
	if err := Upgrade(ctx, root, 0, nil, notify); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(notices, []notice{{root, false}, {filepath.Join(root, "copy"), false}, {filepath.Join(root, "missing"), true}}) {
		t.Fatalf("unexpected upgrade notices: %v", notices)
	}
	db, err := Open(ctx, root, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, db)
	for _, layer := range []struct {
		depth, revision int
		path, text      string
	}{{1, 1, "src/f", "old"}, {2, 3, "new", "new"}} {
		var path, sum string
		var rev int
		if err = db.sql.QueryRowContext(ctx, "SELECT repos_path,revision,checksum FROM NODES WHERE local_relpath='copy/f' AND op_depth=?", layer.depth).Scan(&path, &rev, &sum); err != nil {
			t.Fatal(err)
		}
		if path != layer.path || rev != layer.revision || sum != svn.Sum(svn.ChecksumSHA1, []byte(layer.text)).Serialize() {
			t.Fatalf("layer %d: %s@%d checksum %s", layer.depth, path, rev, sum)
		}
	}
}
