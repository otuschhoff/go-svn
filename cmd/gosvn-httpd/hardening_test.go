package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/otuschhoff/go-svn/server/dav"
)

// TestPasswordReloaderDetectsSameSizeSameMtimeRotation verifies that rotating
// a bcrypt password hash in-place with identical file size and preserved mtime
// is still detected via SHA-256 content digest after passwordReloadInterval.
func TestPasswordReloaderDetectsSameSizeSameMtimeRotation(t *testing.T) {
	t.Parallel()
	pwFile := filepath.Join(t.TempDir(), "htpasswd")
	h1, err := bcrypt.GenerateFromPassword([]byte("pass-one"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	h2, err := bcrypt.GenerateFromPassword([]byte("pass-two"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	fixedTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err = os.WriteFile(pwFile, []byte("alice:"+string(h1)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.Chtimes(pwFile, fixedTime, fixedTime); err != nil {
		t.Fatal(err)
	}

	_, verify, err := reloadingVerifier(pwFile)
	if err != nil {
		t.Fatal(err)
	}
	if !verify("alice", "pass-one") {
		t.Fatal("initial password rejected")
	}

	// Overwrite with a new bcrypt hash of the EXACT same length and restore the
	// exact same mtime to simulate a sub-tick rotation.
	if err = os.WriteFile(pwFile, []byte("alice:"+string(h2)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.Chtimes(pwFile, fixedTime, fixedTime); err != nil {
		t.Fatal(err)
	}

	time.Sleep(passwordReloadInterval + 50*time.Millisecond)
	if !verify("alice", "pass-two") {
		t.Fatal("rotated same-size/same-mtime bcrypt password was not reloaded")
	}
	if verify("alice", "pass-one") {
		t.Fatal("old password remained valid after rotation")
	}
}

func TestLocationsAllowsInitiallyEmptyPasswordFileWithVerifier(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	pwFile := filepath.Join(dir, "empty-htpasswd")
	if err := os.WriteFile(pwFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	authzFile := filepath.Join(dir, "authz")
	if err := os.WriteFile(authzFile, []byte("[/]\nalice = rw\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgJSON, err := json.Marshal(map[string]any{
		"Locations": []location{{Prefix: "/svn", Mode: "user", Parent: dir}},
	})
	if err != nil {
		t.Fatal(err)
	}
	cfgFile := filepath.Join(dir, "locations.json")
	if err = os.WriteFile(cfgFile, cfgJSON, 0o600); err != nil {
		t.Fatal(err)
	}

	passwords, verify, err := reloadingVerifier(pwFile)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	if _, err = configureWithVerifier(cfgFile, dav.Handler{AuthzFile: authzFile}, passwords, verify,
		func(p string, h http.Handler) error { return mountPrefix(mux, p, h) }, mux); err != nil {
		t.Fatalf("configureWithVerifier with empty initial htpasswd failed: %v", err)
	}
}

func TestGroupLocationsShareSingleReloaderPerFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	groupFile := filepath.Join(dir, "groups")
	if err := os.WriteFile(groupFile, []byte("devs: alice\nops: bob\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	loaders := make(map[string]*groupReloader)
	p1, err := buildLocationPolicy(location{Mode: "group", Group: "devs", GroupFile: groupFile}, nil, loaders)
	if err != nil {
		t.Fatal(err)
	}
	p2, err := buildLocationPolicy(location{Mode: "group", Group: "ops", GroupFile: dir + string(filepath.Separator) + "." + string(filepath.Separator) + "groups"}, nil, loaders)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaders) != 1 {
		t.Fatalf("group loader count = %d, want 1 shared reloader", len(loaders))
	}
	// Paths with ".." must not collapse onto the direct path because a symlinked parent may resolve elsewhere.
	dotDotPath := dir + string(filepath.Separator) + "link" + string(filepath.Separator) + ".." + string(filepath.Separator) + "groups"
	if _, err = buildLocationPolicy(location{Mode: "group", Group: "devs", GroupFile: dotDotPath}, nil, loaders); err != nil {
		t.Fatal(err)
	}
	if len(loaders) != 2 {
		t.Fatalf("group loader count with '..' = %d, want 2 separate reloaders", len(loaders))
	}
	if !p1.GroupFallback("alice") || p1.GroupFallback("bob") {
		t.Fatal("unexpected devs membership")
	}
	if !p2.GroupFallback("bob") || p2.GroupFallback("alice") {
		t.Fatal("unexpected ops membership")
	}
	// UNC-style //server/share/groups must remain distinct from rooted /server/share/groups.
	if unc, rooted := groupLoaderKey("//server/share/groups"), groupLoaderKey("/server/share/groups"); unc == rooted {
		t.Fatalf("UNC key %q collided with rooted key %q", unc, rooted)
	}
	if a, b := groupLoaderKey("//server/share/./groups"), groupLoaderKey("//server/share//groups"); a != b {
		t.Fatalf("equivalent UNC keys differed: %q vs %q", a, b)
	}
}
