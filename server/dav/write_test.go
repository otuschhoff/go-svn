package dav

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/ra/conformance"
	"github.com/otuschhoff/go-svn/repos"
)

func TestControlInTarget(t *testing.T) {
	h := Handler{ParentPath: fixture(t)}
	const target = "/basic/!svn/txr/4-0/tab%09name"
	for method, want := range map[string]int{"MKCOL": 400, "PUT": 400, "COPY": 400, "GET": 404, "PROPFIND": 404} {
		r := httptest.NewRequest(method, target, nil)
		if method == "COPY" {
			r = httptest.NewRequest(method, "/basic/!svn/rvr/4/trunk", nil)
			r.Header.Set("Destination", target)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want || want == 400 && !strings.Contains(w.Body.String(), `errcode="160005"`) {
			t.Errorf("%s: %d %s, want %d", method, w.Code, w.Body, want)
		}
	}
}

func TestTxnPropNames(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "repo")
	if _, err := repos.Create(t.Context(), dir, repos.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	h := &Handler{RootPath: dir, MountPath: "/repo"}
	post := httptest.NewRequest("POST", "/repo/!svn/me", strings.NewReader("(create-txn-with-props (x/><evil value custom:key ok))"))
	post.Header.Set("Content-Type", "application/vnd.svn-skel")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, post)
	if w.Code != 201 {
		t.Fatalf("POST: %d %s", w.Code, w.Body)
	}
	find := httptest.NewRequest("PROPFIND", "/repo/!svn/txn/"+w.Header().Get("SVN-Txn-Name"), nil)
	find.Header.Set("Depth", "0")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, find)
	if w.Code != 207 || strings.Contains(w.Body.String(), "<evil") || !strings.Contains(w.Body.String(), "<C:custom:key>ok") {
		t.Fatalf("PROPFIND: %d %s", w.Code, w.Body)
	}
}

func TestDAVWrites(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "repo")
	_, e := repos.Create(t.Context(), dir, repos.CreateOptions{})
	if e != nil {
		t.Fatal(e)
	}
	testutil.InstallAcceptingHook(t, dir, "pre-revprop-change")
	s := httptest.NewServer(&Handler{RootPath: dir, MountPath: "/repo", User: func(*http.Request) string { return "fixture" }})
	defer s.Close()
	u := s.URL + "/repo"
	conformance.RunWrites(t, conformance.WriteFixture{RootURL: u, Open: func(t *testing.T) ra.Session {
		remote, _, e := ra.Open(t.Context(), u, nil)
		if e != nil {
			t.Fatal(e)
		}
		return remote
	}})
}

func TestCopyBehindProxy(t *testing.T) {
	h := Handler{ParentPath: fixture(t)}
	post := httptest.NewRequest("POST", "/basic/!svn/me", strings.NewReader("( create-txn )"))
	post.Header.Set("Content-Type", "application/vnd.svn-skel")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, post)
	if w.Code != http.StatusCreated {
		t.Fatalf("POST: %d %s", w.Code, w.Body)
	}
	r := httptest.NewRequest("COPY", "http://backend:8080/basic/!svn/rvr/4/trunk", nil)
	r.Header.Set("Destination", "https://svn.example.com/basic/!svn/txr/"+w.Header().Get("SVN-Txn-Name")+"/copy")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusCreated {
		t.Errorf("COPY: %d %s", w.Code, w.Body)
	}
}
