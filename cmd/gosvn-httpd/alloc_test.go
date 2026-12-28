//go:build !race

package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRedirectHostAndPassthroughZeroAllocs(t *testing.T) {
	for _, host := range []string{
		"example.org",
		"svn.example.org:8080",
		"127.0.0.1:18080",
		"[::1]:8443",
		"[2001:db8:85a3::8a2e:370:7334]:443",
		"[::ffff:192.0.2.128]:8080",
		"bad/host",
		"example.org:notaport",
		"[1::2::3]",
		"[gggg::1]",
		"[::1",
		"[::1]extra",
		"[127.0.0.1]",
		"[fe80::1%25eth0]",
		"[::256.0.0.1]",
		"[1:2:3:4:5:6:7::8]",
	} {
		if allocs := testing.AllocsPerRun(100, func() {
			_ = validRedirectHost(host)
		}); allocs != 0 {
			t.Fatalf("validRedirectHost(%q) allocated %.1f objects, want 0", host, allocs)
		}
	}

	next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	h := redirects([]redirect{{From: "/old/", To: "/new/", Status: http.StatusMovedPermanently}}, next)
	req := httptest.NewRequest(http.MethodGet, "http://example.org/svn/repo/trunk", nil)
	var rw http.ResponseWriter
	if allocs := testing.AllocsPerRun(100, func() {
		h.ServeHTTP(rw, req)
	}); allocs != 0 {
		t.Fatalf("non-matching redirects allocated %.1f objects, want 0", allocs)
	}
}
