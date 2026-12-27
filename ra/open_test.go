package ra

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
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
	session, corrected, err := Open(t.Context(), "RA-TEST://example.com/repo", nil)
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
		_, _, err := Open(t.Context(), value, nil)
		if !errors.Is(err, svn.ErrRAIllegalURL) {
			t.Errorf("Open(%q) error = %v", value, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := Open(ctx, "unknown://example.com", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled error = %v", err)
	}
	// Nil context must return ErrIncorrectParams without panicking.
	if _, _, err := Open(nil, "unknown://example.com", nil); !errors.Is(err, svn.ErrIncorrectParams) { //nolint:staticcheck // intentionally testing nil context guard
		t.Fatalf("nil ctx error = %v, want ErrIncorrectParams", err)
	}
	// Malformed URLs with embedded passwords (including '@') must never leak secrets.
	const secret = "s3cr@t-pass"
	_, _, err := Open(t.Context(), "https://alice:"+secret+"@example.com/repo%ZZ", nil)
	if !errors.Is(err, svn.ErrRAIllegalURL) || strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "t-pass") {
		t.Fatalf("malformed URL leaked password or unexpected error: %v", err)
	}
	// Empty trailing '?'/'#' and query/fragment secrets on http/https/file
	// repository URLs must be rejected without leaking query or fragment values.
	const qSecret = "query-s3cr3t-tok"
	const fSecret = "frag-s3cr3t-tok"
	for _, bad := range []string{
		"http://example.com/repo?",
		"http://example.com/repo#",
		"https://example.com/repo/trunk?",
		"https://example.com/repo/trunk#",
		"https://example.com/repo?token=" + qSecret + "#" + fSecret,
		"https://alice:" + secret + "\n@example.com/repo",
		"https://alice:" + secret + "\r@example.com/repo",
		"https://alice:" + secret + "\x00@example.com/repo",
		"https://alice:1234?rest@" + secret + ".example/repo",
		"https://alice:p@" + secret + "?tail@example.com/repo",
		"https://alice:p@" + secret + "#tail@example.com/repo",
		"https://alice:p@" + secret + "/part%zz?tail@example.com/repo",
		"https://alice:p@" + secret + "/part%zz#tail@example.com/repo",
		"https://alice:p@" + secret + "/part\n@example.com/repo",
		"https://alice:p@" + secret + "/part@example.com/repo\n",
		"https://alice:p@" + secret + "/part@example.com/repo\r",
		"https://alice:p@" + secret + "/part@example.com/repo\t",
		" https://alice:p@" + secret + "/part@example.com/repo",
		"\nhttps://alice:p@" + secret + "/part@example.com/repo",
		"\thttps://alice:p@" + secret + "/part@example.com/repo",
		"unknown://alice:p@" + secret + "/part@example.com/repo ",
		"  //alice:" + secret + "@example.com/repo  ",
		"http:/alice:" + secret + "@example.com/repo",
		"https:/alice:" + secret + "@example.com/repo",
		"http:alice:" + secret + "@example.com/repo",
		"https:alice:" + secret + "@example.com/repo",
		"svn:/alice:" + secret + "@example.com/repo",
		"svn:alice:" + secret + "@example.com/repo",
		"svn+ssh:/alice:" + secret + "@example.com/repo",
		"svn+ssh:alice:" + secret + "@example.com/repo",
		"file:alice:" + secret + "@example.com/repo",
		"unknown:/alice:" + secret + "@example.com/repo",
		"http:///alice:" + secret + "@example.com/repo?token=" + qSecret,
		"https:///alice:" + secret + "@example.com/repo#" + fSecret,
		"https :/alice:" + secret + "@example.test/repo",
		"http?:/alice:" + secret + "@example.test/repo",
		"http/bad:/alice:" + secret + "@example.test/repo",
		"1http:/alice:" + secret + "@example.test/repo",
		":/alice:" + secret + "@example.test/repo",
		"https :alice:" + secret + "@example.test/repo",
		"1http:alice:" + secret + "@example.test/repo",
		"alice:" + secret + "@example.test/repo",
		"alice:" + secret + "@example.com/repo/next=https://other.example",
		"alice:" + secret + "@example.com/repo/next=https://bob:" + secret + "@other.example",
		"alice:pw://" + secret + "@example.test/repo",
		"user_name:pw://" + secret + "@example.test/repo",
		"user_name:pw:/" + secret + "@example.test/repo",
		"1alice:pw://" + secret + "@example.test/repo",
		"müller:pw://" + secret + "@example.test/repo",
		"alice:/" + secret + "@example.test/repo",
		"user_name://" + secret + "@example.test/repo",
		"alice:pw://" + secret + "?rest@example.test/repo",
		"user_name:pw://" + secret + "#rest@example.test/repo",
		"alice:/" + secret + "?rest@example.test/repo",
		"user_name:" + secret + "@example.test/repo",
		"1alice:" + secret + "@example.test/repo",
		"müller:" + secret + "@example.test/repo",
		"user_name:p:" + secret + "@example.test/repo",
		"https://alice:" + secret + "/part?tail@example.com/repo",
		"file:///tmp/repo?token=" + qSecret,
		"file:///tmp/repo#" + fSecret,
		"unknown://example.com/repo?token=" + qSecret + "#" + fSecret,
	} {
		_, _, badErr := Open(t.Context(), bad, nil)
		if !errors.Is(badErr, svn.ErrRAIllegalURL) {
			t.Errorf("Open(%q) = %v, want ErrRAIllegalURL", bad, badErr)
		}
		if badErr != nil && (strings.Contains(badErr.Error(), secret) || strings.Contains(badErr.Error(), qSecret) || strings.Contains(badErr.Error(), fSecret)) {
			t.Errorf("Open(%q) leaked secret in error: %v", bad, badErr)
		}
	}
}

//nolint:gosec // G101: synthetic URL fixtures testing RedactURL password masking
func TestRedactURLRFC3986AuthorityBoundaries(t *testing.T) {
	pw := "s3cr3t"
	qSec := "q-s3cr3t"
	fSec := "f-s3cr3t"
	for _, sc := range []struct {
		raw  string
		want string
	}{
		{
			raw:  "https://alice:" + pw + "@example.com/repo?token=" + qSec + "#" + fSec,
			want: "https://alice:xxxxx@example.com/repo",
		},
		{
			raw:  "https://alice:" + pw + "@host/%zz?token=user@" + qSec,
			want: "https://alice:xxxxx",
		},
		{
			raw:  "https://alice:" + pw + "@host/repo#frag=user@" + fSec + "%zz",
			want: "https://alice:xxxxx",
		},
		{
			raw:  "https://host/%zz?token=user:" + pw + "@" + qSec,
			want: "https://host/%zz",
		},
		{
			raw:  "https://alice:p@" + pw + "/part%zz?tail@host/repo",
			want: "https://alice:xxxxx",
		},
		{
			raw:  "https://alice:p@" + pw + "/part%zz#tail@host/repo",
			want: "https://alice:xxxxx",
		},
		{
			raw:  "https://alice:p@" + pw + "/part?q=%zz#tail@host/repo",
			want: "https://alice:xxxxx",
		},
		{
			raw:  "https://alice:p@" + pw + "/part#tail%zz@host/repo",
			want: "https://alice:xxxxx",
		},
		{
			raw:  "https://alice:p@" + pw + "/part\n@host/repo",
			want: "https://alice:xxxxx",
		},
		{
			raw:  "https://alice:p@" + pw + "/part\r@host/repo",
			want: "https://alice:xxxxx",
		},
		{
			raw:  "https://alice:p@" + pw + "/part\x00@host/repo",
			want: "https://alice:xxxxx",
		},
		{
			raw:  "https://alice:p@" + pw + "/part\x7f@host/repo",
			want: "https://alice:xxxxx",
		},
		{
			raw:  "https://alice:" + pw + "/part?tail@host/repo",
			want: "https://alice:xxxxx",
		},
		{
			raw:  "https://alice:" + pw + "/part#tail@host/repo",
			want: "https://alice:xxxxx",
		},
		{
			raw:  "https://alice:" + pw + "/part\n@host/repo",
			want: "https://alice:xxxxx",
		},
		{
			raw:  "https://alice:1234/" + pw + "%zz?tail@host/repo",
			want: "https://alice:xxxxx",
		},
		{
			raw:  "https://u@" + pw + "/part%zz?tail@host/repo",
			want: "https://u@xxxxx",
		},
		{
			raw:  "https://u@" + pw + "/part%zz#tail@host/repo",
			want: "https://u@xxxxx",
		},
		{
			raw:  "https://u@" + pw + "/part\n@host/repo",
			want: "https://u@xxxxx",
		},
		{
			raw:  "https://alice:p@" + pw + "/part@host/repo\x07",
			want: "https://alice:xxxxx@host/repo",
		},
		{
			raw:  "https://alice:p@" + pw + "/part@host/repo\n",
			want: "https://alice:xxxxx@host/repo",
		},
		{
			raw:  "https://alice:p@" + pw + "/part@host/repo\r",
			want: "https://alice:xxxxx@host/repo",
		},
		{
			raw:  "https://alice:p@" + pw + "/part@host/repo\t",
			want: "https://alice:xxxxx@host/repo",
		},
		{
			raw:  "https://alice:p@" + pw + "/part@host/repo\v",
			want: "https://alice:xxxxx@host/repo",
		},
		{
			raw:  "https://alice:p@" + pw + "/part@host/repo\f",
			want: "https://alice:xxxxx@host/repo",
		},
		{
			raw:  "https://alice:p@" + pw + "/part@host/repo ",
			want: "https://alice:xxxxx@host/repo",
		},
		{
			raw:  "https://alice:p@" + pw + "/part@host/repo\u00a0",
			want: "https://alice:xxxxx@host/repo",
		},
		{
			raw:  " https://alice:p@" + pw + "/part@host/repo",
			want: "https://alice:xxxxx@host/repo",
		},
		{
			raw:  "\nhttps://alice:p@" + pw + "/part@host/repo",
			want: "https://alice:xxxxx@host/repo",
		},
		{
			raw:  "\thttps://alice:p@" + pw + "/part@host/repo",
			want: "https://alice:xxxxx@host/repo",
		},
		{
			raw:  "  //alice:" + pw + "@host/repo  ",
			want: "//alice:xxxxx@host/repo",
		},
		{
			raw:  "\n//alice:p@" + pw + "/part@host/repo\n",
			want: "//alice:xxxxx@host/repo",
		},
		{
			raw:  "https://alice:1234\n",
			want: "https://alice:xxxxx",
		},
		{
			raw:  "https://alice:1234 ",
			want: "https://alice:xxxxx",
		},
		{
			raw:  "http://example.com:8080/repo\n",
			want: "http://example.com:8080/repo",
		},
		{
			raw:  "http:/alice:" + pw + "@example.com/repo",
			want: "http:/alice:xxxxx@example.com/repo",
		},
		{
			raw:  "HTTPS:/alice:" + pw + "@example.com/repo?tok=" + qSec + "#" + fSec,
			want: "HTTPS:/alice:xxxxx@example.com/repo",
		},
		{
			raw:  "http:alice:" + pw + "@example.com/repo?tok=" + qSec,
			want: "http:alice:xxxxx@example.com/repo",
		},
		{
			raw:  "https:alice:p@" + pw + "/part@example.com/repo\n",
			want: "https:alice:xxxxx@example.com/repo",
		},
		{
			raw:  "http:/alice:1234?rest@example.com/repo",
			want: "http:/alice:xxxxx",
		},
		{
			raw:  "http:/alice:p@" + pw + "/part?tail@example.com/repo",
			want: "http:/alice:xxxxx",
		},
		{
			raw:  "http:/alice:" + pw + "@host/repo?next=https://other.example",
			want: "http:/alice:xxxxx@host/repo",
		},
		{
			raw:  "http:alice:" + pw + "@host/repo?next=https://other.example",
			want: "http:alice:xxxxx@host/repo",
		},
		{
			raw:  "svn:/alice:" + pw + "@example.com/repo",
			want: "svn:/alice:xxxxx@example.com/repo",
		},
		{
			raw:  "svn+ssh:alice:" + pw + "@example.com/repo",
			want: "svn+ssh:alice:xxxxx@example.com/repo",
		},
		{
			raw:  "file:/alice:" + pw + "@example.com/repo",
			want: "file:/alice:xxxxx@example.com/repo",
		},
		{
			raw:  "dav:/alice:" + pw + "@example.com/repo",
			want: "dav:/alice:xxxxx@example.com/repo",
		},
		{
			raw:  "http:///alice:" + pw + "@example.com/repo?tok=" + qSec,
			want: "http:///alice:xxxxx@example.com/repo",
		},
		{
			raw:  "https:///alice:p@" + pw + "/part@example.com/repo",
			want: "https:///alice:xxxxx@example.com/repo",
		},
		{
			raw:  "https:\\\\alice:" + pw + "@example.com/repo",
			want: "https:\\\\alice:xxxxx@example.com/repo",
		},
		{
			raw:  "https :/alice:" + pw + "@example.test/repo",
			want: "https :/alice:xxxxx@example.test/repo",
		},
		{
			raw:  "http?:/alice:" + pw + "@example.test/repo?tok=" + qSec,
			want: "http",
		},
		{
			raw:  "http!:/alice:" + pw + "@example.test/repo?tok=" + qSec,
			want: "http!:/alice:xxxxx@example.test/repo",
		},
		{
			raw:  "http/bad:/alice:" + pw + "@example.test/repo",
			want: "http/bad:/alice:xxxxx@example.test/repo",
		},
		{
			raw:  "1http:/alice:" + pw + "@example.test/repo",
			want: "1http:/alice:xxxxx@example.test/repo",
		},
		{
			raw:  ":/alice:" + pw + "@example.test/repo",
			want: ":/alice:xxxxx@example.test/repo",
		},
		{
			raw:  "https :alice:" + pw + "@example.test/repo",
			want: "https :xxxxx@example.test/repo",
		},
		{
			raw:  "1http:alice:" + pw + "@example.test/repo",
			want: "1http:xxxxx@example.test/repo",
		},
		{
			raw:  "alice:" + pw + "@example.test/repo",
			want: "alice:xxxxx@example.test/repo",
		},
		{
			raw:  "alice:" + pw + "@example.com/repo/next=https://other.example",
			want: "alice:xxxxx@example.com/repo/next=https://other.example",
		},
		{
			raw:  "alice:" + pw + "@example.com/repo/next=https://bob:" + pw + "@other.example",
			want: "alice:xxxxx@other.example",
		},
		{
			raw:  "alice:pw://" + pw + "@example.test/repo",
			want: "alice:xxxxx@example.test/repo",
		},
		{
			raw:  "alice:pw://" + pw + "%zz@example.test/repo",
			want: "alice:xxxxx@example.test/repo",
		},
		{
			raw:  "user_name:pw://" + pw + "@example.test/repo",
			want: "user_name:xxxxx@example.test/repo",
		},
		{
			raw:  "user_name:pw:/" + pw + "@example.test/repo",
			want: "user_name:xxxxx@example.test/repo",
		},
		{
			raw:  "1alice:pw://" + pw + "@example.test/repo",
			want: "1alice:xxxxx@example.test/repo",
		},
		{
			raw:  "müller:pw://" + pw + "@example.test/repo",
			want: "müller:xxxxx@example.test/repo",
		},
		{
			raw:  "alice:/" + pw + "@example.test/repo",
			want: "alice:xxxxx@example.test/repo",
		},
		{
			raw:  "user_name://" + pw + "@example.test/repo",
			want: "user_name:xxxxx@example.test/repo",
		},
		{
			raw:  " alice:pw://" + pw + "@example.test/repo\n",
			want: "alice:xxxxx@example.test/repo",
		},
		{
			raw:  " user_name:pw://" + pw + "@example.test/repo ",
			want: "user_name:xxxxx@example.test/repo",
		},
		{
			raw:  "alice:pw://" + pw + "?rest@example.test/repo",
			want: "alice:xxxxx",
		},
		{
			raw:  "user_name:pw://" + pw + "#rest@example.test/repo",
			want: "user_name:xxxxx",
		},
		{
			raw:  "alice:/" + pw + "?rest@example.test/repo",
			want: "alice:xxxxx",
		},
		{
			raw:  ":/" + pw + "@example.test/repo",
			want: ":xxxxx@example.test/repo",
		},
		{
			raw:  ":" + pw + "@example.test/repo",
			want: ":xxxxx@example.test/repo",
		},
		{
			raw:  "user_name:" + pw + "@example.test/repo",
			want: "user_name:xxxxx@example.test/repo",
		},
		{
			raw:  "1alice:" + pw + "@example.test/repo",
			want: "1alice:xxxxx@example.test/repo",
		},
		{
			raw:  "müller:" + pw + "@example.test/repo",
			want: "müller:xxxxx@example.test/repo",
		},
		{
			raw:  "user_name:p:" + pw + "@example.test/repo",
			want: "user_name:xxxxx@example.test/repo",
		},
		{
			raw:  "alice:1234?rest@example.test/repo",
			want: "alice:xxxxx",
		},
		{
			raw:  "user_name:1234?rest@example.test/repo",
			want: "user_name:xxxxx",
		},
		{
			raw:  "1alice:1234#rest@example.test/repo",
			want: "1alice:xxxxx",
		},
		{
			raw:  "müller:1234\n@example.test/repo",
			want: "müller:xxxxx",
		},
		{
			// Untruncated invalid-port URLs without '@' (with or without a path)
			// must be preserved verbatim to match Apache Subversion CLI E170000
			// diagnostics (svn ls https://alice:badport; cmd/gosvn TestConnectErrors).
			raw:  "http://127.0.0.1:abc/x",
			want: "http://127.0.0.1:abc/x",
		},
		{
			raw:  "https://alice:badport",
			want: "https://alice:badport",
		},
		{
			raw:  "https://example.com:8080/repo%zz",
			want: "https://example.com:8080/repo%zz",
		},
		{
			raw:  "http://[fe80::1%25eth0]:8080/repo?tok=" + qSec,
			want: "http://[fe80::1%25eth0]:8080/repo",
		},
		{
			raw:  "http://münich.example:8080/repo?tok=" + qSec,
			want: "http://münich.example:8080/repo",
		},
		{
			raw:  "https://alice:p@" + pw + "/part@host/repo?q=%zz",
			want: "https://alice:xxxxx@host/repo",
		},
		{
			raw:  "https://alice:pa?ss" + pw + "@host/repo?tok=" + qSec,
			want: "https://alice:xxxxx",
		},
		{
			raw:  "https://alice:pa#ss" + pw + "@host/repo",
			want: "https://alice:xxxxx",
		},
		{
			raw:  "https://alice:" + pw + "\n@example.test/repo",
			want: "https://alice:xxxxx",
		},
		{
			raw:  "https://alice:" + pw + "\r@example.test/repo",
			want: "https://alice:xxxxx",
		},
		{
			raw:  "https://alice:" + pw + "\x00@example.test/repo",
			want: "https://alice:xxxxx",
		},
		{
			raw:  "https://alice:" + pw + "\x1b@example.test/repo",
			want: "https://alice:xxxxx",
		},
		{
			raw:  "https://alice:1234" + "\n@example.test/repo",
			want: "https://alice:xxxxx",
		},
		{
			raw:  "https://alice:1234?rest@host/repo",
			want: "https://alice:xxxxx",
		},
		{
			raw:  "https://alice:1234#rest@host/repo",
			want: "https://alice:xxxxx",
		},
		{
			raw:  "https://alice:p@" + pw + "?tail@host/repo",
			want: "https://alice:xxxxx",
		},
		{
			raw:  "https://alice:p@" + pw + "#tail@host/repo",
			want: "https://alice:xxxxx",
		},
		{
			raw:  "https://alice@" + pw + "?tail@host/repo",
			want: "https://alice@xxxxx",
		},
		{
			raw:  "https://u@" + pw + ":1234?tail@host/repo",
			want: "https://u@xxxxx",
		},
		{
			raw:  "https://alice:p@" + pw + "\n@host/repo",
			want: "https://alice:xxxxx",
		},
		{
			raw:  "https://alice@" + pw + "#tail@host/repo",
			want: "https://alice@xxxxx",
		},
		{
			raw:  "http://example.com:8080/repo?token=user@" + qSec,
			want: "http://example.com:8080/repo",
		},
	} {
		got := SanitizeURL(sc.raw)
		if got != sc.want || strings.Contains(got, pw) || strings.Contains(got, qSec) || strings.Contains(got, fSec) {
			t.Fatalf("SanitizeURL(%q) = %q, want %q", sc.raw, got, sc.want)
		}
	}
	complexPW := "p@ss:w0rd"
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "no_scheme",
			raw:  "alice:" + pw + "@example.com/repo",
			want: "alice:" + pw + "@example.com/repo",
		},
		{
			name: "username_only",
			raw:  "https://alice@example.com/repo",
			want: "https://alice@example.com/repo",
		},
		{
			name: "password_with_path",
			raw:  "https://alice:" + pw + "@example.com/svn/repo",
			want: "https://alice:xxxxx@example.com/svn/repo",
		},
		{
			name: "password_containing_at_and_colon",
			raw:  "svn://alice:" + complexPW + "@example.com:3690/repo",
			want: "svn://alice:xxxxx@example.com:3690/repo",
		},
		{
			name: "password_with_pathless_query_containing_at",
			raw:  "http://alice:" + pw + "@example.com?x=y@z",
			want: "http://alice:xxxxx@example.com?x=y@z",
		},
		{
			name: "password_with_pathless_fragment_containing_at",
			raw:  "http://alice:" + pw + "@example.com#frag:a@b",
			want: "http://alice:xxxxx@example.com#frag:a@b",
		},
		{
			name: "no_userinfo_pathless_query_with_colon_and_at_unchanged",
			raw:  "http://example.com?x=a:b@c",
			want: "http://example.com?x=a:b@c",
		},
		{
			name: "no_userinfo_pathless_fragment_with_colon_and_at_unchanged",
			raw:  "http://example.com#x=a:b@c",
			want: "http://example.com#x=a:b@c",
		},
		{
			name: "username_only_with_query_colon_and_at_unchanged",
			raw:  "http://alice@example.com?x=a:b@c",
			want: "http://alice@example.com?x=a:b@c",
		},
		{
			name: "host_port_with_query_at_unchanged",
			raw:  "http://example.com:8080?x=a@b",
			want: "http://example.com:8080?x=a@b",
		},
		{
			name: "host_empty_port_with_query_at_unchanged",
			raw:  "http://example.com:?x=a@b",
			want: "http://example.com:?x=a@b",
		},
		{
			name: "svn_host_port_with_query_at_unchanged",
			raw:  "svn://example.com:3690?x=a@b",
			want: "svn://example.com:3690?x=a@b",
		},
		{
			name: "svn_password_with_pathless_query_containing_at",
			raw:  "svn://alice:" + pw + "@example.com?x=y@z",
			want: "svn://alice:xxxxx@example.com?x=y@z",
		},
		{
			name: "ipv6_host_with_query_colon_and_at_unchanged",
			raw:  "http://[::1]?x=a:b@c",
			want: "http://[::1]?x=a:b@c",
		},
		{
			name: "ipv6_host_empty_port_with_query_colon_and_at_unchanged",
			raw:  "http://[::1]:?x=a:b@c",
			want: "http://[::1]:?x=a:b@c",
		},
		{
			name: "ipv6_host_port_with_query_colon_and_at_unchanged",
			raw:  "http://[::1]:8080?x=a:b@c",
			want: "http://[::1]:8080?x=a:b@c",
		},
		{
			name: "ipv6_host_with_password",
			raw:  "http://alice:" + pw + "@[::1]:8080?x=a:b@c",
			want: "http://alice:xxxxx@[::1]:8080?x=a:b@c",
		},
		{
			name: "ipv6_host_with_escaped_zone_unchanged",
			raw:  "http://[fe80::1%25eth0]?x=a:b@c",
			want: "http://[fe80::1%25eth0]?x=a:b@c",
		},
		{
			name: "malformed_ipv6_unescaped_zone_with_question_mark",
			raw:  "https://[fe80::1%eth0]?part:" + pw + "@host/repo",
			want: "https://[fe80:xxxxx@host/repo",
		},
		{
			name: "opaque_url_containing_scheme_sep_unchanged",
			raw:  "urn:foo://a:b@c",
			want: "urn:foo://a:b@c",
		},
		{
			name: "malformed_scheme_with_question_mark_before_scheme_sep",
			raw:  "http?://alice:" + pw + "@host/repo",
			want: "http?://alice:xxxxx@host/repo",
		},
		{
			name: "malformed_scheme_with_slash_before_scheme_sep",
			raw:  "http/bad://alice:" + pw + "@host/repo",
			want: "http/bad://alice:xxxxx@host/repo",
		},
		{
			name: "malformed_scheme_with_hash_before_scheme_sep",
			raw:  "http#bad://alice:" + pw + "@host/repo",
			want: "http#bad://alice:xxxxx@host/repo",
		},
		{
			name: "unicode_host_with_query_colon_and_at_unchanged",
			raw:  "http://münich.example?x=a:b@c",
			want: "http://münich.example?x=a:b@c",
		},
		{
			name: "unicode_host_port_with_query_colon_and_at_unchanged",
			raw:  "http://münich.example:8080?x=a:b@c",
			want: "http://münich.example:8080?x=a:b@c",
		},
		{
			name: "malformed_username_with_percent20_and_question_mark",
			raw:  "https://user%20name?part:" + pw + "@host/repo",
			want: "https://user%20name?part:xxxxx@host/repo",
		},
		{
			name: "malformed_username_with_space_and_question_mark_before_colon",
			raw:  "https://user name?part:" + pw + "@host/repo",
			want: "https://user name?part:xxxxx@host/repo",
		},
		{
			name: "malformed_username_with_space_port_and_question_mark",
			raw:  "https://user name:8080?part:" + pw + "@host/repo",
			want: "https://user name:xxxxx@host/repo",
		},
		{
			name: "malformed_invalid_bracketed_host_with_question_mark",
			raw:  "https://[a:b]?part:" + pw + "@host/repo",
			want: "https://[a:xxxxx@host/repo",
		},
		{
			name: "malformed_password_with_at_hash_and_bad_escape_in_fragment",
			raw:  "https://alice:p@ss#" + pw + "%zz@other.invalid/repo",
			want: "https://alice:xxxxx@other.invalid/repo",
		},
		{
			name: "malformed_simple_host_with_bad_escape_in_fragment",
			raw:  "https://alice#part:" + pw + "%zz@host/repo",
			want: "https://alice#part:xxxxx@host/repo",
		},
		{
			name: "malformed_username_only_with_bad_escape_in_fragment",
			raw:  "https://alice@host#part:" + pw + "%zz@other.invalid/repo",
			want: "https://alice@host#part:xxxxx@other.invalid/repo",
		},
		{
			name: "valid_simple_host_with_valid_escape_in_fragment_unchanged",
			raw:  "https://example.com#x=a:b%20c@d",
			want: "https://example.com#x=a:b%20c@d",
		},
		{
			name: "scheme_relative_authority_password",
			raw:  "//alice:" + pw + "@host/repo",
			want: "//alice:xxxxx@host/repo",
		},
		{
			name: "scheme_relative_authority_password_with_nested_scheme_in_query",
			raw:  "//alice:" + pw + "@host/repo?next=https://example.com",
			want: "//alice:xxxxx@host/repo?next=https://example.com",
		},
		{
			name: "scheme_relative_authority_without_password",
			raw:  "//host/repo",
			want: "//host/repo",
		},
		{
			name: "malformed_password_with_question_mark",
			raw:  "https://alice:pa?ss@example.com/repo",
			want: "https://alice:xxxxx@example.com/repo",
		},
		{
			name: "malformed_password_with_hash",
			raw:  "https://alice:pa#ss@example.com/repo",
			want: "https://alice:xxxxx@example.com/repo",
		},
		{
			name: "malformed_password_with_at_space_and_question_mark",
			raw:  "https://alice:p@ss word?s3cr3t@example.com/repo",
			want: "https://alice:xxxxx@example.com/repo",
		},
		{
			name: "malformed_password_with_slash",
			raw:  "https://alice:" + pw + "/part@host/repo",
			want: "https://alice:xxxxx@host/repo",
		},
		{
			name: "malformed_password_with_multiple_slashes",
			raw:  "https://alice:" + pw + "/a/b@host/repo",
			want: "https://alice:xxxxx@host/repo",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := RedactURL(tc.raw); got != tc.want {
				t.Fatalf("RedactURL(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestRegisterPanicsAndNilFactorySession(t *testing.T) {
	t.Cleanup(func() {
		registry.Lock()
		delete(registry.factories, "ra-nil-session")
		delete(registry.factories, "ra-fail-secret")
		delete(registry.factories, "ra-opaque")
		registry.Unlock()
	})
	assertPanics := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Fatalf("%s did not panic", name)
			}
		}()
		fn()
	}
	assertPanics("empty scheme", func() {
		Register("   ", func(context.Context, *url.URL, *Callbacks) (Session, string, error) { return nil, "", nil })
	})
	assertPanics("nil factory", func() {
		Register("ra-nil-factory", nil)
	})
	Register("ra-nil-session", func(context.Context, *url.URL, *Callbacks) (Session, string, error) {
		return nil, "", nil //nolint:nilnil // intentionally returning (nil, "", nil) to test Open's guard
	})
	assertPanics("duplicate scheme", func() {
		Register("RA-NIL-SESSION", func(context.Context, *url.URL, *Callbacks) (Session, string, error) { return nil, "", nil })
	})
	if _, _, err := Open(t.Context(), "ra-nil-session://example.com/repo", nil); !errors.Is(err, svn.ErrRACannotCreateSession) {
		t.Fatalf("nil session factory error = %v, want ErrRACannotCreateSession", err)
	}

	const secret = "top-s3cr3t"
	Register("ra-fail-secret", func(context.Context, *url.URL, *Callbacks) (Session, string, error) {
		return nil, "", errors.New("boom")
	})
	_, _, err := Open(t.Context(), "ra-fail-secret://alice:"+secret+"@example.com?x=y@z", nil)
	if !errors.Is(err, svn.ErrRACannotCreateSession) || strings.Contains(err.Error(), secret) {
		t.Fatalf("factory failure leaked password or wrong code: %v", err)
	}

	// Custom registered drivers must continue to receive opaque and single-slash URLs.
	Register("ra-opaque", func(_ context.Context, parsed *url.URL, _ *Callbacks) (Session, string, error) {
		return &stubSession{url: parsed.String()}, parsed.String(), nil
	})
	for _, customURL := range []string{"ra-opaque:custom/target", "ra-opaque:/custom/target"} {
		sess, corrected, openErr := Open(t.Context(), customURL, nil)
		if openErr != nil || sess == nil || corrected != customURL {
			t.Fatalf("Open(%q) = (%v, %q, %v), want custom factory session", customURL, sess, corrected, openErr)
		}
		_ = sess.Close()
	}
}
