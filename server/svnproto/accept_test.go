package svnproto

import (
	"errors"
	"net"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otuschhoff/go-svn/internal/testutil"
)

type retryListener struct {
	net.Listener
	calls int
	first error
	conn  net.Conn
}

func (l *retryListener) Accept() (net.Conn, error) {
	l.calls++
	if l.calls == 1 {
		return nil, &net.OpError{Op: "accept", Err: l.first}
	}
	if l.calls == 2 && l.conn != nil {
		return l.conn, nil
	}
	return nil, net.ErrClosed
}
func (*retryListener) Close() error { return nil }

func TestAcceptRetry(t *testing.T) {
	for _, first := range []error{acceptInterrupted, acceptAborted, acceptReset} {
		l := &retryListener{first: first}
		if err := (&Server{MaxConnections: 1}).Serve(l); !errors.Is(err, net.ErrClosed) || l.calls != 2 {
			t.Fatalf("%v: %d calls, %v", first, l.calls, err)
		}
	}
	l := &retryListener{first: syscall.EINVAL}
	if err := (&Server{}).Serve(l); !errors.Is(err, syscall.EINVAL) || l.calls != 1 {
		t.Fatalf("EINVAL: %d calls, %v", l.calls, err)
	}
}

func TestAcceptResourceBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn, peer := net.Pipe()
		testutil.Close(t, peer)
		l := &retryListener{first: syscall.EMFILE, conn: conn}
		start := time.Now()
		err := (&Server{MaxConnections: 1}).Serve(l)
		if !errors.Is(err, net.ErrClosed) || l.calls != 3 || time.Since(start) != 5*time.Millisecond {
			t.Fatalf("EMFILE: %d calls in %v, %v", l.calls, time.Since(start), err)
		}
	})
}
