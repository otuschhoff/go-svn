//go:build integration

package rasvn_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/auth"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/internal/testutil/servers"
	"github.com/otuschhoff/go-svn/ra"
	_ "github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/hashfile"
)

func TestApacheAuthRealm(t *testing.T) {
	admin := testutil.RequireTool(t, "svnadmin", "GOSVN_SVNADMIN")
	tool := testutil.RequireTool(t, "svn", "GOSVN_SVN")
	repo := filepath.Join(t.TempDir(), "repo")
	if err := exec.Command(admin, "create", repo).Run(); err != nil { //nolint:gosec // integration test invokes local svn
		t.Fatal(err)
	}
	opts := servers.SvnserveOptions{AnonymousAccess: servers.AccessNone, AuthenticatedAccess: servers.AccessRead, Realm: "private repo", Password: "test-only-secret"}
	server := servers.StartSvnserve(t, repo, opts)
	defer server.Close()
	config := t.TempDir()
	cmd := exec.Command(tool, "info", server.URL, "--non-interactive", "--username", server.Username, "--password-from-stdin", "--config-dir", config, "--config-option", "config:auth:password-stores=", "--config-option", "servers:global:store-plaintext-passwords=yes") //nolint:gosec // integration test invokes local svn
	cmd.Stdin = strings.NewReader(server.Password + "\n")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	provider := auth.NewDiskProvider(filepath.Join(config, "auth"))
	realm := "<svn://" + server.Address + "> " + opts.Realm
	// Some Apache builds disable plaintext storage and write only the username.
	path := filepath.Join(provider.Directory, string(auth.Simple), auth.CacheKey(realm))
	data, err := os.ReadFile(path) //nolint:gosec // test fixture path under t.TempDir()
	if err != nil {
		t.Fatal(err)
	}
	entry, err := hashfile.Read(bytes.NewReader(data))
	if err != nil || string(entry["svn:realmstring"]) != realm || string(entry["username"]) != server.Username {
		t.Fatal("unexpected Apache auth entry")
	}
	if entry["password"] == nil {
		entry["password"] = []byte(server.Password)
		entry["passtype"] = []byte("simple")
		var encoded bytes.Buffer
		if writeErr := hashfile.Write(&encoded, entry); writeErr != nil {
			t.Fatal(writeErr)
		}
		if writeErr := os.WriteFile(path, encoded.Bytes(), 0o600); writeErr != nil {
			t.Fatal(writeErr)
		}
	}
	if _, getErr := provider.Get(ctx, auth.Simple, realm, ""); getErr != nil {
		t.Fatal(getErr)
	}
	cb := &ra.Callbacks{Auth: auth.Baton{Providers: []auth.Provider{provider}}}
	session, _, err := ra.Open(ctx, server.URL, cb)
	if err != nil {
		t.Fatal(err)
	}
	if closeErr := session.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	other := servers.StartSvnserve(t, repo, opts)
	defer other.Close()
	session, _, err = ra.Open(ctx, other.URL, cb)
	if session != nil {
		_ = session.Close()
	}
	if !errors.Is(err, svn.ErrAuthnNoProvider) || strings.Contains(err.Error(), server.Password) {
		t.Fatal("expected cache miss without credentials in error")
	}
	cb.Auth.StorePasswords = true
	cb.Auth.StorePlaintext = auth.PlaintextAsk
	cb.Auth.Prompt.Simple = func(_ context.Context, raw, _ string, maySave bool) (*auth.Credentials, error) {
		if raw != opts.Realm || !maySave {
			t.Fatal("unexpected simple prompt")
		}
		return &auth.Credentials{Username: other.Username, Password: other.Password, MaySave: true}, nil
	}
	cb.Auth.Prompt.AllowPlaintext = func(_ context.Context, raw string) (bool, error) {
		if raw != opts.Realm {
			t.Fatal("unexpected plaintext prompt")
		}
		return true, nil
	}
	session, _, err = ra.Open(ctx, other.URL, cb)
	if err != nil {
		t.Fatal(err)
	}
	if closeErr := session.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if _, err := provider.Get(ctx, auth.Simple, "<svn://"+other.Address+"> "+opts.Realm, ""); err != nil {
		t.Fatal(err)
	}
}
