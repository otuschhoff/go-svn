package ra

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/auth"
	"github.com/otuschhoff/go-svn/config"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

type stubSession struct {
	Session
	url string
}

func (session *stubSession) URL() string  { return session.url }
func (session *stubSession) Close() error { return nil }

func TestOpenUsesRegisteredScheme(t *testing.T) {
	const scheme = "ra-test"
	Register(scheme, func(_ context.Context, parsed *url.URL, callbacks *Callbacks) (Session, string, error) {
		if callbacks == nil {
			t.Fatal("nil callbacks")
		}
		return &stubSession{url: parsed.String()}, "ra-test://example.com/corrected", nil
	})
	session, corrected, err := Open(context.Background(), "RA-TEST://example.com/repo", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, session)
	if session.URL() != "ra-test://example.com/repo" {
		t.Fatalf("URL = %q", session.URL())
	}
	if corrected != "ra-test://example.com/corrected" {
		t.Fatalf("corrected URL = %q", corrected)
	}
}

func TestOpenUserDefaults(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("AppData", home)
	dir, err := config.DefaultDirectory()
	if err != nil {
		t.Fatal(err)
	}
	disk := auth.NewDiskProvider(filepath.Join(dir, "auth"))
	if saveErr := disk.Save(t.Context(), &auth.Credentials{Kind: auth.Simple, Realm: "realm", Username: "alice", Password: "secret", MaySave: true}); saveErr != nil {
		t.Fatal(saveErr)
	}
	if writeErr := os.WriteFile(filepath.Join(dir, "config"), []byte("[auth]\nstore-auth-creds=no\n"), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	var got *Callbacks
	Register("ra-defaults", func(_ context.Context, _ *url.URL, cb *Callbacks) (Session, string, error) {
		got = cb
		return &stubSession{}, "", nil
	})
	open := func(cb *Callbacks) {
		t.Helper()
		s, _, openErr := Open(t.Context(), "ra-defaults://host", cb)
		if openErr != nil {
			t.Fatal(openErr)
		}
		testutil.Close(t, s)
	}
	open(nil)
	if got.Auth.NoAuthCache || got.Config != nil {
		t.Error("loaded user config implicitly")
	}
	if _, getCredentialsErr := got.Auth.GetCredentials(t.Context(), auth.Simple, "realm", ""); !errors.Is(getCredentialsErr, svn.ErrAuthnNoProvider) {
		t.Errorf("implicit cache lookup: %v", getCredentialsErr)
	}
	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	open(&Callbacks{Config: cfg})
	if !got.Auth.NoAuthCache || len(got.Auth.Providers) != 0 {
		t.Fatal("config alone should apply policy without adding providers")
	}
	open(&Callbacks{Config: cfg, Auth: auth.NewCommandLineBaton(cfg, false)})
	c, err := got.Auth.GetCredentials(t.Context(), auth.Simple, "realm", "")
	if err != nil || c.Username != "alice" || c.Password != "secret" || !got.Auth.NoAuthCache {
		t.Fatalf("expected read-only cached credentials: %v", err)
	}
}

func TestOpenRejectsInvalidAndUnsupportedURLs(t *testing.T) {
	for _, value := range []string{"relative/path", "unknown://example.com/repo"} {
		_, _, err := Open(context.Background(), value, nil)
		if !errors.Is(err, svn.ErrRAIllegalURL) {
			t.Errorf("Open(%q) error = %v", value, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := Open(ctx, "unknown://example.com", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled error = %v", err)
	}
}
