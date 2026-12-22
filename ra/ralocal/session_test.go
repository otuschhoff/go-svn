package ralocal

import (
	"context"
	"errors"
	"os"
	"slices"
	"testing"

	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

func TestFileRevisionOrder(t *testing.T) {
	points := []fileRevisionPoint{
		{path: "/b", revision: 2, merged: true},
		{path: "/a", revision: 2, merged: true},
		{path: "/trunk", revision: 2},
		{path: "/old", revision: 1, merged: true},
	}
	want := []fileRevisionPoint{points[3], points[2], points[0], points[1]}
	slices.SortStableFunc(points, compareFileRevisions)
	if !slices.Equal(points, want) {
		t.Fatalf("file revision order = %v, want %v", points, want)
	}
}

func TestGetFileRevsHandlerErrorCleansDeltaFiles(t *testing.T) {
	s := historyFixture(t)
	dir := t.TempDir()
	for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(key, dir)
	}
	stop := errors.New("stop file history")
	var revisions []svn.Revnum
	err := s.GetFileRevs(t.Context(), "target", 0, 5, false, func(_ context.Context, rev ra.FileRevision) error {
		revisions = append(revisions, rev.Revision)
		if rev.Delta == nil {
			t.Fatalf("missing text delta for r%d", rev.Revision)
		}
		if rev.Revision == 5 {
			return stop
		}
		return nil
	})
	if err != stop || !slices.Equal(revisions, []svn.Revnum{1, 5}) { //nolint:errorlint // The handler's sentinel must be returned by identity.
		t.Fatalf("revisions %v, handler error %v", revisions, err)
	}
	if entries, readErr := os.ReadDir(dir); readErr != nil || len(entries) != 0 {
		t.Fatalf("delta files left behind: %v, %v", entries, readErr)
	}
}
