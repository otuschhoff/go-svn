package repos_test

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
)

func mustHistory(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func historyRepo(t *testing.T) *repos.Repository {
	return historyWithCopy(t, 3)
}

func historyWithCopy(t *testing.T, source svn.Revnum) *repos.Repository {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "repo")
	_, err := repos.Create(ctx, dir, repos.CreateOptions{Format: 8})
	mustHistory(t, err)
	store, err := fs.Open(ctx, dir)
	mustHistory(t, err)
	for rev := svn.Revnum(1); rev <= 6; rev++ {
		txn, beginTxnErr := store.BeginTxn(ctx, rev-1)
		mustHistory(t, beginTxnErr)
		root, beginTxnErr := txn.Root(ctx)
		mustHistory(t, beginTxnErr)
		switch rev {
		case 1:
			mustHistory(t, root.MakeDir(ctx, "/other"))
		case 2, 6:
			mustHistory(t, root.MakeDir(ctx, "/old"))
			mustHistory(t, root.MakeFile(ctx, "/old/f"))
			mustHistory(t, root.ApplyText(ctx, "/old/f", strings.NewReader(fmt.Sprint(rev))))
		case 3:
			mustHistory(t, root.ApplyText(ctx, "/old/f", strings.NewReader("3")))
		case 4:
			mustHistory(t, root.Copy(ctx, source, "/old", "/copy"))
		case 5:
			mustHistory(t, root.Delete(ctx, "/old"))
		}
		_, beginTxnErr = txn.Commit(ctx, nil, false)
		mustHistory(t, beginTxnErr)
	}
	repo, err := repos.Open(ctx, dir)
	mustHistory(t, err)
	return repo
}

var historyRevs = []svn.Revnum{0, 1, 2, 3, 4, 5, 6}

func TestLocationHistoryCopyGap(t *testing.T) {
	repo := historyWithCopy(t, 2)
	ctx := t.Context()
	// r6 is a descendant of the peg; r3 is newer than the copy source.
	got, err := repo.GetLocations(ctx, "copy/f", 4, historyRevs)
	mustHistory(t, err)
	want := map[svn.Revnum]string{2: "/old/f", 4: "/copy/f", 5: "/copy/f", 6: "/copy/f"}
	if !maps.Equal(got, want) {
		t.Errorf("locations %v, want %v", got, want)
	}
	var segments []ra.LocationSegment
	err = repo.GetLocationSegments(ctx, "copy/f", 6, 5, 0, func(s ra.LocationSegment) error { segments = append(segments, s); return nil })
	mustHistory(t, err)
	expected := []ra.LocationSegment{{Path: "copy/f", RangeStart: 4, RangeEnd: 5}, {RangeStart: 3, RangeEnd: 3}, {Path: "old/f", RangeStart: 2, RangeEnd: 2}}
	if !slices.Equal(segments, expected) {
		t.Errorf("segments %v, want %v", segments, expected)
	}
}

func TestLocationHistory(t *testing.T) {
	repo := historyRepo(t)
	ctx := t.Context()
	for _, suffix := range []string{"", "/f"} {
		old, copyPath := "old"+suffix, "copy"+suffix
		for _, name := range []string{old, copyPath} {
			want := map[svn.Revnum]string{6: "/" + name}
			if name == copyPath {
				want = map[svn.Revnum]string{2: "/" + old, 3: "/" + old, 4: "/" + name, 5: "/" + name, 6: "/" + name}
			}
			for _, revs := range [][]svn.Revnum{historyRevs, {3, 6, 2}} {
				got, err := repo.GetLocations(ctx, name, 6, revs)
				mustHistory(t, err)
				expected := maps.Clone(want)
				maps.DeleteFunc(expected, func(r svn.Revnum, _ string) bool { return !slices.Contains(revs, r) })
				if !maps.Equal(got, expected) {
					t.Errorf("%s@6 %v: got %v, want %v", name, revs, got, expected)
				}
			}
		}
		for _, tc := range []struct {
			name            string
			peg, start, end svn.Revnum
			want            []ra.LocationSegment
		}{
			{copyPath, 6, 6, 0, []ra.LocationSegment{{Path: copyPath, RangeStart: 4, RangeEnd: 6}, {Path: old, RangeStart: 2, RangeEnd: 3}}},
			{copyPath, 5, 4, 3, []ra.LocationSegment{{Path: copyPath, RangeStart: 4, RangeEnd: 4}, {Path: old, RangeStart: 3, RangeEnd: 3}}},
			{copyPath, 4, 1, 0, nil},
			{old, 6, 6, 0, []ra.LocationSegment{{Path: old, RangeStart: 6, RangeEnd: 6}}},
			{old, 6, 4, 2, nil},
			{old, 4, 4, 0, []ra.LocationSegment{{Path: old, RangeStart: 2, RangeEnd: 4}}},
		} {
			var got []ra.LocationSegment
			err := repo.GetLocationSegments(ctx, tc.name, tc.peg, tc.start, tc.end, func(s ra.LocationSegment) error { got = append(got, s); return nil })
			mustHistory(t, err)
			if !slices.Equal(got, tc.want) {
				t.Errorf("%s@%d %d:%d: got %v, want %v", tc.name, tc.peg, tc.start, tc.end, got, tc.want)
			}
		}
	}
}
