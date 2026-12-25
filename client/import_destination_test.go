package client_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/client"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
)

func TestImportChecksDestination(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	u, c, message := repository.URL(), client.New(nil), svn.Props{"svn:log": []byte("x")}
	if _, err = c.MkdirURL(ctx, u, []string{"d", "d/sub"}, false, message); err != nil {
		t.Fatal(err)
	}
	source, empty := t.TempDir(), t.TempDir()
	if err = os.Mkdir(filepath.Join(source, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(source, "sub", "f")
	if err = os.WriteFile(file, []byte("f"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		source, destination string
		want                error
		revision            svn.Revnum
	}{
		{source, "d", svn.ErrFSAlreadyExists, 0}, // d/sub exists: do not merge into it
		{file, "d", svn.ErrNodeUnknownKind, 0},
		{source, "d/.svn", svn.ErrCLAdmDirReserved, 0},
		{filepath.Join(source, "none"), "n", svn.ErrAPRNoEnt, 0},
		{empty, "d", nil, svn.InvalidRevnum}, // nothing to commit
		{file, "d/new/f", nil, 2},
		{source, "d/new/f", svn.ErrEntryExists, 0},
		{file, "d/new/f/g", svn.ErrFSNotDirectory, 0},
		{empty, "e/e", nil, 3},
	} {
		info, err := c.Import(ctx, tt.source, u, tt.destination, client.ImportOptions{RevisionProperties: message, Depth: svn.DepthInfinity, Parents: true})
		if !errors.Is(err, tt.want) || tt.want == nil && info.Revision != tt.revision {
			t.Errorf("import %s to %s: %+v, %v; want %v, r%d", filepath.Base(tt.source), tt.destination, info, err, tt.want, tt.revision)
		}
	}
}
