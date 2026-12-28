//go:build !race

package path

import "testing"

// TestPathIsCanonicalZeroAllocs guards canonical-path predicate hot paths
// against accidental heap allocations.
func TestPathIsCanonicalZeroAllocs(t *testing.T) {
	cases := []struct {
		name string
		fn   func()
	}{
		{"RelpathIsCanonical", func() { _ = RelpathIsCanonical("trunk/sub/file.go") }},
		{"FspathIsCanonical", func() { _ = FspathIsCanonical("/trunk/sub/file.go") }},
		{"URIIsCanonical", func() { _ = URIIsCanonical("https://example.com/svn/repo/trunk") }},
		{"URIIsCanonical_UserHost", func() { _ = URIIsCanonical("svn+ssh://alice@example.com/repo/trunk") }},
		{"URIIsCanonical_PercentEscaped", func() { _ = URIIsCanonical("https://example.com/svn/dir/with%20space/%25%23") }},
		{"DirentIsCanonical_WindowsDrive", func() { _ = direntIsCanonical("C:/folder/subfolder/file.go", true) }},
		{"DirentIsCanonical_WindowsUNC", func() { _ = direntIsCanonical("//server/share/folder/file.go", true) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if allocs := testing.AllocsPerRun(100, tc.fn); allocs != 0 {
				t.Fatalf("%s allocated %.0f times/op, want 0", tc.name, allocs)
			}
		})
	}
}
