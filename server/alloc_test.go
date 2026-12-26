//go:build !race

package server

import "testing"

// TestServerZeroAllocs guards zero-allocation URL password redaction when no
// password is present (the common case on every svn:// open and reparent).
func TestServerZeroAllocs(t *testing.T) {
	for _, tc := range []struct {
		name, url string
	}{
		{"plain_svn", "svn://example.com/repo/trunk"},
		{"ssh_user_no_pass", "svn+ssh://alice@example.com/repo/trunk"},
		{"query_colon_at_no_pass", "http://example.com?filter=a:b@c"},
		{"ipv6_query_at_no_pass", "http://[::1]?x=a@b"},
		{"svn_ipv6_user_only", "svn://alice@[::1]?x=a@b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if allocs := testing.AllocsPerRun(100, func() { _ = RedactURLPassword(tc.url) }); allocs != 0 {
				t.Fatalf("%s allocated %.0f times/op, want 0", tc.name, allocs)
			}
		})
	}
}
