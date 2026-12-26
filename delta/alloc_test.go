//go:build !race

package delta

import "testing"

// TestApplyWindowIntoZeroAllocs guards the pre-sized ApplyWindowInto hot path
// against accidental heap allocation regressions.
func TestApplyWindowIntoZeroAllocs(t *testing.T) {
	source := []byte("abcdefghijklmnopqrstuvwxyz0123456789")
	win := Window{
		SourceOffset: 0,
		SourceLength: len(source),
		TargetLength: 26,
		Ops: []Op{
			{Kind: OpSource, Offset: 0, Length: 10},
			{Kind: OpNew, Offset: 0, Length: 6},
			{Kind: OpTarget, Offset: 0, Length: 10},
		},
		NewData: []byte("012345"),
	}
	dst := make([]byte, 0, win.TargetLength)
	allocs := testing.AllocsPerRun(100, func() {
		var err error
		dst, err = ApplyWindowInto(dst[:0], source, win)
		if err != nil {
			t.Fatal(err)
		}
	})
	if allocs != 0 {
		t.Fatalf("ApplyWindowInto allocated %.0f times/op, want 0", allocs)
	}
}
