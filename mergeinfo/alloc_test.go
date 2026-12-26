//go:build !race

package mergeinfo

import "testing"

// TestMergeinfoZeroAllocs guards zero-allocation fast paths on empty slices
// and already-normalized rangelists.
func TestMergeinfoZeroAllocs(t *testing.T) {
	norm := Rangelist{
		{Start: 0, End: 5, Inheritable: true},
		{Start: 7, End: 10, Inheritable: false},
	}
	for _, tc := range []struct {
		name string
		fn   func()
	}{
		{"Reverse_nil", func() { _ = Reverse(nil) }},
		{"Inheritable_nil", func() { _ = Inheritable(nil) }},
		{"normalizedView_noop", func() { _ = normalizedView(norm) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if allocs := testing.AllocsPerRun(100, tc.fn); allocs != 0 {
				t.Fatalf("%s allocated %.0f times/op, want 0", tc.name, allocs)
			}
		})
	}
}
