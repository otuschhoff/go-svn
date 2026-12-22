package rasvn

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"net"
	"net/url"
	"runtime"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/auth"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

func TestNormalizeContextErrorClosed(t *testing.T) {
	cause := &net.OpError{Op: "read", Err: net.ErrClosed}
	err := normalizeContextError(t.Context(), cause)
	if !errors.Is(err, svn.ErrRASvnConnectionClosed) || !errors.Is(err, cause) {
		t.Fatalf("closed connection: %v", err)
	}
}

func TestSVNEndpoint(t *testing.T) {
	for _, host := range []string{"host", "host:3690", "host:03690"} {
		u := &url.URL{Host: host, User: url.UserPassword("alice", "secret"), Path: "/repo"}
		address, prefix := svnEndpoint(u)
		if address != "host:3690" || prefix != "<svn://host:3690> " {
			t.Error("wrong default endpoint or realm")
		}
	}
}

func TestListStopsOnHandlerError(t *testing.T) {
	stream := &bufferStream{bytes.NewBufferString("( success ( ( ) 0: ) ) ( 1:a file ) done ( success ( ) ) ")}
	session := &Session{conn: newConnection(stream, nil, "", "", false), capabilities: map[string]bool{string(ra.CapabilityList): true}}
	stop := errors.New("stop listing")
	err := session.List(t.Context(), "", 1, nil, svn.DepthFiles, svn.DirentKind, func(path string, entry *svn.Dirent) error {
		if path != "a" || entry.Kind != svn.NodeFile {
			t.Fatalf("unexpected list entry %q: %#v", path, entry)
		}
		return stop
	})
	if err != stop { //nolint:errorlint // Check callback identity, not only whether the error chain contains stop.
		t.Fatalf("list error = %v", err)
	}
	if item, err := session.conn.reader.Decode(); err != nil || item.Word != "done" {
		t.Fatalf("next item = %#v, error = %v", item, err)
	}
}

func TestAnonymousHandshake(t *testing.T) {
	clientStream, serverStream := net.Pipe()
	defer testutil.Close(t, clientStream)
	defer testutil.Close(t, serverStream)
	serverDone := make(chan error, 1)
	go func() {
		reader, writer := NewReader(serverStream), NewWriter(serverStream)
		if err := writeTestItem(writer, response("success", Number(2), Number(2), List(), List(Word("edit-pipeline")))); err != nil {
			serverDone <- err
			return
		}
		clientGreeting, err := reader.Decode()
		if err != nil {
			serverDone <- err
			return
		}
		if clientGreeting.Kind != ListKind || clientGreeting.List[0].Number != 2 {
			serverDone <- malformed("unexpected client greeting")
			return
		}
		if err = writeTestItem(writer, response("success", List(Word("ANONYMOUS")), String([]byte("realm")))); err != nil {
			serverDone <- err
			return
		}
		authResponse, err := reader.Decode()
		if err != nil {
			serverDone <- err
			return
		}
		if authResponse.List[0].Word != "ANONYMOUS" {
			serverDone <- malformed("unexpected mechanism")
			return
		}
		if err := writeTestItem(writer, List(Word("success"), List())); err != nil {
			serverDone <- err
			return
		}
		serverDone <- writeTestItem(writer, response("success", String([]byte("uuid")), String([]byte("svn://host/repo")), List(Word("mergeinfo"))))
	}()

	conn := newConnection(clientStream, &ra.Callbacks{}, "", "", false)
	info, err := conn.handshake(context.Background(), "svn://host/repo/trunk")
	if err != nil {
		t.Fatal(err)
	}
	if info.uuid != "uuid" || info.repositoryURL != "svn://host/repo" || !info.capabilities["mergeinfo"] {
		t.Fatalf("handshake info = %#v", info)
	}
	if err := <-serverDone; err != nil {
		t.Fatal(err)
	}
}

func TestSASLInitialResponse(t *testing.T) {
	for _, tc := range []struct {
		name     string
		tunneled bool
		offer    []string
		want     string
	}{
		{"tunnel priority", true, []string{"ANONYMOUS", "EXTERNAL", "CRAM-MD5"}, "( EXTERNAL ( 0: ) ) "},
		{"tunnel identity", true, []string{"EXTERNAL"}, "( EXTERNAL ( 0: ) ) "},
		{"anonymous", false, []string{"EXTERNAL", "CRAM-MD5", "ANONYMOUS"}, "( ANONYMOUS ( 0: ) ) "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := &bufferStream{new(bytes.Buffer)}
			conn := newConnection(wire, nil, "url-user", "", tc.tunneled)
			conn.reader = NewReader(bytes.NewBufferString("( success ( ) ) "))
			if err := conn.runSASL(t.Context(), tc.offer, "realm"); err != nil {
				t.Fatal(err)
			}
			if wire.String() != tc.want {
				t.Fatalf("sent %q, want %q", wire.String(), tc.want)
			}
		})
	}
}

func TestSASLNoMechanisms(t *testing.T) {
	for _, mech := range []string{"UNKNOWN", "EXTERNAL", "PLAIN"} {
		t.Run(mech, func(t *testing.T) {
			wire := &bufferStream{new(bytes.Buffer)}
			conn := newConnection(wire, nil, "", "", mech == "PLAIN")
			conn.reader = NewReader(bytes.NewBufferString("( success ( ) ) "))
			conn.callbacks.Auth.Prompt.Simple = func(context.Context, string, string, bool) (*auth.Credentials, error) {
				t.Error("prompted for unusable mechanism")
				return &auth.Credentials{Username: "user", Password: "secret"}, nil
			}
			err := conn.runSASL(t.Context(), []string{mech}, "realm")
			if !errors.Is(err, svn.ErrRASvnNoMechanisms) || wire.Len() != 0 {
				t.Fatalf("error = %v, wrote %d bytes", err, wire.Len())
			}
		})
	}
}

func TestSASLConfidentialPlain(t *testing.T) {
	wire := &bufferStream{new(bytes.Buffer)}
	conn := newConnection(wire, nil, "u", "p", false)
	conn.confidential = true
	conn.reader = NewReader(bytes.NewBufferString("( success ( ) ) "))
	if err := conn.runSASL(t.Context(), []string{"PLAIN"}, "realm"); err != nil {
		t.Fatal(err)
	}
	if wire.String() != "( PLAIN ( 8:AHUAcA== ) ) " {
		t.Fatalf("sent %q", wire.String())
	}
}

func TestSASLAuthorizationErrors(t *testing.T) {
	for _, tc := range []struct {
		name, mechanism, password, reply, want string
	}{
		{"no password", "CRAM-MD5", "", "", "Can't get password"},
		{"last rejection", "CRAM-MD5", "bad", "( failure ( 5:first ) ) ( step ( 1:x ) ) ( failure ( 4:last ) ) ", "Authentication error from server: last"},
		{"anonymous rejected", "ANONYMOUS", "", "( failure ( 6:denied ) ) ", "Authentication error from server: denied"},
		{"unexpected argument", "EXTERNAL", "", "( success ( 0: ) ) ", "Unexpected server response to authentication"},
		{"missing challenge", "CRAM-MD5", "bad", "( success ( ) ) ", "Unexpected server response to authentication"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := newConnection(&bufferStream{new(bytes.Buffer)}, nil, "user", tc.password, true)
			conn.reader = NewReader(bytes.NewBufferString(tc.reply))
			if tc.password != "" {
				second := "also bad"
				conn.callbacks.Auth.DefaultPassword = &second
			}
			err := conn.runSASL(t.Context(), []string{tc.mechanism}, "realm")
			if !errors.Is(err, svn.ErrRANotAuthorized) || err.Error() != tc.want {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestCRAMMD5RFC2195Vector(t *testing.T) {
	clientStream, serverStream := net.Pipe()
	defer testutil.Close(t, clientStream)
	defer testutil.Close(t, serverStream)
	serverDone := make(chan error, 1)
	challenge := "<1896.697170952@postoffice.reston.mci.net>"
	go func() {
		reader, writer := NewReader(serverStream), NewWriter(serverStream)
		response, err := reader.Decode()
		if err != nil {
			serverDone <- err
			return
		}
		if response.List[0].Word != "CRAM-MD5" || len(response.List[1].List) != 0 {
			defer testutil.Close(t, serverStream)
			serverDone <- malformed("unexpected mechanism")
			return
		}
		if err = writeTestItem(writer, List(Word("step"), List(String([]byte(challenge))))); err != nil {
			serverDone <- err
			return
		}
		token, err := reader.Decode()
		if err != nil {
			serverDone <- err
			return
		}
		if got, want := string(token.String), "tim b913a602c7eda7a495b4e6e7334d3890"; got != want {
			serverDone <- malformed("CRAM response %q, want %q", got, want)
			return
		}
		serverDone <- writeTestItem(writer, List(Word("success"), List()))
	}()
	conn := newConnection(clientStream, &ra.Callbacks{}, "tim", "tanstaaftanstaaf", false)
	if err := conn.runSASL(context.Background(), []string{"CRAM-MD5"}, "realm"); err != nil {
		t.Fatal(err)
	}
	if err := <-serverDone; err != nil {
		t.Fatal(err)
	}
}

func TestCRAMMD5RetriesNextCredential(t *testing.T) {
	clientStream, serverStream := net.Pipe()
	defer testutil.Close(t, clientStream)
	defer testutil.Close(t, serverStream)
	serverDone := make(chan error, 1)
	challenge := "<retry@example>"
	go func() {
		reader, writer := NewReader(serverStream), NewWriter(serverStream)
		for attempt := 0; attempt < 2; attempt++ {
			response, err := reader.Decode()
			if err != nil {
				serverDone <- err
				return
			}
			if response.List[0].Word != "CRAM-MD5" {
				serverDone <- malformed("unexpected mechanism")
				return
			}
			if err = writeTestItem(writer, List(Word("step"), List(String([]byte(challenge))))); err != nil {
				serverDone <- err
				return
			}
			token, err := reader.Decode()
			if err != nil {
				serverDone <- err
				return
			}
			if attempt == 0 {
				if err := writeTestItem(writer, List(Word("failure"), List(String([]byte("bad password"))))); err != nil {
					serverDone <- err
					return
				}
				continue
			}
			mac := hmac.New(md5.New, []byte("correct"))
			_, _ = mac.Write([]byte(challenge))
			want := "user " + hex.EncodeToString(mac.Sum(nil))
			if string(token.String) != want {
				serverDone <- malformed("retry response %q, want %q", token.String, want)
				return
			}
			serverDone <- writeTestItem(writer, List(Word("success"), List()))
		}
	}()
	prompted := 0
	callbacks := &ra.Callbacks{Auth: auth.Baton{Prompt: auth.Prompt{Simple: func(context.Context, string, string, bool) (*auth.Credentials, error) {
		prompted++
		return &auth.Credentials{Username: "user", Password: "correct"}, nil
	}}}}
	conn := newConnection(clientStream, callbacks, "user", "wrong", false)
	if err := conn.runSASL(context.Background(), []string{"CRAM-MD5"}, "realm"); err != nil {
		t.Fatal(err)
	}
	if prompted != 1 {
		t.Fatalf("prompt calls = %d, want 1", prompted)
	}
	if err := <-serverDone; err != nil {
		t.Fatal(err)
	}
}

func TestSASLReturnsCredentialProviderError(t *testing.T) {
	clientStream, serverStream := net.Pipe()
	defer testutil.Close(t, clientStream)
	defer testutil.Close(t, serverStream)
	go func() {
		reader, writer := NewReader(serverStream), NewWriter(serverStream)
		_, _ = reader.Decode()
		_ = writeTestItem(writer, List(Word("step"), List(String([]byte("challenge")))))
		_, _ = reader.Decode()
		_ = writeTestItem(writer, List(Word("failure"), List(String([]byte("bad password")))))
	}()
	callbacks := &ra.Callbacks{Auth: auth.Baton{Prompt: auth.Prompt{Simple: func(context.Context, string, string, bool) (*auth.Credentials, error) {
		return nil, context.Canceled
	}}}}
	conn := newConnection(clientStream, callbacks, "user", "wrong", false)
	if err := conn.runSASL(context.Background(), []string{"CRAM-MD5"}, "realm"); !errors.Is(err, context.Canceled) {
		t.Fatalf("SASL error = %v", err)
	}
}

func TestHandshakeCancellationInterruptsRead(t *testing.T) {
	clientStream, serverStream := net.Pipe()
	defer testutil.Close(t, serverStream)
	conn := newConnection(clientStream, &ra.Callbacks{}, "", "", false)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := conn.handshake(ctx, "svn://host/repo")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("handshake error = %v", err)
	}
}

func TestCanceledReadsDoNotLeakGoroutines(t *testing.T) {
	baseline := runtime.NumGoroutine()
	for range 20 {
		clientStream, serverStream := net.Pipe()
		conn := newConnection(clientStream, &ra.Callbacks{}, "", "", false)
		ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
		_, err := conn.handshake(ctx, "svn://host/repo")
		cancel()
		testutil.Close(t, clientStream)
		testutil.Close(t, serverStream)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("handshake error = %v", err)
		}
	}
	deadline := time.Now().Add(time.Second)
	for runtime.NumGoroutine() > baseline+2 && time.Now().Before(deadline) {
		runtime.Gosched()
	}
	if current := runtime.NumGoroutine(); current > baseline+2 {
		t.Fatalf("goroutines grew from %d to %d", baseline, current)
	}
}

func response(status string, items ...Item) Item { return List(Word(status), List(items...)) }

func writeTestItem(writer *Writer, item Item) error {
	if err := writer.Encode(item); err != nil {
		return err
	}
	return writer.Flush()
}
