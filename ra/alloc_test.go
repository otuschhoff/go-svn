//go:build !race

package ra

import "testing"

func TestRedactURLZeroAllocsWithoutPassword(t *testing.T) {
	inputs := []string{
		"https://example.com/svn/repo/trunk",
		"http://example.com?x=a:b@c",
		"http://example.com:?x=a@b",
		"http://example.com:8080?x=a@b",
		"svn://example.com:3690?x=a@b",
		"http://[::1]?x=a:b@c",
		"http://[::1]:?x=a:b@c",
		"http://[::1]:8080?x=a:b@c",
		"urn:foo://a:b@c",
		"http://alice@example.com/svn/repo?x=a:b@c",
		"file:///var/svn/repos/project",
	}
	for _, raw := range inputs {
		allocs := testing.AllocsPerRun(100, func() {
			if got := RedactURL(raw); got != raw {
				t.Fatalf("RedactURL(%q) = %q", raw, got)
			}
		})
		if allocs != 0 {
			t.Fatalf("RedactURL(%q) allocated %.1f objects, want 0", raw, allocs)
		}
	}

	for _, cleanURL := range []string{
		"https://example.com/svn/repo/trunk",
		"file:///var/svn/repos/project",
	} {
		allocs := testing.AllocsPerRun(100, func() {
			if got := SanitizeURL(cleanURL); got != cleanURL {
				t.Fatalf("SanitizeURL(%q) = %q", cleanURL, got)
			}
		})
		if allocs != 0 {
			t.Fatalf("SanitizeURL(%q) allocated %.1f objects, want 0", cleanURL, allocs)
		}
	}
}
