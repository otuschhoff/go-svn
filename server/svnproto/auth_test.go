package svnproto

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/auth"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/server"
	"github.com/otuschhoff/go-svn/server/authz"
	"github.com/otuschhoff/go-svn/server/userdb"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	hello   = "( 2 ( edit-pipeline ) 12:svn://h/repo ) "
	private = "anon-access = none\npassword-db = passwd\n"
)

func TestCRAMClient(t *testing.T) {
	s := newServer(t)
	configure(t, s, private, "[users]\na = b\n")
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	served := make(chan error, 1)
	go func() { served <- s.Serve(l) }()
	defer func() {
		if stopErr := errors.Join(s.Shutdown(ctx), <-served); !errors.Is(stopErr, ErrServerClosed) {
			t.Errorf("shutdown: %v", stopErr)
		}
	}()
	calls := 0
	callbacks := &ra.Callbacks{Auth: auth.Baton{Prompt: auth.Prompt{Simple: func(context.Context, string, string, bool) (*auth.Credentials, error) {
		calls++
		if calls == 1 {
			return &auth.Credentials{Username: "a", Password: "wrong"}, nil
		}
		return &auth.Credentials{Username: "a", Password: "b"}, nil
	}}}}
	session, _, err := ra.Open(ctx, "svn://"+l.Addr().String()+"/repo", callbacks)
	if err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, session)
	if rev, err := session.LatestRevision(ctx); err != nil || rev != 0 || calls != 2 {
		t.Fatalf("latest %d, prompts %d: %v", rev, calls, err)
	}
}

func TestAuthFailures(t *testing.T) {
	s := newServer(t)
	for _, tc := range []struct{ config, input, want string }{
		{"[sasl]\nuse-sasl = true\n", "", "125009 101:SASL requested but not compiled in; set 'use-sasl' to 'false' or recompile svnserve with SASL support"},
		{private, "( EXTERNAL ( ) ) ", "Must authenticate with listed mechanism"},
		{private, "( CRAM-MD5 ( ) ) 3:bad ", "Malformed client response in authentication"},
		{private, "( CRAM-MD5 ( ) ) 34:a 00000000000000000000000000000000 ", "Username not found"},
	} {
		configure(t, s, tc.config, "")
		var out bytes.Buffer
		err := s.ServeConn(t.Context(), struct {
			io.Reader
			io.Writer
		}{strings.NewReader(hello + tc.input), &out}, "")
		if err == nil || !strings.Contains(out.String(), tc.want) {
			t.Fatalf("want %q: %v: %s", tc.want, err, out.String())
		}
	}
}

func TestMustHaveAccess(t *testing.T) {
	s := newServer(t)
	ctx := t.Context()
	input := hello + "( ANONYMOUS ( ) ) ( ANONYMOUS ( ) ) ( EXTERNAL ( 0: ) ) "
	var out bytes.Buffer
	c := connection{reader: rasvn.NewReader(strings.NewReader(input)), writer: rasvn.NewWriter(&out), tunnelUser: "éVe"}
	if err := c.handshake(ctx, s); err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, c.session)
	rules, err := authz.Parse(strings.NewReader("[/]\n* = r\néVE = rw\n[/denied]\n* =\n"), nil)
	if err != nil {
		t.Fatal(err)
	}
	c.cfg.Authz, c.cfg.ForceUsernameCase = rules, "upper"
	check := func(path string, write, username bool, wantErr error, wire string) {
		t.Helper()
		out.Reset()
		if err := c.mustHaveAccess(ctx, path, write, username); !errors.Is(err, wantErr) || out.String() != wire {
			t.Fatalf("%s: %v: %s", path, err, out.String())
		}
	}
	const trivial = "( success ( ( ) 0: ) ) "
	check("/", false, false, nil, trivial)
	c.cfg.AuthAccess = server.ReadAccess
	check("/", true, false, svn.ErrRANotAuthorized, "")
	c.cfg.AuthAccess = server.WriteAccess
	c.cfg.Realm = "test"
	check("/", false, true, nil, "( success ( ( EXTERNAL ) 4:test ) ) ( failure ( 39:Must authenticate with listed mechanism ) ) ( success ( ) ) ")
	if c.user != "éVe" {
		t.Fatal("authz case conversion changed the session identity")
	}
	check("/", true, true, nil, trivial)
	check("/denied", false, false, svn.ErrRANotAuthorized, "")
}

func TestDemandRechecksAuthz(t *testing.T) {
	s := newServer(t)
	configure(t, s, "authz-db = authz\nrealm = test\n", "")
	input := hello + "( ANONYMOUS ( ) ) ( EXTERNAL ( 0: ) ) "
	var out bytes.Buffer
	c := connection{reader: rasvn.NewReader(strings.NewReader(input)), writer: rasvn.NewWriter(&out), tunnelUser: "alice"}
	if err := c.handshake(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	defer testutil.Close(t, c.session)
	out.Reset()
	if err := c.mustHaveAccess(t.Context(), "/", false, false); !errors.Is(err, svn.ErrRANotAuthorized) || c.user != "alice" {
		t.Fatalf("expected authenticated denial: %v", err)
	}
	if out.String() != "( success ( ( EXTERNAL ) 4:test ) ) ( success ( ) ) " {
		t.Fatal(out.String())
	}
}

func TestCRAMInvalidHostnameFallback(t *testing.T) {
	users, err := userdb.Parse(strings.NewReader("[users]\nalice = s3cr3t\n"))
	if err != nil {
		t.Fatal(err)
	}
	origHostname := cachedHostname
	t.Cleanup(func() { cachedHostname = origHostname })

	for _, tc := range []struct {
		name string
		host string
	}{
		{name: "non-ASCII", host: "höst.example"},
		{name: "unicode-whitespace", host: "host\u00a0name"},
		{name: "ascii-space-and-brackets", host: "bad <host>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cachedHostname = func() (string, error) { return tc.host, nil }
			serverConn, clientConn := net.Pipe()
			defer testutil.Close(t, serverConn)
			defer testutil.Close(t, clientConn)

			clientErr := make(chan error, 1)
			go func() {
				defer func() { _ = clientConn.Close() }()
				reader := rasvn.NewReader(clientConn)
				writer := rasvn.NewWriter(clientConn)
				item, err := reader.DecodeLimited(maxControlItems, maxControlBytes)
				if err != nil {
					clientErr <- err
					return
				}
				var status, challenge string
				if err = rasvn.ParseTuple(item.List, "w(c)", &status, &challenge); err != nil {
					clientErr <- err
					return
				}
				if status != wireStep || !strings.HasSuffix(challenge, "@localhost>") {
					clientErr <- errors.New("unexpected challenge: " + status + " " + challenge)
					return
				}
				mac := hmac.New(md5.New, []byte("s3cr3t"))
				mac.Write([]byte(challenge))
				resp := "alice " + hex.EncodeToString(mac.Sum(nil))
				if err = writer.Encode(rasvn.String([]byte(resp))); err != nil {
					clientErr <- err
					return
				}
				clientErr <- writer.Flush()
			}()

			c := connection{
				reader: rasvn.NewReader(serverConn),
				writer: rasvn.NewWriter(serverConn),
				cfg:    &server.RepoConfig{Users: users},
			}
			user, failure, err := c.cram()
			testutil.Close(t, serverConn)
			cErr := <-clientErr
			if err != nil || failure != "" || user != "alice" {
				t.Fatalf("cram() = (%q, %q, %v) (client: %v), want (\"alice\", \"\", nil)", user, failure, err, cErr)
			}
			if cErr != nil {
				t.Fatalf("client side failed: %v", cErr)
			}
		})
	}
}
