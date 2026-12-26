//go:build !race

package svnproto

import (
	"errors"
	"testing"
)

// TestSvnprotoZeroAllocs guards zero-allocation fast paths in foldUsername
// (already in target case), propItems (empty map), and boundedSVNError on
// wide multi-errors.
func TestSvnprotoZeroAllocs(t *testing.T) {
	wideChildren := make([]error, 100000)
	dummy := errors.New("dummy")
	for i := range wideChildren {
		wideChildren[i] = dummy
	}
	wideErr := &wideMultiError{children: wideChildren}

	for _, tc := range []struct {
		name string
		fn   func()
	}{
		{"foldUsername_lower_noop", func() { _ = foldUsername("alice", "lower") }},
		{"foldUsername_upper_noop", func() { _ = foldUsername("ALICE", "upper") }},
		{"propItems_empty", func() { _ = propItems(nil) }},
		{"boundedSVNError_wide_multi", func() { _, _ = boundedSVNError(wideErr) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if allocs := testing.AllocsPerRun(100, tc.fn); allocs != 0 {
				t.Fatalf("%s allocated %.0f times/op, want 0", tc.name, allocs)
			}
		})
	}
}
