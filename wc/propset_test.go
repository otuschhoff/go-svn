package wc

import (
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/ra/inmem"
	"github.com/otuschhoff/go-svn/svn"
)

// Official svn reports every stored property list as a modification, so
// setting a property back to its base value must remove the list.
func TestSetPropertyBaseValue(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repo := inmem.NewRepository("memory://props", "uuid")
	node := inmem.File([]byte("text"))
	node.Props = svn.Props{"p": []byte("v")}
	repo.AddRevision(inmem.Revision{Root: inmem.Directory(map[string]*inmem.Node{"f": node})})
	session, err := repo.Open("memory://props")
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(t.TempDir(), "wc")
	db, err := Checkout(ctx, session, root, 1, UpdateOptions{Depth: svn.DepthInfinity})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	for _, step := range []struct {
		value []byte
		want  int
	}{{[]byte("v"), 0}, {[]byte("other"), 1}, {[]byte("v"), 0}, {nil, 1}, {[]byte("v"), 0}} {
		if err = db.SetProperty(ctx, filepath.Join(root, "f"), "p", step.value, false); err != nil {
			t.Fatal(err)
		}
		var stored int
		if err = db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM ACTUAL_NODE WHERE local_relpath='f' AND properties IS NOT NULL`).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		if stored != step.want {
			t.Errorf("after %q: %d stored property lists", step.value, stored)
		}
	}
}
