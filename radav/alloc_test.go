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
	for _, ts := range []string{
		"2024-06-08T13:06:14.897123Z",
		"2016-12-31T23:59:60.000000Z",
		"2020-01-02T00:00:00.000000Z\n",
	} {
		if allocs := testing.AllocsPerRun(100, func() {
			if _, ok := parseDAVTimestamp(ts); !ok {
				t.Fatalf("parseDAVTimestamp(%q) failed", ts)
			}
		}); allocs != 0 {
			t.Fatalf("parseDAVTimestamp(%q) allocated %.1f objects, want 0", ts, allocs)
		}
	}
}
