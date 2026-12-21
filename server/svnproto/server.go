// Package svnproto serves the ra_svn protocol over streams and TCP listeners.
package svnproto

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"sync"
	"syscall"
	"time"

	"github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/server"
	"github.com/otuschhoff/go-svn/svn"
)

var ErrServerClosed = errors.New("svnproto: server closed")

// Server must not be copied or reconfigured after first use.
type Server struct {
	Locator                         server.Locator
	ConfigFile                      string
	Logger                          *slog.Logger
	ReadOnly                        bool  // Cap anonymous and authenticated access at read.
	Compression                     *int  // nil uses the default, 0 disables svndiff compression.
	MaxRequestSize, MaxResponseSize int64 // Bytes per command; zero disables the limit.
	MaxConnections                  int   // Concurrent connections per listener; zero is unlimited.

	// Optional net.Conn deadlines. Zero leaves the corresponding I/O unrestricted.
	HandshakeTimeout time.Duration // Total greeting through initial authentication.
	IdleTimeout      time.Duration // Inactivity after the handshake.
	WriteTimeout     time.Duration // Per write, including during the handshake.
	MaxAuthAttempts  int           // Attempts per authentication exchange; zero is unlimited.

	mu        sync.Mutex
	listeners map[net.Listener]struct{}
	active    map[*connection]context.CancelFunc
	done      chan struct{}
	wg        sync.WaitGroup
}

// Serve owns l and runs svnserve.c's serve_interruptable loop per connection.
func (s *Server) Serve(l net.Listener) error {
	defer l.Close()
	s.mu.Lock()
	if s.done != nil {
		s.mu.Unlock()
		return ErrServerClosed
	}
	if s.listeners == nil {
		s.listeners = make(map[net.Listener]struct{})
	}
	s.listeners[l] = struct{}{}
	s.wg.Add(1)
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.listeners, l)
		s.mu.Unlock()
		s.wg.Done()
	}()
	serveCtx, cancelServe := context.WithCancel(context.Background())
	defer cancelServe()
	var slots chan struct{}
	if s.MaxConnections > 0 {
		slots = make(chan struct{}, s.MaxConnections)
	}
	var delay time.Duration
	for {
		if slots != nil {
			slots <- struct{}{}
		}
		rw, err := l.Accept()
		if err != nil {
			if slots != nil {
				<-slots
			}
			s.mu.Lock()
			closed := s.done != nil
			s.mu.Unlock()
			if closed {
				return ErrServerClosed
			}
			// svnserve.c:575-577 retries only interrupted or dropped connections.
			if errors.Is(err, acceptInterrupted) || errors.Is(err, acceptAborted) || errors.Is(err, acceptReset) {
				continue
			}
			// Category (c) hardening beyond svnserve: survive resource exhaustion
			// without spinning until descriptors or memory become available.
			if errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE) ||
				errors.Is(err, syscall.ENOBUFS) || errors.Is(err, syscall.ENOMEM) || winsockExhausted(err) {
				delay = min(max(5*time.Millisecond, 2*delay), time.Second)
				time.Sleep(delay)
				continue
			}
			return err
		}
		delay = 0
		// Account for accepted sockets even before ServeConn registers them.
		s.wg.Go(func() {
			_ = s.ServeConn(serveCtx, rw, "")
			if slots != nil {
				<-slots
			}
		})
	}
}

type timedConn struct {
	net.Conn
	handshake   time.Time
	idle, write time.Duration
}

func (c *timedConn) Read(b []byte) (int, error) {
	if c.handshake.IsZero() && c.idle > 0 {
		if err := c.SetReadDeadline(time.Now().Add(c.idle)); err != nil {
			return 0, err
		}
	}
	return c.Conn.Read(b)
}

func (c *timedConn) Write(b []byte) (int, error) {
	if c.write > 0 {
		deadline := time.Now().Add(c.write)
		if !c.handshake.IsZero() && c.handshake.Before(deadline) {
			deadline = c.handshake
		}
		if err := c.SetWriteDeadline(deadline); err != nil {
			return 0, err
		}
	}
	n, err := c.Conn.Write(b)
	// During an editor drive the peer's final status read runs concurrently.
	if n > 0 && err == nil && c.handshake.IsZero() && c.idle > 0 {
		err = c.SetReadDeadline(time.Now().Add(c.idle))
	}
	return n, err
}

// ServeConn serves a single stream, closing it on return or cancellation if
// it implements io.Closer. Other streams must arrange to unblock I/O themselves.
// tunnelUser is the transport identity (svnserve -t), not an authenticated user.
func (s *Server) ServeConn(ctx context.Context, rw io.ReadWriter, tunnelUser string) (err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var timed *timedConn
	if conn, ok := rw.(net.Conn); ok && (s.HandshakeTimeout > 0 || s.IdleTimeout > 0 || s.WriteTimeout > 0) {
		timed = &timedConn{Conn: conn, idle: s.IdleTimeout, write: s.WriteTimeout}
		rw = timed
	}
	c := &connection{reader: rasvn.NewLimitedReader(rw, s.MaxRequestSize), tunnelUser: tunnelUser, maxAuthAttempts: s.MaxAuthAttempts,
		logger: s.Logger, compression: 5, output: rw, maxResponse: s.MaxResponseSize, ctx: ctx}
	if s.Compression != nil {
		c.compression = *s.Compression
	}
	c.writer = rasvn.NewWriter(c)
	if conn, ok := rw.(net.Conn); ok && c.logger != nil && conn.RemoteAddr() != nil {
		c.host, _, _ = net.SplitHostPort(conn.RemoteAddr().String())
	}
	s.mu.Lock()
	if s.done != nil {
		s.mu.Unlock()
		if cl, ok := rw.(io.Closer); ok {
			s.closeStream(cl)
		}
		return ErrServerClosed
	}
	if s.active == nil {
		s.active = make(map[*connection]context.CancelFunc)
	}
	s.active[c] = cancel
	s.wg.Add(1)
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.active, c)
		s.mu.Unlock()
		s.wg.Done()
	}()
	defer func() {
		if recover() != nil {
			err = errors.New("svnproto: connection panic")
			if s.Logger != nil {
				s.Logger.Error("svnproto: connection panic")
			}
		} else if err != nil && s.Logger != nil {
			// Neither error text nor panic values are safe to log during authentication.
			code, _ := svn.ErrorCode(err)
			c.logEvent(slog.LevelDebug, "svnproto: connection failed", int(code))
		}
	}()
	// Close the transport before joining a pending editor status read.
	defer c.readers.Wait()
	if cl, ok := rw.(io.Closer); ok {
		// Join a concurrent cancellation close before reporting completion.
		closeStream := sync.OnceFunc(func() { s.closeStream(cl) })
		stop := context.AfterFunc(ctx, closeStream)
		defer closeStream()
		defer stop()
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if timed != nil && s.HandshakeTimeout > 0 {
		timed.handshake = time.Now().Add(s.HandshakeTimeout)
		if err = timed.SetDeadline(timed.handshake); err != nil {
			return err
		}
	}
	err = c.handshake(ctx, s)
	if c.session != nil {
		defer c.session.Close()
	}
	if err == nil && timed != nil && !timed.handshake.IsZero() {
		timed.handshake = time.Time{}
		err = timed.SetDeadline(time.Time{})
	}
	if err == nil {
		err = c.commands(ctx)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// Cancellation can call Close outside ServeConn's recovery frame.
func (s *Server) closeStream(cl io.Closer) {
	defer func() {
		if recover() != nil && s.Logger != nil {
			s.Logger.Error("svnproto: panic closing stream")
		}
	}()
	_ = cl.Close()
}

// Shutdown stops accepting, cancels active connections and waits for them.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	if s.done == nil {
		s.done = make(chan struct{})
		for l := range s.listeners {
			l.Close()
		}
		for _, cancel := range s.active {
			cancel()
		}
		go func() { s.wg.Wait(); close(s.done) }()
	}
	done := s.done
	s.mu.Unlock()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
