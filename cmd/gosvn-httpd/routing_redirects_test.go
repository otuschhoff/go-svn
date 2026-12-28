package main

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/server/dav"
)

func TestMountPrefixValidationWildcardAndDuplicateGuards(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	repoPath := filepath.Join(dir, "repo")
	if _, err := repos.Create(t.Context(), repoPath, repos.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	// Nil guards never panic.
	if err := mountPrefix(nil, "/svn", http.NotFoundHandler()); err == nil {
		t.Fatal("expected nil mux error")
	}
	if err := mountPrefix(http.NewServeMux(), "/svn", nil); err == nil {
		t.Fatal("expected nil handler error")
	}

	// Malformed prefixes — including "//", Go 1.22+ ServeMux wildcards ("{x}",
	// "{$}"), spaces, queries, fragments, backslashes, and traversals — must
	// return clean errors instead of panicking in ServeMux.Handle.
	for _, bad := range []string{
		"//",
		"//svn",
		"svn",
		"/svn//sub",
		"/svn/../sub",
		"/svn/.",
		"/{wild}",
		"/{bad",
		"/svn/{repo}",
		"/svn/{$}",
		"/$bad",
		"/svn /other",
		"/svn?x=1",
		"/svn#frag",
		`/svn\sub`,
		"/svn/\x00bad",
		"/svn/\u0085bad",
		"/svn/\u009fbad",
		"/svn/\u00a0bad",
		"/svn/\xff",
	} {
		if err := mountPrefix(http.NewServeMux(), bad, http.NotFoundHandler()); err == nil {
			t.Errorf("mountPrefix(%q) = nil, want error", bad)
		}
		// Single-mount mode must validate MountPath identically!
		opts := options{base: dav.Handler{RootPath: repoPath, MountPath: bad}}
		if _, err := opts.handler(); err == nil {
			t.Errorf("single-mount options.handler(MountPath=%q) = nil, want error", bad)
		}
	}

	// Invalid ^/ authz path in single-mount mode (including invalid UTF-8 and
	// Unicode C1 controls such as U+0085) is rejected upfront, while literal FSFS
	// backslashes (such as ^/policy\..\rules) remain valid on every OS.
	for _, badAuthz := range []string{"^/", "^/../secret", "^/a//b", "bad\npath", "^/policy\u0085", "^/policy\xff"} {
		opts := options{base: dav.Handler{RootPath: repoPath, MountPath: "/svn", AuthzFile: badAuthz}}
		if _, err := opts.handler(); err == nil {
			t.Errorf("single-mount options.handler(AuthzFile=%q) = nil, want error", badAuthz)
		}
	}
	backslashAuthzOpts := options{base: dav.Handler{RootPath: repoPath, MountPath: "/svn", AuthzFile: `^/policy\..\rules`}}
	if _, err := backslashAuthzOpts.handler(); err != nil {
		t.Fatalf("literal FSFS backslash authz path rejected: %v", err)
	}
	backslashJSON := filepath.Join(dir, "backslash-authz.json")
	if err := os.WriteFile(backslashJSON, []byte(`{"Locations":[{"Prefix":"/pub","Parent":"`+filepath.ToSlash(dir)+`","Mode":"anonymous","AuthzFile":"^/policy\\..\\rules"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := configure(backslashJSON, dav.Handler{}, "", func(string, http.Handler) error { return nil }, http.NewServeMux()); err != nil {
		t.Fatalf("JSON location literal FSFS backslash authz path rejected: %v", err)
	}

	// Duplicate mounts across CLI flags (/svn vs /svn/, or "" vs "/") must
	// return an error rather than panicking in http.ServeMux.Handle.
	for _, dupOpts := range []options{
		{
			base:      dav.Handler{RootPath: repoPath, MountPath: "/svn"},
			locations: []string{"/svn/=repo:" + repoPath},
		},
		{
			base:      dav.Handler{RootPath: repoPath, MountPath: ""},
			locations: []string{"/=repo:" + repoPath},
		},
		{
			locations: []string{"/a=repo:" + repoPath, "/a=parent:" + dir},
		},
	} {
		if _, err := dupOpts.handler(); err == nil {
			t.Fatalf("duplicate mount options (%+v) = nil, want duplicate mount error", dupOpts)
		}
	}

	// Malformed --location specs (missing '=', missing ':', whitespace dir) fail cleanly.
	for _, badSpec := range []string{
		"/svn",
		"/svn=repo",
		"/svn=repo:   ",
		"svn=repo:" + repoPath,
		"/{wild}=repo:" + repoPath,
	} {
		if _, err := parseLocation(dav.Handler{}, badSpec); err == nil {
			t.Errorf("parseLocation(%q) = nil, want error", badSpec)
		}
	}
}

func TestRedirects307And308EncodedSlashesOpenRedirectAndPlainOptions(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// 1. 307 and 308 redirects preserve path suffix, query, and TLS scheme,
	//    while len(rules) == 0 bypasses wrapper allocation.
	sentinel := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	})
	if got := redirects(nil, sentinel); got == nil {
		t.Fatal("redirects(nil, sentinel) returned nil")
	}

	cfg307 := filepath.Join(dir, "redir307.json")
	if err := os.WriteFile(cfg307, []byte(`{
		"Redirects": [
			{"From": "/v1/", "To": "/v2/", "Status": 307},
			{"From": "/perm/", "To": "/", "Status": 308}
		]
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	h, err := configure(cfg307, dav.Handler{}, "", func(string, http.Handler) error { return nil }, sentinel)
	if err != nil {
		t.Fatalf("configure 307/308 redirects: %v", err)
	}

	r307 := httptest.NewRequest("PROPFIND", "https://[::1]:8443/v1/repo/trunk?p=1", nil)
	w307 := httptest.NewRecorder()
	h.ServeHTTP(w307, r307)
	if w307.Code != http.StatusTemporaryRedirect || w307.Header().Get("Location") != "https://[::1]:8443/v2/repo/trunk?p=1" {
		t.Fatalf("307 redirect = (%d, %q)", w307.Code, w307.Header().Get("Location"))
	}

	// Literal backslash filenames in repository suffix components (e.g. c:%5Chi)
	// must redirect cleanly with %5C preserved in Location.
	rBackslash := httptest.NewRequest(http.MethodGet, "http://example.org/v1/repo/c:%5Chi", nil)
	wBackslash := httptest.NewRecorder()
	h.ServeHTTP(wBackslash, rBackslash)
	if wBackslash.Code != http.StatusTemporaryRedirect || wBackslash.Header().Get("Location") != "http://example.org/v2/repo/c:%5Chi" {
		t.Fatalf("backslash filename redirect = (%d, %q), want (307, http://example.org/v2/repo/c:%%5Chi)", wBackslash.Code, wBackslash.Header().Get("Location"))
	}

	// Unicode C1 control characters (U+0085) in request suffix are rejected with 400.
	rC1 := httptest.NewRequest(http.MethodGet, "http://example.org/v1/repo/%C2%85bad", nil)
	wC1 := httptest.NewRecorder()
	h.ServeHTTP(wC1, rC1)
	if wC1.Code != http.StatusBadRequest {
		t.Fatalf("C1 control suffix redirect = %d, want 400", wC1.Code)
	}

	// Open-redirect guard when To="/" and request suffix begins with "/" or "\"
	// ("/perm//evil.example/repo" or "/perm/%5Cevil.example/repo")!
	for _, openSuffix := range []string{"/perm//evil.example/repo", "/perm/%5cevil.example/repo", "/perm/%5Cevil.example/repo"} {
		rOpen := httptest.NewRequest(http.MethodGet, "http://example.org"+openSuffix, nil)
		wOpen := httptest.NewRecorder()
		h.ServeHTTP(wOpen, rOpen)
		if wOpen.Code != http.StatusBadRequest {
			t.Fatalf("protocol-relative/backslash suffix %q redirect = %d (%q), want 400", openSuffix, wOpen.Code, wOpen.Header().Get("Location"))
		}
	}

	// Encoded slash (%2f / %2F) under redirect prefix returns 404 (AllowEncodedSlashes Off).
	for _, esc := range []string{"/v1/repo%2ftrunk", "/v1/repo%2Ftrunk"} {
		rEsc := httptest.NewRequest(http.MethodGet, "http://example.org"+esc, nil)
		wEsc := httptest.NewRecorder()
		h.ServeHTTP(wEsc, rEsc)
		if wEsc.Code != http.StatusNotFound {
			t.Fatalf("encoded slash %q status = %d, want 404", esc, wEsc.Code)
		}
	}

	// Invalid redirect rules in JSON config are rejected at startup.
	for _, badRule := range []string{
		`{"Redirects":[{"From":"/a/","To":"/b/","Status":200}]}`,
		`{"Redirects":[{"From":"//a/","To":"/b/","Status":301}]}`,
		`{"Redirects":[{"From":"/a/../b","To":"/c/","Status":301}]}`,
		`{"Redirects":[{"From":"/a/","To":"/b?x=1","Status":301}]}`,
		`{"Redirects":[{"From":"/a/","To":"/b#frag","Status":301}]}`,
		`{"Redirects":[{"From":"/a/","To":"/b\n","Status":301}]}`,
	} {
		badFile := filepath.Join(t.TempDir(), "bad.json")
		if err := os.WriteFile(badFile, []byte(badRule), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := configure(badFile, dav.Handler{}, "", func(string, http.Handler) error { return nil }, sentinel); err == nil {
			t.Fatalf("configure(%s) = nil, want error", badRule)
		}
	}

	// Valid and invalid Host headers in validRedirectHost.
	for _, goodHost := range []string{"example.org", "example.org:8080", "127.0.0.1:18080", "[::1]", "[::1]:8443"} {
		if !validRedirectHost(goodHost) {
			t.Errorf("validRedirectHost(%q) = false, want true", goodHost)
		}
	}
	for _, badHost := range []string{"", ":8080", "example.org:abc", "[::1", "[::1]extra", "[fe80::1%25eth0]", "example.org#frag", "user:pw@example.org"} {
		if validRedirectHost(badHost) {
			t.Errorf("validRedirectHost(%q) = true, want false", badHost)
		}
	}

	// plain handler explicitly writes 200 OK and Content-Length: 0 on OPTIONS.
	wPlain := httptest.NewRecorder()
	plain(wPlain, httptest.NewRequest(http.MethodOptions, "/web", nil))
	if wPlain.Code != http.StatusOK || wPlain.Header().Get("Allow") != plainAllowHeader || wPlain.Header().Get("Content-Length") != "0" {
		t.Fatalf("plain OPTIONS = (%d, %v)", wPlain.Code, wPlain.Header())
	}
}

func TestIPv6HostLiteralParityWithNetip(t *testing.T) {
	t.Parallel()
	literals := []string{
		"",
		":",
		"::",
		":::",
		"::1",
		"1::",
		":1::2",
		"1::2:",
		"1:::2",
		"1::2::3",
		"2001:db8:85a3::8a2e:370:7334",
		"2001:0db8:85a3:0000:0000:8a2e:0370:7334",
		"1:2:3:4:5:6:7:8",
		"1:2:3:4:5:6:7:8:9",
		"1:2:3:4:5:6:7",
		"1:2:3:4:5:6:7::8",
		"1:2:3:4:5:6::8",
		"12345::1",
		"gggg::1",
		"::ffff:192.0.2.128",
		"::192.0.2.128",
		"0:0:0:0:0:ffff:192.0.2.128",
		"1:2:3:4:5::192.0.2.128",
		"1:2:3:4:5:6::192.0.2.128",
		"192.0.2.128::",
		"192.0.2.128::1",
		"192.0.2.128",
		"::01.2.3.4",
		"::256.0.0.1",
		"::1.2.3",
		"::1.2.3.4.5",
		"::1.2.3.",
		"fe80::1%eth0",
		"fe80::1%25eth0",
		strings.Repeat("ffff:", 10) + "1",
	}
	for _, lit := range literals {
		addr, err := netip.ParseAddr(lit)
		want := err == nil && addr.Is6() && addr.Zone() == ""
		if got := isValidIPv6HostLiteral(lit); got != want {
			t.Errorf("isValidIPv6HostLiteral(%q) = %v, netip oracle want %v", lit, got, want)
		}
		if gotHost := validRedirectHost("[" + lit + "]:8443"); gotHost != want {
			t.Errorf("validRedirectHost(\"[%s]:8443\") = %v, want %v", lit, gotHost, want)
		}
	}
}
