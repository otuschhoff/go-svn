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
		"Mon 13 May 2002 22:00:50.966679 (day 133, dst 1, gmt_off 010800)",
		"Sat 31 Dec 2005 18:30:00.123456 (day 365, dst 0, gmt_off -018000)",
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
