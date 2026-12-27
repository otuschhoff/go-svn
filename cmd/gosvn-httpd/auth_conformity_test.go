package main

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/server/dav"
	"github.com/otuschhoff/go-svn/server/userdb"
)

func TestBasicAuthLimitExceptMethodsAndHeaderEdgeCases(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	root := filepath.Join(dir, "repo")
	if _, err := repos.Create(t.Context(), root, repos.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	rules := filepath.Join(dir, "authz")
	if err := os.WriteFile(rules, []byte("[/]\n* = rw\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	const sha = "{SHA}W6ph5Mm5Pz8GgiULbPgzG37mj9g=" // "password"
	// Include a malformed empty-username entry (":hash") and control-char user
	// to prove neither can ever authenticate or masquerade as $anonymous.
	htpasswd := "alice:" + sha + "\n:" + sha + "\nbad\x07user:" + sha + "\n"
	handler := basicWithVerifier(dav.Handler{RootPath: root, AuthzFile: rules}, userdb.HTPasswdFile(htpasswd), false)

	// 1. Apache davautocheck.sh <LimitExcept GET PROPFIND OPTIONS REPORT>:
	//    GET, HEAD, PROPFIND, OPTIONS, REPORT allow anonymous reads; MOVE, TRACE,
	//    PATCH, and all WebDAV write methods MUST challenge with 401 + HTML body.
	for _, readMethod := range []string{http.MethodGet, http.MethodHead, http.MethodOptions} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(readMethod, "/", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("anonymous %s status = %d, want 200", readMethod, rec.Code)
		}
	}
	for _, blockedMethod := range []string{
		"MOVE", "MKACTIVITY", "CHECKOUT", http.MethodPost, http.MethodPut,
		"MKCOL", http.MethodDelete, "COPY", "PROPPATCH", "MERGE", "LOCK", "UNLOCK",
		http.MethodTrace, http.MethodPatch,
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(blockedMethod, "/", nil))
		if rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") != realm {
			t.Fatalf("anonymous %s = (%d, %v), want 401 with challenge", blockedMethod, rec.Code, rec.Header())
		}
		if !strings.Contains(rec.Body.String(), "401 Unauthorized") || strings.Contains(rec.Body.String(), "403 Forbidden") {
			t.Fatalf("anonymous %s 401 body = %q, want 401 HTML body", blockedMethod, rec.Body.String())
		}
	}

	// 2. Multiple Authorization headers (including empty first Authorization
	//    followed by Basic credentials) or single empty Authorization header
	//    must NOT bypass authentication as anonymous.
	validBasic := "Basic " + base64.StdEncoding.EncodeToString([]byte("alice:password"))
	for _, tc := range []struct {
		name    string
		headers []string
	}{
		{"single empty Authorization header", []string{""}},
		{"empty then valid Basic", []string{"", validBasic}},
		{"valid then invalid Basic", []string{validBasic, "Basic Ym9iOndyb25n"}},
		{"two identical valid Basic headers", []string{validBasic, validBasic}},
		{"empty username :password", []string{"Basic " + base64.StdEncoding.EncodeToString([]byte(":password"))}},
		{"control char username", []string{"Basic " + base64.StdEncoding.EncodeToString([]byte("bad\x07user:password"))}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, m := range []string{http.MethodGet, http.MethodHead, "MKACTIVITY"} {
				req := httptest.NewRequest(m, "/", nil)
				for _, hVal := range tc.headers {
					req.Header.Add("Authorization", hVal)
				}
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				if rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") != realm {
					t.Fatalf("%s (%s) = (%d, %v), want 401", tc.name, m, rec.Code, rec.Header())
				}
				if m == http.MethodHead && rec.Body.Len() != 0 {
					t.Fatalf("HEAD 401 must have empty body, got %q", rec.Body.String())
				}
				if m != http.MethodHead && !strings.Contains(rec.Body.String(), "401 Unauthorized") {
					t.Fatalf("%s (%s) body = %q, want 401 HTML", tc.name, m, rec.Body.String())
				}
			}
		})
	}
}

func TestChallengeRewrites403BodyTo401AndHandlesHEADAndSignature(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	root := filepath.Join(dir, "repo")
	if _, err := repos.Create(t.Context(), root, repos.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	rules := filepath.Join(dir, "authz")
	if err := os.WriteFile(rules, []byte("[/]\nalice = rw\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	verify := userdb.HTPasswdFile("alice:{SHA}W6ph5Mm5Pz8GgiULbPgzG37mj9g=\n")

	for _, hideSig := range []bool{false, true} {
		h := basicWithVerifier(dav.Handler{RootPath: root, AuthzFile: rules, HideSignature: hideSig}, verify, false)

		// Anonymous GET denied by authz must return 401 with a 401 HTML body
		// (never a mismatched 403 Forbidden HTML body!).
		getRec := httptest.NewRecorder()
		h.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/", nil))
		if getRec.Code != http.StatusUnauthorized || getRec.Header().Get("WWW-Authenticate") != realm {
			t.Fatalf("hideSig=%v GET status=%d headers=%v", hideSig, getRec.Code, getRec.Header())
		}
		body := getRec.Body.String()
		if !strings.Contains(body, "401 Unauthorized") || strings.Contains(body, "403 Forbidden") {
			t.Fatalf("hideSig=%v GET 401 body=%q", hideSig, body)
		}
		if strings.Contains(body, "<hr>") == hideSig {
			t.Fatalf("hideSig=%v unexpected <hr> presence in %q", hideSig, body)
		}

		// Anonymous HEAD denied by authz must return 401 with empty body.
		headRec := httptest.NewRecorder()
		h.ServeHTTP(headRec, httptest.NewRequest(http.MethodHead, "/", nil))
		if headRec.Code != http.StatusUnauthorized || headRec.Body.Len() != 0 {
			t.Fatalf("hideSig=%v HEAD 401 code=%d body=%q", hideSig, headRec.Code, headRec.Body.String())
		}
	}

	// Duplicate WriteHeader calls on challenge/unauthorizedBodyAdapter are idempotent.
	rec := httptest.NewRecorder()
	cw := challenge{&unauthorizedBodyAdapter{ResponseWriter: rec, method: http.MethodGet}}
	cw.WriteHeader(http.StatusForbidden)
	cw.WriteHeader(http.StatusOK)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("duplicate WriteHeader code = %d, want 401", rec.Code)
	}

	// Nil verifier and nil request guards fail closed with 401 without panicking.
	nilVerifierHandler := basicWithVerifier(dav.Handler{RootPath: root, AuthzFile: rules}, nil, true)
	wNil := httptest.NewRecorder()
	nilVerifierHandler.ServeHTTP(wNil, nil)
	if wNil.Code != http.StatusUnauthorized {
		t.Fatalf("nil request status = %d, want 401", wNil.Code)
	}
}

func TestBuildLocationPolicyHeaderAndVerifierValidation(t *testing.T) {
	t.Parallel()
	const sha = "{SHA}W6ph5Mm5Pz8GgiULbPgzG37mj9g="
	rawVerify := userdb.HTPasswdFile(":" + sha + "\nbad\x00user:" + sha + "\nalice:" + sha + "\n")

	policy, err := buildLocationPolicy(location{
		Mode:   modeAll,
		Header: "X-Custom-Token",
		Value:  "ok\tvalue",
	}, rawVerify, nil)
	if err != nil {
		t.Fatalf("valid header requirement rejected: %v", err)
	}
	if !policy.Verify("alice", "password") {
		t.Fatal("expected alice to authenticate")
	}
	if policy.Verify("", "password") || policy.Verify("bad\x00user", "password") {
		t.Fatal("empty or control-char username unexpectedly accepted by policy.Verify")
	}

	for _, badLoc := range []location{
		{Mode: modeAny, Header: "", Value: "1"},
		{Mode: modeAny, Header: "X-Ok", Value: ""},
		{Mode: modeAny, Header: "Bad Header", Value: "1"},
		{Mode: modeAll, Header: "Bad:Colon", Value: "1"},
		{Mode: modeAll, Header: "X-Inject\r\n", Value: "1"},
		{Mode: modeAny, Header: "X-Ok", Value: "bad\r\nvalue"},
		{Mode: modeAll, Header: "X-Ok", Value: "bad\x00value"},
		{Mode: modeAll, Header: "X-Ok", Value: "bad\x7fvalue"},
	} {
		if _, err := buildLocationPolicy(badLoc, rawVerify, nil); err == nil {
			t.Fatalf("buildLocationPolicy(%+v) = nil, want error", badLoc)
		}
	}
	if modePlain != "plain" {
		t.Fatalf("modePlain = %q", modePlain)
	}
	if !dav.IsWriteMethod("MOVE") || dav.IsWriteMethod(http.MethodGet) {
		t.Fatal("unexpected dav.IsWriteMethod classification")
	}
}

func TestMountedLocationsEnforceAuthorizationHeaderCardinalityAndEmptyField(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if _, err := repos.Create(t.Context(), filepath.Join(dir, "repo"), repos.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	authzFile := filepath.Join(dir, "authz")
	if err := os.WriteFile(authzFile, []byte("[/]\n$anonymous = r\nalice = rw\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	groupFile := filepath.Join(dir, "groups")
	if err := os.WriteFile(groupFile, []byte("devs: alice\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const sha = "{SHA}W6ph5Mm5Pz8GgiULbPgzG37mj9g="
	passwords := "alice:" + sha + "\n"

	cfgFile := filepath.Join(dir, "locations.json")
	cfgData := `{
		"Locations": [
			{"Prefix": "/anon", "Parent": "` + filepath.ToSlash(dir) + `", "Mode": "anonymous"},
			{"Prefix": "/mixed", "Parent": "` + filepath.ToSlash(dir) + `", "Mode": "mixed"},
			{"Prefix": "/user", "Parent": "` + filepath.ToSlash(dir) + `", "Mode": "user"},
			{"Prefix": "/group", "Parent": "` + filepath.ToSlash(dir) + `", "Mode": "group", "Group": "devs", "GroupFile": "` + filepath.ToSlash(groupFile) + `"},
			{"Prefix": "/any", "Parent": "` + filepath.ToSlash(dir) + `", "Mode": "any", "Header": "X-Gate", "Value": "allow"},
			{"Prefix": "/all", "Parent": "` + filepath.ToSlash(dir) + `", "Mode": "all", "Header": "X-Gate", "Value": "allow"}
		]
	}`
	if err := os.WriteFile(cfgFile, []byte(cfgData), 0o600); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	h, err := configure(cfgFile, dav.Handler{AuthzFile: authzFile}, passwords, func(p string, next http.Handler) error {
		return mountPrefix(mux, p, next)
	}, mux)
	if err != nil {
		t.Fatal(err)
	}

	validBasic := "Basic " + base64.StdEncoding.EncodeToString([]byte("alice:password"))
	otherBasic := "Basic " + base64.StdEncoding.EncodeToString([]byte("bob:wrong"))

	// Intentionally unauthenticated "anonymous" mode ignores Authorization headers.
	for _, hdrs := range [][]string{{""}, {validBasic, otherBasic}} {
		req := httptest.NewRequest(http.MethodGet, "http://example.org/anon/repo/", nil)
		for _, v := range hdrs {
			req.Header.Add("Authorization", v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("anonymous location with Authorization=%v got %d, want 200", hdrs, rec.Code)
		}
	}

	// Authenticated and mixed/header-fallback modes must reject both duplicate
	// Authorization headers (even when the first is valid!) and an explicitly
	// empty Authorization field with 401 + WWW-Authenticate.
	for _, mount := range []string{"/mixed/repo/", "/user/repo/", "/group/repo/", "/any/repo/", "/all/repo/"} {
		for _, hdrs := range [][]string{
			{""},
			{"", validBasic},
			{validBasic, otherBasic},
			{validBasic, validBasic},
		} {
			req := httptest.NewRequest(http.MethodGet, "http://example.org"+mount, nil)
			req.Header.Set("X-Gate", "allow")
			for _, v := range hdrs {
				req.Header.Add("Authorization", v)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") != realm {
				t.Fatalf("mount %s Authorization=%v = (%d, %v), want 401 with challenge", mount, hdrs, rec.Code, rec.Header())
			}
		}
	}
}
