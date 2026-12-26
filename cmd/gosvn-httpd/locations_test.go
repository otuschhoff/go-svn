package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/server/dav"
)

func TestLocations(t *testing.T) {
	dir := t.TempDir()
	repo, err := repos.Create(t.Context(), filepath.Join(dir, "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, data string) string {
		t.Helper()
		file := filepath.Join(dir, name)
		if writeErr := os.WriteFile(file, []byte(data), 0o600); writeErr != nil {
			t.Fatal(writeErr)
		}
		return file
	}
	groups := write("groups", "other: alice\nreaders: alice2 BOB\n")
	rules := write("authz", "[/]\n$anonymous = r\nalice = rw\n[/private]\n* =\nalice = r\n")
	modes := []string{"anonymous", "mixed", "no-auth-when-anonymous", "user", "anonymous-off", "group", "any", "all", "plain"}
	locations := make([]location, 0, len(modes)+2)
	for _, mode := range modes {
		locations = append(locations, location{Prefix: "/" + mode, Mode: mode, Parent: dir, ListParentPath: true, Group: "readers", GroupFile: groups, Header: "Allow", Value: "1"})
	}
	locations = append(locations, location{Prefix: "/lower", Mode: "user", Parent: dir, Lowercase: true},
		location{Prefix: "/rules", Mode: "mixed", Parent: dir, AuthzFile: "^/policy"})
	config, err := json.Marshal(map[string]any{"Locations": locations, "Redirects": []redirect{{"/old/", "/user/", 301}, {"/temp/", "/user/", 302}}})
	if err != nil {
		t.Fatal(err)
	}
	const sha = ":{SHA}W6ph5Mm5Pz8GgiULbPgzG37mj9g=\n"
	passwords := "alice" + sha + "ALICE" + sha + "BOB" + sha
	mux := http.NewServeMux()
	handler, err := configure(write("config", string(config)), dav.Handler{AuthzFile: rules}, passwords, func(prefix string, h http.Handler) error { return mountPrefix(mux, prefix, h) }, mux)
	if err != nil {
		t.Fatal(err)
	}
	if _, badErr := configure(write("bad-config", `{"Locations":[{"Prefix":"/bad","Mode":"unknown","Parent":"`+dir+`"}]}`), dav.Handler{AuthzFile: rules}, passwords, func(string, http.Handler) error { return nil }, http.NewServeMux()); badErr == nil {
		t.Fatal("expected invalid location mode to return error")
	}

	check := func(method, path, user, header string, status int, challenge bool) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "http://example.org"+path, nil)
		if user != "" {
			r.SetBasicAuth(user, "password")
		}
		if header != "" {
			r.Header.Set("Allow", header)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		want := ""
		if challenge {
			want = realm
		}
		if w.Code != status || w.Header().Get("WWW-Authenticate") != want {
			t.Errorf("%s %s as %q allow=%q: got %d %v, want %d %q", method, path, user, header, w.Code, w.Header(), status, want)
		}
		return w
	}
	check("GET", "/anonymous/repo/private", "alice", "", 403, false)
	check("GET", "/mixed/repo/", "", "", 200, false)
	check("GET", "/mixed/repo/", "unknown", "", 401, true)
	check("GET", "/mixed/repo/private", "", "", 401, true)
	check("GET", "/mixed/repo/private", "BOB", "", 403, true)
	check("GET", "/no-auth-when-anonymous/repo/", "alice", "", 500, false)
	check("GET", "/no-auth-when-anonymous/repo/private", "", "", 401, true)
	check("GET", "/user/", "", "", 401, true)
	check("GET", "/anonymous-off/repo/", "", "", 401, true)
	check("GET", "/user/repo/", "ALICE", "", 403, true)
	check("GET", "/lower/repo/", "ALICE", "", 200, false)
	check("GET", "/group/repo/", "BOB", "", 200, false)
	check("GET", "/group/repo/", "ALICE", "", 401, true)
	check("GET", "/group/repo/", "alice", "", 200, false)
	check("GET", "/any/repo/", "", "1", 200, false)
	check("GET", "/any/repo/private", "", "1", 403, false)
	check("GET", "/any/repo/", "unknown", "1", 401, true)
	check("GET", "/all/repo/", "alice", "", 403, false)
	check("GET", "/all/repo/", "", "1", 401, true)
	check("GET", "/all/repo/", "alice", "1", 200, false)
	check("GET", "/user", "alice", "", 301, false)
	if w := check("GET", "/user/", "BOB", "", 200, false); strings.Contains(w.Body.String(), "repo/") {
		t.Fatal("parent index leaked denied repository")
	}
	if w := check("GET", "/user/", "alice", "", 200, false); !strings.Contains(w.Body.String(), "repo/") {
		t.Fatal("missing repository in index")
	}
	for prefix, status := range map[string]int{"/old/": 301, "/temp/": 302} {
		w := check("OPTIONS", prefix+"repo/a%20b?p=1", "", "", status, false)
		if got := w.Header().Get("Location"); got != "http://example.org/user/repo/a%20b?p=1" {
			t.Errorf("redirect: %q", got)
		}
	}
	if w := check("OPTIONS", "/plain", "", "", 200, false); w.Header().Get("DAV") != "" {
		t.Fatal("unexpected DAV support")
	}
	check("GET", "/rules/missing/", "", "", 401, true)
	check("GET", "/rules/missing/", "alice", "", 403, true)
	check("GET", "/rules/repo/", "alice", "", 403, true)

	// A new HEAD must take effect without restarting the server.
	ctx := t.Context()
	txn, err := repo.BeginTxnForCommit(ctx, repos.CommitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	root, err := txn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = root.MakeFile(ctx, "/policy"); err != nil {
		t.Fatal(err)
	}
	if err = root.ApplyText(ctx, "/policy", strings.NewReader("[/]\nalice = r\n[/policy]\n* =\n")); err != nil {
		t.Fatal(err)
	}
	if _, err = repo.CommitTxn(ctx, txn, repos.CommitOptions{}); err != nil {
		t.Fatal(err)
	}
	check("GET", "/rules/repo/", "", "", 401, true)
	check("GET", "/rules/repo/policy", "alice", "", 403, true)
	w := check("GET", "/rules/repo/", "alice", "", 200, false)
	if strings.Contains(w.Body.String(), "policy") || strings.Contains(w.Body.String(), "Powered by") {
		t.Fatal(w.Body.String())
	}
}

func TestRedirectsRejectInvalidHostAndTarget(t *testing.T) {
	dir := t.TempDir()
	badCfg := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(badCfg, []byte(`{"Redirects":[{"From":"/a/","To":"//evil.example/","Status":301}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := configure(badCfg, dav.Handler{}, "", func(string, http.Handler) error { return nil }, http.NewServeMux()); err == nil {
		t.Fatal("expected protocol-relative redirect target to be rejected")
	}
	for _, badPrefix := range []string{"relative", "/a/../b"} {
		if err := mountPrefix(http.NewServeMux(), badPrefix, http.NotFoundHandler()); err == nil {
			t.Fatalf("mountPrefix(%q) = nil, want error", badPrefix)
		}
	}
	h := redirects([]redirect{{From: "/old/", To: "/new/", Status: http.StatusMovedPermanently}}, http.NotFoundHandler())
	for _, host := range []string{"", "user@example.org", "example.org/evil", "example.org\\evil"} {
		r := httptest.NewRequest("GET", "http://example.org/old/repo", nil)
		r.Host = host
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("host %q: status = %d, want 400", host, w.Code)
		}
	}
}

func TestGroupFileCommentsAndNonRegularRejection(t *testing.T) {
	dir := t.TempDir()
	groupFile := filepath.Join(dir, "groups")
	if err := os.WriteFile(groupFile, []byte("# admins: mallory\n  # ops: eve\ndevs: alice bob\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	groups, err := loadParsedGroupFile(groupFile)
	if err != nil {
		t.Fatal(err)
	}
	if _, commented := groups["# admins"]; commented {
		t.Fatal("comment line parsed as group")
	}
	if _, ok := groups["devs"]["alice"]; !ok {
		t.Fatal("expected alice in devs group")
	}
	if _, err := loadParsedGroupFile(dir); err == nil {
		t.Fatal("expected directory to be rejected by loadParsedGroupFile")
	}
	if _, err := readBoundedConfigFile(dir, "locations config"); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("readBoundedConfigFile(dir) = %v, want non-regular file error", err)
	}
}
