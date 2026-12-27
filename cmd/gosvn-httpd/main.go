// Command gosvn-httpd serves a Subversion repository or parent directory over HTTP.
package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/otuschhoff/go-svn/internal/buildinfo"
	"github.com/otuschhoff/go-svn/internal/cacheflags"
	"github.com/otuschhoff/go-svn/server/dav"
	"github.com/otuschhoff/go-svn/server/userdb"
)

const (
	defaultListenAddr      = "127.0.0.1:8080"
	defaultMaxHeaderBytes  = 1 << 20
	maxRequestMiB          = 1 << 43
	mibShift               = 20
	readHeaderTimeout      = 10 * time.Second
	idleTimeout            = 60 * time.Second
	shutdownTimeout        = 10 * time.Second
	passwordReloadInterval = 2 * time.Second
)

type options struct {
	base                         dav.Handler
	version, help, requireUser   bool
	listen, passwordFile, config string
	tlsCert, tlsKey              string
	maxRequestMiB                uint64
	maxConcurrentRequests        int
	readTimeout, writeTimeout    time.Duration
	locations                    []string
}

func (o *options) register(f *flag.FlagSet) {
	h := &o.base
	f.BoolVar(&o.help, "h", false, "print usage and exit")
	f.BoolVar(&o.help, "help", false, "print usage and exit")
	f.BoolVar(&o.version, "version", false, "print program version and exit")
	f.StringVar(&o.listen, "listen", defaultListenAddr, "HTTP listen address")
	f.StringVar(&h.ParentPath, "parent-path", "", "directory of repositories")
	f.StringVar(&h.MountPath, "mount-path", "", "decoded URL prefix, e.g. /svn")
	f.StringVar(&h.RootPath, "root-path", "", "single repository")
	f.StringVar(&h.AuthzFile, "authz-file", "", "Subversion access rules")
	f.BoolVar(&h.DisableV2, "disable-v2", false, "advertise HTTPv1 only")
	f.StringVar(&o.passwordFile, "password-file", "", "htpasswd file (bcrypt or {SHA}) for Basic authentication")
	f.BoolVar(&o.requireUser, "require-user", false, "require Basic authentication for reads as well as writes")
	f.StringVar(&o.config, "locations", "", "JSON location and redirect configuration (see cmd/gosvn-httpd/README.md)")
	f.Uint64Var(&o.maxRequestMiB, "max-request-size", 0, "maximum HTTP request body in MiB (0 disables)")
	f.IntVar(&o.maxConcurrentRequests, "max-concurrent-requests", 0, "maximum concurrent HTTP requests (0 unlimited)")
	f.StringVar(&o.tlsCert, "tls-cert", "", "TLS certificate file (PEM)")
	f.StringVar(&o.tlsKey, "tls-key", "", "TLS private key file (PEM)")
	f.DurationVar(&o.readTimeout, "read-timeout", 0, "HTTP read timeout (0 unlimited)")
	f.DurationVar(&o.writeTimeout, "write-timeout", 0, "HTTP write timeout (0 unlimited)")
	f.Func("location", "repeatable /mount=parent:DIR or /mount=repo:DIR", func(s string) error {
		o.locations = append(o.locations, s)
		return nil
	})
}

func main() {
	o, handler, code, ok := prepareCLI(os.Args[1:], os.Stdout, os.Stderr)
	if !ok {
		if code != 0 {
			os.Exit(code)
		}
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	context.AfterFunc(ctx, stop) // A second signal ends the process at once.
	code = servePrepared(ctx, o, handler, os.Stderr)
	stop()
	if code != 0 {
		os.Exit(code)
	}
}

func formatVersion(w io.Writer) {
	_, _ = fmt.Fprintf(w, "gosvn-httpd, version %s\n", buildinfo.String())
}

func buildFlagSet(o *options) (*flag.FlagSet, func() *dav.Handler) {
	f := flag.NewFlagSet("gosvn-httpd", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	o.register(f)
	buildCache := cacheflags.Register(f)
	return f, func() *dav.Handler {
		o.base.Cache = buildCache()
		return &o.base
	}
}

func (o *options) checkRepositories() error {
	if o.maxRequestMiB >= maxRequestMiB {
		return errors.New("--max-request-size out of range")
	}
	if o.requireUser && o.passwordFile == "" {
		return errors.New("--require-user needs --password-file")
	}
	h := &o.base
	configured := o.config != "" || len(o.locations) != 0 || h.ParentPath != "" || h.RootPath != ""
	if h.ParentPath != "" && h.RootPath != "" || !configured {
		return errors.New("specify exactly one of --parent-path and --root-path")
	}
	return nil
}

func (o *options) handler() (http.Handler, error) {
	if err := o.checkRepositories(); err != nil {
		return nil, err
	}
	o.base.MaxRequestSize = int64(o.maxRequestMiB << mibShift) //nolint:gosec // checkRepositories limits the value.
	var passwords string
	var verify func(string, string) bool
	if o.passwordFile != "" {
		var err error
		passwords, verify, err = reloadingVerifier(o.passwordFile)
		if err != nil {
			return nil, err
		}
	}
	wrap := func(loc dav.Handler) http.Handler {
		if verify != nil {
			return basicWithVerifier(loc, verify, o.requireUser)
		}
		return &loc
	}
	if len(o.locations) == 0 && o.config == "" {
		return wrap(o.base), nil
	}
	return o.multiHandler(passwords, verify, wrap)
}

func (o *options) multiHandler(passwords string, verify func(string, string) bool, wrap func(dav.Handler) http.Handler) (http.Handler, error) {
	mux := http.NewServeMux()
	mount := func(prefix string, next http.Handler) error { return mountPrefix(mux, prefix, next) }
	if o.base.RootPath != "" || o.base.ParentPath != "" {
		if err := mount(o.base.MountPath, wrap(o.base)); err != nil {
			return nil, err
		}
	}
	for _, spec := range o.locations {
		loc, err := parseLocation(o.base, spec)
		if err != nil {
			return nil, err
		}
		if err := mount(loc.MountPath, wrap(loc)); err != nil {
			return nil, err
		}
	}
	if o.config == "" {
		return mux, nil
	}
	return configureWithVerifier(o.config, o.base, passwords, verify, mount, mux)
}

func mountPrefix(mux *http.ServeMux, prefix string, next http.Handler) error {
	prefix = strings.TrimSuffix(prefix, "/")
	if prefix != "" && (!strings.HasPrefix(prefix, "/") || path.Clean(prefix) != prefix) {
		return fmt.Errorf("invalid mount %q", prefix)
	}
	pattern := (&url.URL{Path: prefix}).EscapedPath()
	if pattern != "" {
		mux.Handle(pattern, next)
	}
	mux.Handle(pattern+"/", next)
	return nil
}

// parseLocation applies a --location value to a copy of base.
func parseLocation(base dav.Handler, spec string) (dav.Handler, error) {
	prefix, target, _ := strings.Cut(spec, "=")
	kind, dir, _ := strings.Cut(target, ":")
	if prefix == "" || dir == "" || (kind != "repo" && kind != "parent") {
		return dav.Handler{}, fmt.Errorf("invalid location %q", spec)
	}
	base.MountPath, base.RootPath, base.ParentPath = prefix, "", ""
	if kind == "repo" {
		base.RootPath = dir
	} else {
		base.ParentPath = dir
	}
	return base, nil
}

func (o *options) checkServer() error {
	if o == nil {
		return errors.New("nil options")
	}
	if strings.TrimSpace(o.listen) == "" {
		return errors.New("--listen must not be empty")
	}
	if (o.tlsCert == "") != (o.tlsKey == "") {
		return errors.New("specify both --tls-cert and --tls-key")
	}
	if o.maxConcurrentRequests < 0 || o.readTimeout < 0 || o.writeTimeout < 0 {
		return errors.New("concurrency limit and timeouts must not be negative")
	}
	return nil
}

func (o *options) serve(ctx context.Context, handler http.Handler, stderr io.Writer) error {
	s, err := o.newHTTPServer(handler, stderr)
	if err != nil {
		return err
	}
	if o.tlsCert != "" {
		return runServer(ctx, s, func() error { return s.ListenAndServeTLS("", "") })
	}
	return runServer(ctx, s, s.ListenAndServe)
}

// runServer runs listen until ctx ends and then waits for in-flight requests to
// finish within shutdownTimeout. If listen fails before ctx ends (for example
// EADDRINUSE), listenDone closes immediately so the shutdown watcher goroutine
// exits instead of leaking until ctx is canceled.
//
// Note: http.Server.BaseContext is intentionally NOT bound to ctx so SIGTERM
// allows active Subversion commits (MERGE) and streaming REPORTs to drain
// cleanly during s.Shutdown rather than canceling r.Context() mid-operation.
func runServer(ctx context.Context, s *http.Server, listen func() error) error {
	ctx = nonNilContext(ctx)
	if s == nil || listen == nil {
		return errors.New("nil HTTP server or listen function")
	}
	listenDone := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		select {
		case <-ctx.Done():
			shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
			defer cancel()
			done <- s.Shutdown(shutdownCtx)
		case <-listenDone:
			done <- nil
		}
	}()
	err := listen()
	close(listenDone)
	if !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	if shutdownErr := <-done; shutdownErr != nil {
		return fmt.Errorf("shut down with requests in progress: %w", shutdownErr)
	}
	return nil
}

func limitConcurrency(limit int, next http.Handler) http.Handler {
	if next == nil {
		return http.NotFoundHandler()
	}
	if limit <= 0 {
		return next
	}
	sem := make(chan struct{}, limit)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r != nil && r.Context().Err() != nil {
			http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
			return
		}
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
			next.ServeHTTP(w, r)
		default:
			http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
		}
	})
}

const realm = `Basic realm="Subversion Repository"`

type challenge struct{ http.ResponseWriter }

func (w challenge) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w challenge) WriteHeader(n int) {
	if n == http.StatusForbidden {
		w.Header().Set("WWW-Authenticate", realm)
		n = http.StatusUnauthorized
	}
	w.ResponseWriter.WriteHeader(n)
}

type passwordReloader struct {
	filePath    string
	refreshMu   sync.Mutex
	mu          sync.RWMutex
	digest      [sha256.Size]byte
	lastChecked time.Time
	verify      func(string, string) bool
}

func (r *passwordReloader) check(name, password string) bool {
	now := time.Now()
	r.mu.RLock()
	fn := r.verify
	stale := now.Sub(r.lastChecked) >= passwordReloadInterval
	r.mu.RUnlock()
	if stale {
		fn = r.refresh(now)
	}
	if fn == nil {
		return false
	}
	return fn(name, password)
}

const (
	maxHTTPDConfigBytes = 16 << 20
	minPooledHTTPDBytes = 8 << 10
	maxPooledHTTPDBytes = 256 << 10
	maxEmptyHTTPDReads  = 100
)

//nolint:gochecknoglobals // bounded buffer pool for hot-reloaded daemon config files
var httpdReadPool = sync.Pool{
	New: func() any {
		buf := make([]byte, 0, minPooledHTTPDBytes)
		return &buf
	},
}

func acquireHTTPDBuf() *[]byte {
	if bufPtr, ok := httpdReadPool.Get().(*[]byte); ok && bufPtr != nil {
		*bufPtr = (*bufPtr)[:0]
		return bufPtr
	}
	buf := make([]byte, 0, minPooledHTTPDBytes)
	return &buf
}

func releaseHTTPDBuf(bufPtr *[]byte) {
	if bufPtr == nil || cap(*bufPtr) == 0 || cap(*bufPtr) > maxPooledHTTPDBytes {
		return
	}
	*bufPtr = (*bufPtr)[:0]
	httpdReadPool.Put(bufPtr)
}

func readPooledHTTPDBuf(r io.Reader, sizeHint int64, maxBytes int) (*[]byte, error) {
	bufPtr := acquireHTTPDBuf()
	b := (*bufPtr)[:0]
	if sizeHint > 0 && sizeHint <= int64(maxBytes) {
		if want := int(sizeHint) + 1; cap(b) < want {
			b = make([]byte, 0, want)
		}
	}
	limit := maxBytes + 1
	emptyReads := 0
	for len(b) < limit {
		if len(b) == cap(b) {
			nextCap := min(max(2*cap(b), minPooledHTTPDBytes), limit)
			grown := make([]byte, len(b), nextCap)
			copy(grown, b)
			b = grown
		}
		n, err := r.Read(b[len(b):min(cap(b), limit)])
		b = b[:len(b)+n]
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			*bufPtr = b
			releaseHTTPDBuf(bufPtr)
			return nil, fmt.Errorf("read stream: %w", err)
		}
		if n == 0 {
			emptyReads++
			if emptyReads >= maxEmptyHTTPDReads {
				*bufPtr = b
				releaseHTTPDBuf(bufPtr)
				return nil, io.ErrNoProgress
			}
			continue
		}
		emptyReads = 0
	}
	*bufPtr = b
	return bufPtr, nil
}

// readBoundedFileDigest reads an operator-configured file into a pooled buffer
// up to maxHTTPDConfigBytes and returns its SHA-256 content digest. Error
// messages omit path so filenames are not interpolated into daemon logs.
func readBoundedFileDigest(path string) (*[]byte, [sha256.Size]byte, error) {
	f, err := os.Open(path) //nolint:gosec // operator-configured server file path
	if err != nil {
		return nil, [sha256.Size]byte{}, fmt.Errorf("open: %w", err)
	}
	info, statErr := f.Stat()
	if statErr != nil {
		_ = f.Close()
		return nil, [sha256.Size]byte{}, fmt.Errorf("stat: %w", statErr)
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, [sha256.Size]byte{}, errors.New("is not a regular file")
	}
	bufPtr, readErr := readPooledHTTPDBuf(f, info.Size(), maxHTTPDConfigBytes)
	closeErr := f.Close()
	if readErr != nil {
		return nil, [sha256.Size]byte{}, readErr
	}
	if closeErr != nil {
		releaseHTTPDBuf(bufPtr)
		return nil, [sha256.Size]byte{}, fmt.Errorf("close: %w", closeErr)
	}
	data := *bufPtr
	if len(data) > maxHTTPDConfigBytes {
		releaseHTTPDBuf(bufPtr)
		return nil, [sha256.Size]byte{}, fmt.Errorf("exceeds %d byte limit", maxHTTPDConfigBytes)
	}
	return bufPtr, sha256.Sum256(data), nil
}

// readBoundedConfigFile reads an operator-configured file up to maxHTTPDConfigBytes.
func readBoundedConfigFile(path, label string) ([]byte, error) {
	bufPtr, _, err := readBoundedFileDigest(path)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", label, err)
	}
	out := append([]byte(nil), (*bufPtr)...)
	releaseHTTPDBuf(bufPtr)
	return out, nil
}

// refresh re-reads the htpasswd file at most once per passwordReloadInterval
// outside r.mu (coalescing overlapping refreshes via refreshMu) and compares
// its SHA-256 digest so same-size, same-mtime bcrypt rotations are detected
// while unchanged files preserve their positive authCache.
func (r *passwordReloader) refresh(now time.Time) func(string, string) bool {
	r.refreshMu.Lock()
	defer r.refreshMu.Unlock()

	r.mu.RLock()
	curVerify, curDigest := r.verify, r.digest
	fresh := now.Sub(r.lastChecked) < passwordReloadInterval
	r.mu.RUnlock()
	if fresh && curVerify != nil {
		return curVerify
	}

	bufPtr, sum, err := readBoundedFileDigest(r.filePath)
	if err != nil {
		log.Printf("password file not reloaded, the previous passwords stay valid: %v", err)
		r.mu.Lock()
		r.lastChecked = now
		fn := r.verify
		r.mu.Unlock()
		return fn
	}
	defer releaseHTTPDBuf(bufPtr)

	if sum == curDigest && curVerify != nil {
		r.mu.Lock()
		r.lastChecked = now
		r.mu.Unlock()
		return curVerify
	}
	next := userdb.HTPasswdFile(string(*bufPtr))
	r.mu.Lock()
	r.digest = sum
	r.verify = next
	r.lastChecked = now
	r.mu.Unlock()
	return next
}

// reloadingVerifier loads filePath once and hot-reloads it at most once per
// passwordReloadInterval using a RWMutex fast path so concurrent requests do
// not serialize on file I/O.
func reloadingVerifier(filePath string) (string, func(string, string) bool, error) {
	bufPtr, sum, err := readBoundedFileDigest(filePath)
	if err != nil {
		return "", nil, fmt.Errorf("htpasswd file: %w", err)
	}
	initial := string(*bufPtr)
	releaseHTTPDBuf(bufPtr)
	reloader := &passwordReloader{
		filePath:    filePath,
		digest:      sum,
		lastChecked: time.Now(),
		verify:      userdb.HTPasswdFile(initial),
	}
	return initial, reloader.check, nil
}

func basicWithVerifier(h dav.Handler, verify func(string, string) bool, require bool) http.Handler {
	h.User = func(r *http.Request) string { user, _, _ := r.BasicAuth(); return user }
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Keep anonymous reads, but require a known author for commits when
		// a password file is configured (davautocheck.sh:605-609).
		if !require && r.Header.Get("Authorization") == "" && !dav.IsWriteMethod(r.Method) {
			h.ServeHTTP(challenge{w}, r)
			return
		}
		name, password, ok := r.BasicAuth()
		if !ok || !verify(name, password) {
			w.Header().Set("WWW-Authenticate", realm)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	})
}
