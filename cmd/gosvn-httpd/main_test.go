package main

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/server/dav"
)

func TestBasic(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "repo")
	if _, e := repos.Create(t.Context(), root, repos.CreateOptions{}); e != nil {
		t.Fatal(e)
	}
	rules := filepath.Join(dir, "authz")
	handler := basic(dav.Handler{RootPath: root, AuthzFile: rules}, "alice:{SHA}W6ph5Mm5Pz8GgiULbPgzG37mj9g=\n", false)
	if e := os.WriteFile(rules, []byte("[/]\n* = rw\n"), 0o600); e != nil {
		t.Fatal(e)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest("POST", "/!svn/me", nil))
	if w.Code != 401 || w.Header().Get("WWW-Authenticate") != realm {
		t.Fatalf("anonymous commit: %d %v", w.Code, w.Header())
	}
	for _, method := range []string{"MKACTIVITY", "CHECKOUT"} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(method, "/!svn/act/test", nil))
		if w.Code != 401 || w.Header().Get("WWW-Authenticate") != realm {
			t.Fatalf("anonymous %s: %d %v", method, w.Code, w.Header())
		}
	}
	for _, tc := range []struct {
		rules, user, password string
		status                int
	}{
		{"* = r", "", "", 200}, {"alice = r", "", "", 401}, {"alice = r", "alice", "wrong", 401}, {"alice = r", "bob", "password", 401}, {"alice = r", "alice", "password", 200}, {"alice =", "alice", "password", 403},
	} {
		if e := os.WriteFile(rules, []byte("[/]\n"+tc.rules+"\n"), 0o600); e != nil {
			t.Fatal(e)
		}
		w := httptest.NewRecorder()
		r := httptest.NewRequest("OPTIONS", "/", nil)
		if tc.user != "" {
			r.SetBasicAuth(tc.user, tc.password)
		}
		handler.ServeHTTP(w, r)
		if w.Code != tc.status || (w.Header().Get("WWW-Authenticate") == realm) != (tc.status == 401) {
			t.Errorf("%q %q: status %d, headers %v", tc.rules, tc.user, w.Code, w.Header())
		}
	}
}

func TestLocationFlags(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "repo")
	if _, err := repos.Create(t.Context(), root, repos.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	h := buildHandler(dav.Handler{MountPath: "/base", RootPath: root}, "", false, []string{"/all=parent:" + dir, "/direct=repo:" + root}, "")
	for _, path := range []string{"/base/", "/all/repo/", "/direct/"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("OPTIONS", path, nil))
		if w.Code != 200 || w.Header().Get("DAV") == "" {
			t.Errorf("%s: status %d, headers %v", path, w.Code, w.Header())
		}
	}
}

func TestMaxRequestSize(t *testing.T) {
	root := filepath.Join(t.TempDir(), "repo")
	if _, e := repos.Create(t.Context(), root, repos.CreateOptions{}); e != nil {
		t.Fatal(e)
	}
	h := &dav.Handler{RootPath: root, MaxRequestSize: 16}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("OPTIONS", "/", strings.NewReader(strings.Repeat("x", 64))))
	if w.Code != 413 {
		t.Fatalf("oversized request: got %d, want 413", w.Code)
	}
}
