package rasvn

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

var errPolicy = errors.New("blocked by policy")

const testGreeting = "( success ( 2 2 ( ) ( edit-pipeline ) ) ) ( success ( ( ) 0: ) ) ( success ( 4:uuid 15:svn://host/repo ( ) ) ) "

// listenGreeting starts a server that greets each connection, and counts them.
func listenGreeting(t *testing.T) (string, func() int) {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	accepted := make(chan struct{}, 100)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			accepted <- struct{}{}
			go func() {
				_, _ = io.WriteString(conn, testGreeting)
				_, _ = io.Copy(io.Discard, conn)
				_ = conn.Close()
			}()
		}
	}()
	t.Cleanup(func() { _ = listener.Close(); <-done })
	return listener.Addr().String(), func() int { return len(accepted) }
}

func TestDialContextAddress(t *testing.T) {
	t.Parallel()
	for rawURL, want := range map[string]string{
		"svn://name.invalid/repo":         "name.invalid:3690",
		"svn://name.invalid:4000/repo":    "name.invalid:4000",
		"svn://user:pw@name.invalid/repo": "name.invalid:3690",
		"svn://[2001:db8::1]/repo":        "[2001:db8::1]:3690",
		"svn://[2001:db8::1]:4000/repo":   "[2001:db8::1]:4000",
		"svn://192.0.2.1/repo":            "192.0.2.1:3690",
	} {
		var calls []string
		_, _, err := ra.Open(t.Context(), rawURL, &ra.Callbacks{DialContext: func(_ context.Context, network, address string) (net.Conn, error) {
			calls = append(calls, network+" "+address)
			return nil, errPolicy
		}})
		if !errors.Is(err, errPolicy) {
			t.Errorf("%s: %v", rawURL, err)
		}
		if len(calls) != 1 || calls[0] != "tcp "+want {
			t.Errorf("%s: dialed %q, want one call for %s", rawURL, calls, want)
		}
	}
}

func TestDialContextRefusalDoesNotFallBack(t *testing.T) {
	t.Parallel()
	address, accepted := listenGreeting(t)
	var seen []string
	refuse := &net.Dialer{Control: func(_, target string, _ syscall.RawConn) error {
		seen = append(seen, target)
		return errPolicy
	}}
	cause := &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}
	for name, tt := range map[string]struct {
		dial func(context.Context, string, string) (net.Conn, error)
		want error
	}{
		"control":      {refuse.DialContext, errPolicy},
		"system error": {func(context.Context, string, string) (net.Conn, error) { return nil, errors.Join(errPolicy, cause) }, errPolicy},
		"lookup error": {func(context.Context, string, string) (net.Conn, error) {
			return nil, &net.DNSError{IsNotFound: true, UnwrapErr: errPolicy}
		}, errPolicy},
		"no connection": {func(context.Context, string, string) (net.Conn, error) { return nil, nil }, errNilConnection}, //nolint:nilnil // the faulty result under test
	} {
		if _, _, err := ra.Open(t.Context(), "svn://"+address+"/repo", &ra.Callbacks{DialContext: tt.dial}); !errors.Is(err, tt.want) {
			t.Errorf("%s: %v, want %v", name, err, tt.want)
		}
	}
	if len(seen) != 1 || netip.MustParseAddrPort(seen[0]).String() != address {
		t.Errorf("Control saw %q, want %s", seen, address)
	}
	if n := accepted(); n != 0 {
		t.Errorf("%d connections in spite of the refusal", n)
	}
}

func TestDialContextCancellation(t *testing.T) {
	t.Parallel()
	block := &ra.Callbacks{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(10*time.Millisecond, cancel)
	if _, _, err := ra.Open(ctx, "svn://name.invalid/repo", block); !errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("canceled: %v", err)
	}
	ctx, cancel = context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if _, _, err := ra.Open(ctx, "svn://name.invalid/repo", block); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		t.Errorf("timed out: %v", err)
	}
	// The standard dialer reports both in the same way.
	address, _ := listenGreeting(t)
	ctx, cancel = context.WithCancel(t.Context())
	cancel()
	if _, _, err := ra.Open(ctx, "svn://"+address+"/repo", &ra.Callbacks{DialContext: (&net.Dialer{}).DialContext}); !errors.Is(err, context.Canceled) {
		t.Errorf("standard dialer: %v", err)
	}
}

func TestDialContextSessions(t *testing.T) {
	t.Parallel()
	address, accepted := listenGreeting(t)
	counting := func(count *int) *ra.Callbacks {
		return &ra.Callbacks{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			*count++
			return (&net.Dialer{}).DialContext(ctx, network, address)
		}}
	}
	open := func(rawURL string, callbacks *ra.Callbacks) *Session {
		t.Helper()
		session, _, err := ra.Open(t.Context(), rawURL, callbacks)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = session.Close() })
		result, ok := session.(*Session)
		if !ok {
			t.Fatalf("session is a %T", session)
		}
		return result
	}
	var first, second int
	a := open("svn://a.invalid/repo", counting(&first))
	open("svn://b.invalid/repo", counting(&second))
	fresh, err := a.Reopen(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fresh.Close() })
	if first != 2 || second != 1 {
		t.Errorf("dialer calls = %d and %d, want 2 and 1", first, second)
	}
	// Without a function the default applies, also next to sessions that have one.
	open("svn://"+address+"/repo", nil)
	open("svn://"+address+"/repo", &ra.Callbacks{})
	if first != 2 || second != 1 || accepted() != 5 {
		t.Errorf("default dialer: calls %d and %d, %d connections", first, second, accepted())
	}
}

func TestDialContextIgnoredByTunnels(t *testing.T) {
	t.Parallel()
	tunnels := 0
	_, _, err := ra.Open(t.Context(), "svn+ssh://name.invalid/repo", &ra.Callbacks{
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			t.Error("a tunnel used DialContext")
			return nil, errPolicy
		},
		Tunnel: func(context.Context, string, string, int, string) (io.ReadWriteCloser, error) {
			tunnels++
			return struct {
				io.Reader
				io.Writer
				io.Closer
			}{strings.NewReader(testGreeting), io.Discard, io.NopCloser(nil)}, nil
		},
	})
	if err != nil || tunnels != 1 {
		t.Errorf("tunnel: %d calls, %v", tunnels, err)
	}
}

func TestDialContextConcurrentSessions(t *testing.T) {
	t.Parallel()
	address, _ := listenGreeting(t)
	var group sync.WaitGroup
	for i := range 20 {
		group.Go(func() {
			host := fmt.Sprintf("host%d.invalid", i)
			callbacks := &ra.Callbacks{DialContext: func(ctx context.Context, network, target string) (net.Conn, error) {
				if target != host+":3690" {
					t.Errorf("the dialer of %s got %s", host, target)
				}
				if i%2 == 1 {
					return nil, errPolicy
				}
				return (&net.Dialer{}).DialContext(ctx, network, address)
			}}
			session, _, err := ra.Open(t.Context(), "svn://"+host+"/repo", callbacks)
			if refused := i%2 == 1; refused != errors.Is(err, errPolicy) || !refused && err != nil {
				t.Errorf("%s: %v", host, err)
			}
			if err == nil {
				_ = session.Close()
			}
		})
	}
	group.Wait()
}

type closeCounter struct {
	net.Conn
	closed *atomic.Int32
}

func (c closeCounter) Close() error {
	c.closed.Add(1)
	return c.Conn.Close()
}

func TestDialContextClosesConnection(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		greeting    string
		cancelEarly bool // before the function returns its connection
		want        error
	}{
		"canceled while dialing":    {"", true, context.Canceled},
		"canceled while greeting":   {"", false, context.Canceled},
		"malformed server greeting": {"( success ( 9 9 ( ) ( ) ) ) ", false, svn.ErrRASvnMalformedData},
	} {
		ctx, cancel := context.WithCancel(t.Context())
		var closed atomic.Int32
		_, _, err := ra.Open(ctx, "svn://name.invalid/repo", &ra.Callbacks{DialContext: func(context.Context, string, string) (net.Conn, error) {
			local, remote := net.Pipe()
			t.Cleanup(func() { _ = remote.Close() })
			switch {
			case tt.cancelEarly:
				cancel()
			case tt.greeting == "":
				time.AfterFunc(10*time.Millisecond, cancel)
			default:
				go func() { _, _ = io.WriteString(remote, tt.greeting) }()
			}
			return closeCounter{local, &closed}, nil
		}})
		cancel()
		if !errors.Is(err, tt.want) || closed.Load() != 1 {
			t.Errorf("%s: %v, connection closed %d times", name, err, closed.Load())
		}
	}
}
