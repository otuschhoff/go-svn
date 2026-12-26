//go:build !race

package ralocal

import "testing"

func TestHotPathZeroAllocs(t *testing.T) {
	ctx := t.Context()
	rootSession := &Session{rootURL: "file:///repo", url: "file:///repo", base: ""}

	if allocs := testing.AllocsPerRun(100, func() {
		got, err := rootSession.joinPath("trunk/sub/README.txt")
		if err != nil || got != "trunk/sub/README.txt" {
			t.Fatalf("joinPath = %q, %v", got, err)
		}
	}); allocs != 0 {
		t.Fatalf("joinPath canonical root allocated %.1f objects, want 0", allocs)
	}

	if allocs := testing.AllocsPerRun(100, func() {
		got, err := rootSession.joinPath("")
		if err != nil || got != "" {
			t.Fatalf("joinPath empty = %q, %v", got, err)
		}
	}); allocs != 0 {
		t.Fatalf("joinPath empty allocated %.1f objects, want 0", allocs)
	}

	if allocs := testing.AllocsPerRun(100, func() {
		if !rootSession.lookupRead(ctx, "trunk/sub/README.txt") {
			t.Fatal("lookupRead returned false without authz")
		}
	}); allocs != 0 {
		t.Fatalf("lookupRead without authz allocated %.1f objects, want 0", allocs)
	}

	if allocs := testing.AllocsPerRun(100, func() {
		canonical, ok := inspectRelpath("trunk/sub/README.txt")
		if !canonical || !ok {
			t.Fatalf("inspectRelpath = %t, %t", canonical, ok)
		}
	}); allocs != 0 {
		t.Fatalf("inspectRelpath allocated %.1f objects, want 0", allocs)
	}

	if allocs := testing.AllocsPerRun(100, func() {
		rel, ok := relativeURL("file:///repo", "file:///repo/trunk/sub")
		if !ok || rel != "trunk/sub" {
			t.Fatalf("relativeURL = %q, %t", rel, ok)
		}
	}); allocs != 0 {
		t.Fatalf("relativeURL canonical child allocated %.1f objects, want 0", allocs)
	}
}
