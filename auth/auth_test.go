package auth

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/config"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/hashfile"
)

func TestPassphrasePolicy(t *testing.T) {
	cfg, err := config.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, setting := range []string{"ask", "yes", "no"} {
		if err := cfg.ApplyOverride("servers:global:store-ssl-client-cert-pp-plaintext=" + setting); err != nil {
			t.Fatal(err)
		}
		b, err := NewCommandLineBaton(cfg, false).ForSession(cfg, "host")
		if err != nil {
			t.Fatal(err)
		}
		err = b.SaveCredentials(t.Context(), &Credentials{Kind: SSLClientCertPassword, Realm: setting, Password: "private"})
		if (err == nil) != (setting == "yes") {
			t.Fatal("unexpected passphrase storage", setting)
		}
	}
}

func TestSessionStoragePolicy(t *testing.T) {
	for _, tc := range []struct {
		override      string
		entry, secret bool
	}{
		{"", true, false},
		{"servers:global:store-plaintext-passwords=yes", true, true},
		{"servers:team:store-plaintext-passwords=no", true, false},
		{"servers:team:store-passwords=no", true, false},
		{"config:auth:store-passwords=no", true, false},
		{"servers:team:store-auth-creds=no", false, false},
		{"config:auth:store-auth-creds=no", false, false},
	} {
		t.Run(tc.override, func(t *testing.T) {
			dir := t.TempDir()
			cfg, err := config.Load(dir)
			if err != nil {
				t.Fatal(err)
			}
			if tc.override != "" {
				for _, o := range []string{"config:auth:password-stores=", "servers:groups:team=*.example", "servers:global:store-plaintext-passwords=yes", tc.override} {
					if applyOverrideErr := cfg.ApplyOverride(o); applyOverrideErr != nil {
						t.Fatal(applyOverrideErr)
					}
				}
			}
			password := "private"
			b := NewCommandLineBaton(cfg, false)
			b.DefaultUsername, b.DefaultPassword = "alice", &password
			b, err = b.ForSession(cfg, "host.example")
			if err != nil {
				t.Fatal(err)
			}
			c, err := b.GetCredentials(t.Context(), Simple, "realm", "")
			if err != nil {
				t.Fatal(err)
			}
			b.Accepted(t.Context(), c)
			d := NewDiskProvider(filepath.Join(dir, "auth"))
			entries, err := d.List(t.Context())
			if err != nil || (len(entries) == 1) != tc.entry || tc.entry && (entries[0].HasPassword != tc.secret || entries[0].Username != "alice") {
				t.Fatal("unexpected cache policy", err)
			}
			b.DefaultPassword = nil
			b.NoAuthCache = true
			if _, err := b.GetCredentials(t.Context(), Simple, "realm", ""); (err == nil) != tc.secret {
				t.Fatal("cache read mismatch")
			}
			b.DefaultUsername = "bob"
			if _, err := b.GetCredentials(t.Context(), Simple, "realm", ""); err == nil {
				t.Fatal("used other user's secret")
			}
			b.Accepted(t.Context(), &Credentials{Kind: Username, Realm: "uuid", Username: "bob", MaySave: true})
			if _, err := d.Get(t.Context(), Username, "uuid", ""); err == nil {
				t.Fatal("no-auth-cache wrote credentials")
			}
		})
	}
}

func TestDiskProviderRoundTrip(t *testing.T) {
	directory := t.TempDir()
	provider := NewDiskProvider(directory)
	ctx := context.Background()
	tests := []*Credentials{
		{Kind: Simple, Realm: "<https://example.com:443> repo", Username: "alice", Password: "secret"},
		{Kind: Username, Realm: "realm", Username: "bob"},
		{Kind: SSLServerTrust, Realm: "ssl", Certificate: "BASE64", Failures: 13},
		{Kind: SSHServerTrust, Realm: "<svn+ssh://example.com:22>", Certificate: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAA"},
	}
	for _, want := range tests {
		if err := provider.Save(ctx, want); err != nil {
			t.Fatal(err)
		}
		got, err := provider.Get(ctx, want.Kind, want.Realm, want.Username)
		if err != nil {
			t.Fatal(err)
		}
		if got.Username != want.Username || got.Password != want.Password || got.Certificate != want.Certificate || got.Failures != want.Failures {
			t.Fatalf("credentials = %#v, want %#v", got, want)
		}
		info, err := os.Stat(filepath.Join(directory, string(want.Kind), CacheKey(want.Realm)))
		if err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
			t.Fatalf("cache mode = %v, error %v", info.Mode().Perm(), err)
		}
	}
}

func TestWalkCache(t *testing.T) {
	provider := NewDiskProvider(t.TempDir())
	if err := provider.Save(t.Context(), &Credentials{Kind: Simple, Realm: "one", Username: "alice", Password: "secret"}); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(provider.Directory, string(Simple), CacheKey("one"))
	data, err := os.ReadFile(name) //nolint:gosec // fixed realm in the test provider's temporary cache
	if err != nil {
		t.Fatal(err)
	}
	if writeErr := os.WriteFile(filepath.Join(filepath.Dir(name), CacheKey("wrong")), data, 0o600); writeErr != nil { //nolint:gosec // test cache directory under t.TempDir()
		t.Fatal(writeErr)
	}
	count := 0
	err = provider.Walk(t.Context(), func(kind Kind, realm string, p svn.Props) error {
		count++
		if realm != "one" || string(p["password"]) != "secret" {
			t.Error("incorrect cache record")
		}
		return provider.Clear(kind, realm)
	})
	if err != nil || count != 1 {
		t.Fatal(count, err)
	}
	if entries, err := provider.List(t.Context()); err != nil || len(entries) != 0 {
		t.Fatal(entries, err)
	}
}

func TestDiskProviderReadsReferenceHashfile(t *testing.T) {
	directory := t.TempDir()
	realm := "reference realm"
	path := filepath.Join(directory, string(Simple), CacheKey(realm))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	var encoded bytes.Buffer
	if err := hashfile.Write(&encoded, svn.Props{"svn:realmstring": []byte(realm), "username": []byte("user"), "password": []byte("pass"), "passtype": []byte("simple")}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, encoded.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := NewDiskProvider(directory).Get(context.Background(), Simple, realm, "user")
	if err != nil || got.Password != "pass" {
		t.Fatalf("credentials = %#v, error %v", got, err)
	}
}

func TestDiskProviderReadsSVN114KeychainFixture(t *testing.T) {
	data, err := os.ReadFile("testdata/svn-1.14-keychain-simple")
	if err != nil {
		t.Fatal(err)
	}
	properties, err := hashfile.Read(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	realm := string(properties["svn:realmstring"])
	directory := t.TempDir()
	dir := filepath.Join(directory, string(Simple))
	if mkdirErr := os.MkdirAll(dir, 0o700); mkdirErr != nil {
		t.Fatal(mkdirErr)
	}
	path := filepath.Join(dir, CacheKey(realm))
	if writeErr := os.WriteFile(path, data, 0o600); writeErr != nil { //nolint:gosec // the fixture realm contributes only its hex digest to the temporary path
		t.Fatal(writeErr)
	}
	_, err = NewDiskProvider(directory).Get(context.Background(), Simple, realm, "alice")
	if !errors.Is(err, svn.ErrAuthnCredsUnavailable) {
		t.Fatalf("keychain cache error = %v", err)
	}
}

func TestSVNClientReadsDiskProviderCache(t *testing.T) {
	t.Setenv("LC_ALL", "C")
	t.Setenv("LANG", "C")
	svnPath, err := exec.LookPath("svn")
	if err != nil {
		t.Skip("svn executable is unavailable")
	}
	configDir := t.TempDir()
	realm := "<svn://example.invalid:3690> go-svn-fixture"
	provider := NewDiskProvider(filepath.Join(configDir, "auth"))
	if saveErr := provider.Save(context.Background(), &Credentials{Kind: Simple, Realm: realm, Username: "alice", Password: "test-password"}); saveErr != nil {
		t.Fatal(saveErr)
	}
	output, err := exec.Command(svnPath, "auth", "--show-passwords", "--config-dir", configDir).CombinedOutput() //nolint:gosec // LookPath resolves the fixed svn executable for this interoperability test
	if err != nil {
		t.Fatalf("svn auth: %v\n%s", err, output)
	}
	text := string(output)
	for _, want := range []string{realm, "Username: alice", "Password: test-password"} {
		if !strings.Contains(text, want) {
			t.Fatalf("svn auth output missing %q:\n%s", want, text)
		}
	}
}

func TestDiskProviderRejectsNonSimplePassType(t *testing.T) {
	directory := t.TempDir()
	realm := "realm"
	path := filepath.Join(directory, string(Simple), CacheKey(realm))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	var encoded bytes.Buffer
	if err := hashfile.Write(&encoded, svn.Props{"svn:realmstring": []byte(realm), "username": []byte("user"), "passtype": []byte("keychain")}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, encoded.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := NewDiskProvider(directory).Get(context.Background(), Simple, realm, "")
	if !errors.Is(err, svn.ErrAuthnCredsUnavailable) {
		t.Fatalf("error = %v", err)
	}
}

func TestBatonProviderPromptAndSavePolicy(t *testing.T) {
	provider := NewDiskProvider(t.TempDir())
	promptCalls := 0
	baton := &Baton{Providers: []Provider{provider}, StorePasswords: true, StorePlaintext: PlaintextAsk}
	baton.Prompt.Simple = func(_ context.Context, realm, username string, maySave bool) (*Credentials, error) {
		if realm != "realm" || username != "alice" {
			t.Fatalf("unexpected prompt for %q in %q", username, realm)
		}
		promptCalls++
		return &Credentials{Username: username, Password: "secret", MaySave: maySave}, nil
	}
	baton.Prompt.AllowPlaintext = func(context.Context, string) (bool, error) { return true, nil }
	got, err := baton.GetCredentials(context.Background(), Simple, "realm", "alice")
	if err != nil || got.Password != "secret" || promptCalls != 1 {
		t.Fatalf("credentials = %#v, calls %d, error %v", got, promptCalls, err)
	}
	if _, getErr := provider.Get(t.Context(), Simple, "realm", "alice"); !errors.Is(getErr, svn.ErrAuthnCredsUnavailable) {
		t.Fatal("unverified password persisted")
	}
	if saveCredentialsErr := baton.SaveCredentials(t.Context(), got); saveCredentialsErr != nil {
		t.Fatal(saveCredentialsErr)
	}
	got, err = baton.GetCredentials(context.Background(), Simple, "realm", "alice")
	if err != nil || got.Password != "secret" || promptCalls != 1 {
		t.Fatalf("cached credentials = %#v, calls %d, error %v", got, promptCalls, err)
	}

	// A rejected cache entry still supplies the username for the next prompt.
	_, err = baton.GetCredentialsAfter(t.Context(), Simple, "realm", "", got)
	if !errors.Is(err, svn.ErrAuthnProvidersExhausted) || promptCalls != 2 {
		t.Fatalf("repeated credentials: calls %d, error %v", promptCalls, err)
	}
}

func TestBatonHonorsContextAndDeclinedPlaintext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	baton := &Baton{}
	if _, err := baton.GetCredentials(ctx, Simple, "realm", ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v", err)
	}
	baton = &Baton{Providers: []Provider{NewDiskProvider(t.TempDir())}, StorePasswords: true, StorePlaintext: PlaintextNever}
	err := baton.SaveCredentials(context.Background(), &Credentials{Kind: Simple, Realm: "realm", Password: "secret"})
	if !errors.Is(err, svn.ErrAuthnCredsNotSaved) {
		t.Fatalf("error = %v", err)
	}
}

func TestDiskProviderRejectsNilCredentials(t *testing.T) {
	err := NewDiskProvider(t.TempDir()).Save(context.Background(), nil)
	if !errors.Is(err, svn.ErrAuthnCredsNotSaved) {
		t.Fatalf("error = %v", err)
	}
}
