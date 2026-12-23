package repos

import (
	"testing"

	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

func TestInterestingMerge(t *testing.T) {
	natural := []ra.LocationSegment{
		{RangeStart: 1, RangeEnd: 5, Path: "/a"},
		{RangeStart: 4, RangeEnd: 9, Path: "/b"},
		{RangeStart: 4, RangeEnd: 9, Path: "/c"},
	}
	changed := func(names ...string) map[string]fs.PathChange {
		changes := map[string]fs.PathChange{}
		for _, name := range names {
			changes[name] = fs.PathChange{}
		}
		return changes
	}
	for _, tc := range []struct {
		name    string
		rev     svn.Revnum
		changes map[string]fs.PathChange
		want    bool
	}{
		{"no changes", 1, changed(), false},
		{"no segment", 10, changed("/a/f"), true},
		{"one segment, inside", 2, changed("/a", "/a/f"), false},
		{"one segment, outside", 2, changed("/a/f", "/b/f"), true},
		{"several segments, inside", 4, changed("/a/f", "/b/f", "/c"), false},
		{"several segments, outside", 4, changed("/a/f", "/d"), true},
	} {
		if got := interestingMerge(tc.rev, tc.changes, natural); got != tc.want {
			t.Errorf("%s: got %v", tc.name, got)
		}
	}
}
