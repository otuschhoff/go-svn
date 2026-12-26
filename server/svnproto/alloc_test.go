//go:build !race

package svnproto

import "testing"

// TestSvnprotoZeroAllocs guards zero-allocation fast paths in foldUsername
// (already in target case) and propItems (empty map).
func TestSvnprotoZeroAllocs(t *testing.T) {
	for _, tc := range []struct {
		name string
		fn   func()
	}{
		{"foldUsername_lower_noop", func() { _ = foldUsername("alice", "lower") }},
		{"foldUsername_upper_noop", func() { _ = foldUsername("ALICE", "upper") }},
		{"propItems_empty", func() { _ = propItems(nil) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if allocs := testing.AllocsPerRun(100, tc.fn); allocs != 0 {
				t.Fatalf("%s allocated %.0f times/op, want 0", tc.name, allocs)
			}
		})
	}
}
