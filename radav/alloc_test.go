//go:build !race

package radav

import "testing"

func TestRelpathValidationZeroAllocs(t *testing.T) {
	for _, rel := range []string{"", "README.txt", "trunk/sub/file.go"} {
		if allocs := testing.AllocsPerRun(100, func() {
			if err := validateRelpath(rel); err != nil {
				t.Fatalf("validateRelpath(%q) = %v", rel, err)
			}
		}); allocs != 0 {
			t.Fatalf("validateRelpath(%q) allocated %.1f objects, want 0", rel, allocs)
		}
	}
}
