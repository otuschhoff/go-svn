package inmem

import (
	"context"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

func TestChangePropsEmptyAndDeleted(t *testing.T) {
	old := svn.Props{"removed": nil, "same": {}}
	current := svn.Props{"added": nil, "same": nil}
	got := make(svn.Props)
	err := changeProps(t.Context(), func(_ context.Context, name string, value []byte) error {
		got[name] = value
		return nil
	}, old, current)
	if err != nil {
		t.Fatal(err)
	}
	if removed, ok := got["removed"]; !ok || removed != nil || got["added"] == nil || len(got["added"]) != 0 || len(got) != 2 {
		t.Fatalf("property changes = %#v", got)
	}
}
