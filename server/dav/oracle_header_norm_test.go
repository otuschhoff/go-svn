package dav

import (
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/radav/davxml"
)

// normalizeIntentionalGoDAVHeaders verifies gosvn-httpd's documented HTTP
// hardening and RFC 9110 §9.3.2 headers on non-SVN raw GET/HEAD 200 responses,
// then strips only the headers that stock Apache httpd + mod_dav_svn +
// mod_deflate omits by design (documented in docs/conformance.md) before
// verbatim header equality checks.
func normalizeIntentionalGoDAVHeaders(method string, status int, gotHeaders, wantHeaders http.Header) error {
	if (method != http.MethodGet && method != http.MethodHead) ||
		status != http.StatusOK ||
		gotHeaders.Get(httpHeaderContentType) == davxml.Svndiff {
		return nil
	}
	if got := gotHeaders.Values("Content-Security-Policy"); !slices.Equal(got, []string{"sandbox"}) {
		return fmt.Errorf("Content-Security-Policy = %q on Go %s response, want [%q]", got, method, "sandbox")
	}
	if got := gotHeaders.Values("X-Content-Type-Options"); !slices.Equal(got, []string{"nosniff"}) {
		return fmt.Errorf("X-Content-Type-Options = %q on Go %s response, want [%q]", got, method, "nosniff")
	}
	if len(wantHeaders.Values("Content-Security-Policy")) == 0 {
		gotHeaders.Del("Content-Security-Policy")
	}
	if len(wantHeaders.Values("X-Content-Type-Options")) == 0 {
		gotHeaders.Del("X-Content-Type-Options")
	}

	// RFC 9110 §9.3.2 requires HEAD to carry the same cache-key Vary header as
	// GET for compressible text/* payloads, whereas Apache mod_dav returns DONE
	// on header_only requests before mod_deflate's output body filter runs.
	// Inspect all Vary header values so extra lines (e.g. Vary: Origin) are
	// never masked by Del before the Apache DeepEqual comparison.
	if method == http.MethodHead && strings.HasPrefix(gotHeaders.Get(httpHeaderContentType), "text/") {
		if got := gotHeaders.Values(httpHeaderVary); !slices.Equal(got, []string{httpEncodingAccept}) {
			return fmt.Errorf("HEAD text/* Vary = %q on Go response, want [%q]", got, httpEncodingAccept)
		}
		if len(wantHeaders.Values(httpHeaderVary)) == 0 {
			gotHeaders.Del(httpHeaderVary)
		}
	}
	return nil
}

func TestNormalizeIntentionalGoDAVHeaders(t *testing.T) {
	t.Parallel()

	t.Run("head-text-plain-normalizes-vary-and-security-headers", func(t *testing.T) {
		t.Parallel()
		want := http.Header{
			"Accept-Ranges":  []string{"bytes"},
			"Cache-Control":  []string{"max-age=604800"},
			"Content-Length": []string{"27"},
			"Content-Type":   []string{"text/plain"},
			"Etag":           []string{`"3//trunk/README.txt"`},
		}
		got := want.Clone()
		got.Set("Content-Security-Policy", "sandbox")
		got.Set("X-Content-Type-Options", "nosniff")
		got.Set("Vary", "Accept-Encoding")

		if err := normalizeIntentionalGoDAVHeaders(http.MethodHead, http.StatusOK, got, want); err != nil {
			t.Fatalf("normalizeIntentionalGoDAVHeaders: %v", err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("after normalization:\ngot:  %+v\nwant: %+v", got, want)
		}
	})

	t.Run("head-text-missing-or-wrong-vary-rejected", func(t *testing.T) {
		t.Parallel()
		for _, badVary := range [][]string{
			nil,
			{"Origin"},
			{"Accept-Encoding, Origin"},
			{"Accept-Encoding", "Origin"},
			{"Accept-Encoding", "Accept-Encoding"},
		} {
			got := http.Header{
				"Content-Type":            []string{"text/plain"},
				"Content-Security-Policy": []string{"sandbox"},
				"X-Content-Type-Options":  []string{"nosniff"},
			}
			for _, v := range badVary {
				got.Add("Vary", v)
			}
			if err := normalizeIntentionalGoDAVHeaders(http.MethodHead, http.StatusOK, got, http.Header{}); err == nil {
				t.Fatalf("bad Vary %q on HEAD text/plain unexpectedly succeeded", badVary)
			}
		}
	})

	t.Run("get-text-does-not-strip-vary-mismatch", func(t *testing.T) {
		t.Parallel()
		want := http.Header{"Content-Type": []string{"text/plain"}}
		got := http.Header{
			"Content-Type":            []string{"text/plain"},
			"Content-Security-Policy": []string{"sandbox"},
			"X-Content-Type-Options":  []string{"nosniff"},
			"Vary":                    []string{"Accept-Encoding"},
		}
		if err := normalizeIntentionalGoDAVHeaders(http.MethodGet, http.StatusOK, got, want); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.Get("Vary") != "Accept-Encoding" {
			t.Fatalf("GET Vary was stripped: %+v", got)
		}
	})

	t.Run("head-binary-preserves-unexpected-vary-for-deep-equal-failure", func(t *testing.T) {
		t.Parallel()
		want := http.Header{"Content-Type": []string{"application/octet-stream"}}
		got := http.Header{
			"Content-Type":            []string{"application/octet-stream"},
			"Content-Security-Policy": []string{"sandbox"},
			"X-Content-Type-Options":  []string{"nosniff"},
			"Vary":                    []string{"Accept-Encoding"},
		}
		if err := normalizeIntentionalGoDAVHeaders(http.MethodHead, http.StatusOK, got, want); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.Get("Vary") != "Accept-Encoding" {
			t.Fatalf("binary HEAD Vary should remain unstripped so DeepEqual catches it: %+v", got)
		}
	})

	t.Run("missing-security-headers-fail-closed", func(t *testing.T) {
		t.Parallel()
		noCSP := http.Header{
			"Content-Type":           []string{"text/plain"},
			"X-Content-Type-Options": []string{"nosniff"},
		}
		if err := normalizeIntentionalGoDAVHeaders(http.MethodGet, http.StatusOK, noCSP, http.Header{}); err == nil {
			t.Fatal("missing Content-Security-Policy unexpectedly succeeded")
		}
		noNosniff := http.Header{
			"Content-Type":            []string{"text/plain"},
			"Content-Security-Policy": []string{"sandbox"},
		}
		if err := normalizeIntentionalGoDAVHeaders(http.MethodGet, http.StatusOK, noNosniff, http.Header{}); err == nil {
			t.Fatal("missing X-Content-Type-Options unexpectedly succeeded")
		}
	})

	t.Run("svndiff-and-non-200-untouched", func(t *testing.T) {
		t.Parallel()
		svndiffHdr := http.Header{"Content-Type": []string{davxml.Svndiff}}
		if err := normalizeIntentionalGoDAVHeaders(http.MethodGet, http.StatusOK, svndiffHdr, http.Header{}); err != nil {
			t.Fatalf("svndiff response unexpectedly failed: %v", err)
		}
		notFoundHdr := http.Header{"Content-Type": []string{"text/html; charset=UTF-8"}}
		if err := normalizeIntentionalGoDAVHeaders(http.MethodHead, http.StatusNotFound, notFoundHdr, http.Header{}); err != nil {
			t.Fatalf("404 response unexpectedly failed: %v", err)
		}
	})
}
