// Package svnproto serves the ra_svn protocol over streams and TCP listeners.
package svnproto

import (
	"compress/zlib"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"reflect"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/server"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	minAcceptBackoff           = 5 * time.Millisecond
	maxAcceptBackoff           = time.Second
	minCoalescedDeadlineWindow = 4 * time.Millisecond
	deadlineRefreshDivisor     = 4
	defaultCompressionLevel    = 5
	minCompressionLevel        = zlib.NoCompression
	maxCompressionLevel        = zlib.BestCompression
)

func isNilInterface(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() { //nolint:exhaustive // only nillable reflect.Kind values can hold a typed nil
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return rv.IsNil()
	default:
		return false
	}
}

func clampCompressionLevel(level int) int {
	switch {
	case level == zlib.DefaultCompression || level == zlib.HuffmanOnly:
		return level
	case level < minCompressionLevel:
		return minCompressionLevel
	case level > maxCompressionLevel:
		return maxCompressionLevel
	default:
		return level
	}
}

// ErrServerClosed is returned by Serve and ServeConn after Shutdown.
var (
	ErrServerClosed    = errors.New("svnproto: server closed")
	errNilServer       = errors.New("svnproto: nil server")
	errNilListener     = errors.New("svnproto: nil listener")
	errNilStream       = errors.New("svnproto: nil stream")
	errNilBaseContext  = errors.New("svnproto: BaseContext returned nil")
	errInvalidMaxConns = errors.New("svnproto: negative MaxConnections")
)

// Server must not be copied or reconfigured after first use.
type Server struct {
	Locator                         server.Locator
	ConfigFile                      string
	Logger                          *slog.Logger
	BaseContext                     func(net.Listener) context.Context // Optional parent context per Serve listener.
	ReadOnly                        bool                               // Cap anonymous and authenticated access at read.
	Compression                     *int                               // nil uses the default, 0 disables svndiff compression.
	MaxRequestSize, MaxResponseSize int64                              // Bytes per command; zero disables the limit.
	MaxConnections                  int                                // Concurrent connections per listener; zero is unlimited.

	// Optional net.Conn deadlines. Zero leaves the corresponding I/O unrestricted.
	HandshakeTimeout time.Duration // Total greeting through initial authentication.
	IdleTimeout      time.Duration // Inactivity after the handshake.
	WriteTimeout     time.Duration // Per write, including during the handshake.
	MaxAuthAttempts  int           // Attempts per authentication exchange; zero is unlimited.

	mu        sync.Mutex
	listeners map[net.Listener]context.CancelFunc
	active    map[*connection]context.CancelFunc
	done      chan struct{}
	wg        sync.WaitGroup
}

// Serve owns l and runs svnserve.c's serve_interruptable loop per connection.
func (s *Server) Serve(l net.Listener) error {
	if s == nil {
		if !isNilInterface(l) {
			_ = l.Close()
		}
		return errNilServer
	}
	if isNilInterface(l) {
		return errNilListener
	}
	defer func() { _ = l.Close() }()
	if s.MaxConnections < 0 {
		return errInvalidMaxConns
	}
	baseCtx := context.Background()
	if s.BaseContext != nil {
		baseCtx = s.BaseContext(l)
		if isNilInterface(baseCtx) {
			return errNilBaseContext
		}
	}
	serveCtx, cancelServe := context.WithCancel(baseCtx)
	defer cancelServe()
	if !s.addListener(l, cancelServe) {
		return ErrServerClosed
	}
	defer s.removeListener(l)
	var slots connectionSlots
	if s.MaxConnections > 0 {
		// chan struct{} has zero-byte elements so Go allocates only the fixed hchan
		// header regardless of MaxConnections (no O(MaxConnections) ring buffer).
		slots = make(connectionSlots, s.MaxConnections)
	}
	var delay time.Duration
	for {
		if err := slots.acquire(serveCtx); err != nil {
			return s.serveError(err)
		}
		rw, err := l.Accept()
		if err != nil {
			slots.release()
			delay, err = s.retryAccept(serveCtx, delay, err)
			if err != nil {
				return err
			}
			continue
		}
		delay = 0
		// Account for accepted sockets even before ServeConn registers them.
		s.wg.Go(func() {
			defer slots.release()
			_ = s.ServeConn(serveCtx, rw, "")
		})
	}
}

// connectionSlots bounds concurrent connections. A nil value imposes no limit.
type connectionSlots chan struct{}

// acquire unblocks promptly on Shutdown or BaseContext cancellation even when all slots are taken.
func (slots connectionSlots) acquire(ctx context.Context) error {
	if slots == nil {
		return nil
	}
	select {
	case slots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (slots connectionSlots) release() {
	if slots != nil {
		<-slots
	}
}

// addListener reports whether the server still accepts listeners.
func (s *Server) addListener(l net.Listener, cancel context.CancelFunc) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done != nil {
		return false
	}
	if s.listeners == nil {
		s.listeners = make(map[net.Listener]context.CancelFunc)
	}
	s.listeners[l] = cancel
	s.wg.Add(1)
	return true
}

func (s *Server) removeListener(l net.Listener) {
	s.mu.Lock()
	delete(s.listeners, l)
	s.mu.Unlock()
	s.wg.Done()
}

// serveError replaces err with ErrServerClosed once Shutdown has started.
func (s *Server) serveError(err error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done != nil {
		return ErrServerClosed
	}
	return err
}

// retryAccept returns the delay after a temporary accept error, having waited for it, or the
// error that ends Serve.
func (s *Server) retryAccept(ctx context.Context, delay time.Duration, err error) (time.Duration, error) {
	if err = s.serveError(err); errors.Is(err, ErrServerClosed) {
		return 0, err
	}
	// svnserve.c:575-577 retries only interrupted or dropped connections.
	if errors.Is(err, acceptInterrupted) || errors.Is(err, acceptAborted) || errors.Is(err, acceptReset) {
		return delay, nil
	}
	// Category (c) hardening beyond svnserve: survive resource exhaustion
	// without spinning until descriptors or memory become available.
	if !errors.Is(err, syscall.EMFILE) && !errors.Is(err, syscall.ENFILE) &&
		!errors.Is(err, syscall.ENOBUFS) && !errors.Is(err, syscall.ENOMEM) && !winsockExhausted(err) {
		return 0, err
	}
	delay = min(max(minAcceptBackoff, 2*delay), maxAcceptBackoff)
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return delay, nil
	case <-ctx.Done():
		return 0, s.serveError(ctx.Err())
	}
}

type timedConn struct {
	net.Conn
	handshakeNs     atomic.Int64
	readDeadlineNs  atomic.Int64
	writeDeadlineNs atomic.Int64
	idle, write     time.Duration
}

func shouldRefreshDeadline(prevNs, targetNs int64, window time.Duration) bool {
	if prevNs <= 0 || window < minCoalescedDeadlineWindow {
		return true
	}
	return targetNs-prevNs >= int64(window/deadlineRefreshDivisor)
}

func (c *timedConn) extendReadDeadline() error {
	if c.handshakeNs.Load() != 0 || c.idle <= 0 {
		return nil
	}
	next := time.Now().Add(c.idle)
	nextNs := next.UnixNano()
	if !shouldRefreshDeadline(c.readDeadlineNs.Load(), nextNs, c.idle) {
		return nil
	}
	if err := c.SetReadDeadline(next); err != nil {
		return fmt.Errorf("set read deadline: %w", err)
	}
	c.readDeadlineNs.Store(nextNs)
	return nil
}

func (c *timedConn) Read(b []byte) (int, error) {
	if err := c.extendReadDeadline(); err != nil {
		return 0, err
	}
	return c.Conn.Read(b) //nolint:wrapcheck // net.Conn.Read errors (io.EOF, os.ErrDeadlineExceeded) are part of the io.Reader contract
}

func (c *timedConn) extendWriteDeadline() error {
	if c.write <= 0 {
		return nil
	}
	deadline := time.Now().Add(c.write)
	hsNs := c.handshakeNs.Load()
	if hsNs != 0 {
		if hs := time.Unix(0, hsNs); hs.Before(deadline) {
			deadline = hs
		}
	}
	targetNs := deadline.UnixNano()
	if hsNs == 0 && !shouldRefreshDeadline(c.writeDeadlineNs.Load(), targetNs, c.write) {
		return nil
	}
	if err := c.SetWriteDeadline(deadline); err != nil {
		return fmt.Errorf("set write deadline: %w", err)
	}
	c.writeDeadlineNs.Store(targetNs)
	return nil
}

func (c *timedConn) Write(b []byte) (int, error) {
	if err := c.extendWriteDeadline(); err != nil {
		return 0, err
	}
	n, err := c.Conn.Write(b)
	// During an editor drive the peer's final status read runs concurrently.
	if n > 0 && err == nil {
		err = c.extendReadDeadline()
	}
	return n, err
}

// ServeConn serves a single stream, closing it on return or cancellation if
// it implements io.Closer. Other streams must arrange to unblock I/O themselves.
// tunnelUser is the transport identity (svnserve -t), not an authenticated user.
func (s *Server) ServeConn(ctx context.Context, rw io.ReadWriter, tunnelUser string) (err error) {
	if s == nil {
		if !isNilInterface(rw) {
			if cl, ok := rw.(io.Closer); ok {
				_ = cl.Close()
			}
		}
		return errNilServer
	}
	if isNilInterface(rw) {
		return errNilStream
	}
	ctx, cancel := context.WithCancel(nonNilContext(ctx))
	defer cancel()
	var timed *timedConn
	if conn, ok := rw.(net.Conn); ok && (s.HandshakeTimeout > 0 || s.IdleTimeout > 0 || s.WriteTimeout > 0) {
		timed = &timedConn{Conn: conn, idle: s.IdleTimeout, write: s.WriteTimeout}
		rw = timed
	}
	c := s.newConnection(ctx, rw, tunnelUser)
	if !s.addConnection(c, cancel) {
		if cl, ok := rw.(io.Closer); ok {
			s.closeStream(cl)
		}
		return ErrServerClosed
	}
	defer s.removeConnection(c)
	defer func() { err = s.connectionResult(ctx, c, recover(), err) }()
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
	err = s.runSession(ctx, c, timed)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func (s *Server) newConnection(ctx context.Context, rw io.ReadWriter, tunnelUser string) *connection {
	compression := defaultCompressionLevel
	if s.Compression != nil {
		compression = clampCompressionLevel(*s.Compression)
	}
	c := &connection{
		reader: rasvn.NewLimitedReader(rw, s.MaxRequestSize), tunnelUser: tunnelUser, maxAuthAttempts: s.MaxAuthAttempts,
		logger: s.Logger, compression: compression, output: rw, maxRequest: s.MaxRequestSize, maxResponse: s.MaxResponseSize, ctx: ctx,
	}
	c.writer = rasvn.NewWriter(c)
	if conn, ok := rw.(net.Conn); ok && c.logger != nil && conn.RemoteAddr() != nil {
		c.host, _, _ = net.SplitHostPort(conn.RemoteAddr().String())
	}
	return c
}

// addConnection reports whether the server still accepts connections.
func (s *Server) addConnection(c *connection, cancel context.CancelFunc) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done != nil {
		return false
	}
	if s.active == nil {
		s.active = make(map[*connection]context.CancelFunc)
	}
	s.active[c] = cancel
	s.wg.Add(1)
	return true
}

func (s *Server) removeConnection(c *connection) {
	s.mu.Lock()
	delete(s.active, c)
	s.mu.Unlock()
	s.wg.Done()
}

// connectionResult logs why a connection ended and turns a panic into an error.
func (s *Server) connectionResult(ctx context.Context, c *connection, panicked any, err error) error {
	if panicked != nil {
		if s.Logger != nil {
			s.Logger.Error("svnproto: connection panic")
		}
		return errors.New("svnproto: connection panic")
	}
	if err != nil && s.Logger != nil {
		// Neither error text nor panic values are safe to log during authentication.
		code, _ := svn.ErrorCode(err)
		c.logEvent(ctx, slog.LevelDebug, "svnproto: connection failed", int(code))
	}
	return err
}

// runSession performs the handshake and serves commands. The handshake timeout covers only the former.
func (s *Server) runSession(ctx context.Context, c *connection, timed *timedConn) error {
	if timed != nil && s.HandshakeTimeout > 0 {
		hs := time.Now().Add(s.HandshakeTimeout)
		timed.handshakeNs.Store(hs.UnixNano())
		if err := timed.SetDeadline(hs); err != nil {
			return fmt.Errorf("set handshake deadline: %w", err)
		}
	}
	err := c.handshake(ctx, s)
	if c.session != nil {
		defer func() { _ = c.session.Close() }()
	}
	if c.repository != nil {
		defer func() { _ = c.repository.Close() }()
	}
	if err != nil {
		return err
	}
	if timed != nil && timed.handshakeNs.Swap(0) != 0 {
		timed.readDeadlineNs.Store(0)
		timed.writeDeadlineNs.Store(0)
		if err = timed.SetDeadline(time.Time{}); err != nil {
			return fmt.Errorf("clear handshake deadline: %w", err)
		}
	}
	return c.commands(ctx)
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
	if s == nil {
		return errNilServer
	}
	ctx = nonNilContext(ctx)
	s.mu.Lock()
	if s.done == nil {
		s.done = make(chan struct{})
		for l, cancel := range s.listeners {
			cancel()
			_ = l.Close()
		}
		for _, cancel := range s.active {
			cancel()
		}
		go func() {
			defer close(s.done)
			defer func() {
				if recover() != nil && s.Logger != nil {
					s.Logger.Error("svnproto: panic waiting for shutdown")
				}
			}()
			s.wg.Wait()
		}()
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
