package wc

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/ra/inmem"
	"github.com/otuschhoff/go-svn/svn"
)

func TestCheckoutResumeDepthAndSettings(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repo := inmem.NewRepository("memory://resume", "uuid")
	repo.AddRevision(inmem.Revision{Root: inmem.Directory(map[string]*inmem.Node{"file": inmem.File([]byte("original"))})})
	session, err := repo.Open("memory://resume")
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, session)
	root := t.TempDir()
	db, err := Checkout(ctx, session, root, svn.InvalidRevnum, UpdateOptions{Depth: svn.DepthUnknown})
	if err != nil {
		t.Fatal(err)
	}
	testutil.Close(t, db)

	file := filepath.Join(root, "file")
	if got := string(testutil.ReadFile(t, file)); got != "original" {
		t.Fatalf("initial file = %q", got)
	}
	if err = os.WriteFile(file, []byte("edited"), workingFileMode); err != nil {
		t.Fatal(err)
	}
	store := false
	for _, test := range []struct {
		options UpdateOptions
		want    svn.Code
	}{
		{UpdateOptions{StorePristine: &store}, svn.ErrWCDifferentStorePristine},
		{UpdateOptions{Depth: svn.DepthEmpty}, svn.ErrClientModified},
	} {
		resumed, resumeErr := Checkout(ctx, session, root, 1, test.options)
		if resumed != nil {
			testutil.Close(t, resumed)
			t.Fatal("unexpectedly resumed checkout")
		}
		if !errors.Is(resumeErr, test.want) {
			t.Fatalf("resume error = %v, want %v", resumeErr, test.want)
		}
	}
	db, err = Checkout(ctx, session, root, 1, UpdateOptions{Depth: svn.DepthUnknown})
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, db)
	if got := string(testutil.ReadFile(t, file)); got != "edited" {
		t.Fatalf("resumed file = %q", got)
	}
}

func TestCheckoutDestinationStatError(t *testing.T) {
	t.Parallel()
	repo := inmem.NewRepository("memory://destination", "uuid")
	repo.AddRevision(inmem.Revision{Root: inmem.Directory(nil)})
	session, err := repo.Open("memory://destination")
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, session)
	badPath := filepath.Join(t.TempDir(), "bad\x00name")
	_, err = Checkout(t.Context(), session, badPath, 1, UpdateOptions{})
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) || pathErr.Path != badPath || !strings.Contains(err.Error(), "inspect checkout destination") {
		t.Fatalf("checkout error = %v, want destination context and original path error", err)
	}
}
