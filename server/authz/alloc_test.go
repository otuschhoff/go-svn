//go:build !race

package authz

import (
	"strings"
	"testing"
)

// TestAuthzZeroAllocs guards zero-allocation hot paths in canonical() and
// cached Authz.Check() lookups.
func TestAuthzZeroAllocs(t *testing.T) {
	model, err := Parse(strings.NewReader(`
[/]
* = r
[/trunk/private]
alice = rw
* =
`), nil)
	if err != nil {
		t.Fatal(err)
	}
	// Warm the filtered-tree cache and lookup scratch pool.
	if !model.Check("repo", "/trunk/private/file.go", "alice", Write) {
		t.Fatal("warm-up check failed")
	}

	for _, tc := range []struct {
		name string
		fn   func()
	}{
		{"canonical_valid", func() { _ = canonical("/trunk/private/sub/file.go") }},
		{"canonical_invalid", func() { _ = canonical("/trunk/../escape") }},
		{"check_cached_allow", func() { _ = model.Check("repo", "/trunk/private/file.go", "alice", Write) }},
		{"check_cached_deny", func() { _ = model.Check("repo", "/trunk/private/file.go", "bob", Read) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if allocs := testing.AllocsPerRun(100, tc.fn); allocs != 0 {
				t.Fatalf("%s allocated %.0f times/op, want 0", tc.name, allocs)
			}
		})
	}
}
