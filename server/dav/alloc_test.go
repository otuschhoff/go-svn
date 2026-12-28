//go:build !race

package dav

import "testing"

func TestDAVHelpersZeroAllocs(t *testing.T) {
	inmHeaders := []string{`"1//old", W/"4//trunk/a,b.txt", "9//other"`}
	for _, tc := range []struct {
		name string
		fn   func()
	}{
		{"valid_host_dns", func() { _ = validHTTPRequestHost("svn.example.org:8443") }},
		{"valid_host_ipv6", func() { _ = validHTTPRequestHost("[2001:db8::1]:8443") }},
		{"valid_host_ipv4_mapped", func() { _ = validHTTPRequestHost("[::ffff:192.0.2.128]:8080") }},
		{"invalid_host_ipv6", func() { _ = validHTTPRequestHost("[1::2::3]:8443") }},
		{"invalid_host_userinfo", func() { _ = validHTTPRequestHost("alice:pw@example.org") }},
		{"if_none_match_hit_quoted_comma", func() { _ = ifNoneMatchMatches(inmHeaders, `"4//trunk/a,b.txt"`) }},
		{"if_none_match_miss", func() { _ = ifNoneMatchMatches(inmHeaders, `"5//trunk/a,b.txt"`) }},
		{"if_none_match_star", func() { _ = ifNoneMatchMatches([]string{" * "}, `W/"4//trunk"`) }},
		{"parse_svn_atol_rev", func() { _ = parseSVNAtolRev("  +12345xyz") }},
		{"escape_clean_ascii", func() { _ = escape("/basic/!svn/rvr/4/trunk/README.txt") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if allocs := testing.AllocsPerRun(100, tc.fn); allocs != 0 {
				t.Fatalf("%s allocated %.1f objects/op, want 0", tc.name, allocs)
			}
		})
	}
}
