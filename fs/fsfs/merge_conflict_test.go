package fsfs

import (
	"testing"

	"github.com/otuschhoff/go-svn/fs"
)

func TestConflictPathSkipsNonStructuralAncestors(t *testing.T) {
	local := map[string]fs.PathChange{
		"/a":     {Kind: fs.ChangeReplace},
		"/a/b":   {Kind: fs.ChangeModify},
		"/a/b/c": {Kind: fs.ChangeReset},
	}
	upstream := fs.PathChange{Kind: fs.ChangeAdd}
	if got := conflictPath(local, changedParents(local), "/a/b/c/d", upstream); got != "/a" {
		t.Fatalf("conflicting ancestor = %q, want /a", got)
	}
	delete(local, "/a")
	if got := conflictPath(local, changedParents(local), "/a/b/c/d", upstream); got != "" {
		t.Fatalf("unexpected conflict at %q", got)
	}
}
