package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"strings"
	"sync"
)

const (
	exitOK    = 0
	exitError = 1
	exitUsage = 2
	usageHint = "Type 'gosvn-httpd --help' for usage."
)

func nonNilContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// prepareCLI parses CLI flags into a fresh FlagSet, validates usage and server
// configuration, and constructs the HTTP handler chain. It returns (o, handler,
// 0, true) when the server should start, or (nil, nil, exitCode, false) after
// handling --help/--version (0), usage errors (2), or setup errors (1).
func prepareCLI(args []string, stdout, stderr io.Writer) (*options, http.Handler, int, bool) {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	return prepareServer(args, stdout, stderr)
}

func servePrepared(ctx context.Context, o *options, handler http.Handler, stderr io.Writer) int {
	ctx = nonNilContext(ctx)
	if stderr == nil {
		stderr = io.Discard
	}
	if o == nil {
		writeCLIError(stderr, errors.New("nil options"), false)
		return exitError
	}
	if err := o.serve(ctx, handler, stderr); err != nil && !errors.Is(err, http.ErrServerClosed) {
		writeCLIError(stderr, err, false)
		return exitError
	}
	return exitOK
}

func prepareServer(args []string, stdout, stderr io.Writer) (*options, http.Handler, int, bool) {
	var o options
	f, applyCache := buildFlagSet(&o)
	if err := f.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printUsage(f, stdout)
			return nil, nil, exitOK, false
		}
		writeCLIError(stderr, err, true)
		return nil, nil, exitUsage, false
	}
	if o.help {
		printUsage(f, stdout)
		return nil, nil, exitOK, false
	}
	if o.version {
		formatVersion(stdout)
		return nil, nil, exitOK, false
	}
	if f.NArg() != 0 {
		writeCLIError(stderr, fmt.Errorf("unexpected argument %q", f.Arg(0)), true)
		return nil, nil, exitUsage, false
	}
	if err := validateExplicitEmptyFlags(f); err != nil {
		writeCLIError(stderr, err, true)
		return nil, nil, exitUsage, false
	}
	if err := o.checkServer(); err != nil {
		writeCLIError(stderr, err, true)
		return nil, nil, exitUsage, false
	}
	if err := o.checkRepositories(); err != nil {
		writeCLIError(stderr, err, true)
		return nil, nil, exitUsage, false
	}
	logger := newSanitizedLogger(stderr)
	base := applyCache()
	base.Logger = logger
	handler, err := o.handler()
	if err != nil {
		writeCLIError(stderr, err, false)
		return nil, nil, exitError, false
	}
	if o.maxConcurrentRequests > 0 {
		handler = limitConcurrency(o.maxConcurrentRequests, handler)
	}
	return &o, recoverMiddleware(logger, handler), exitOK, true
}

func printUsage(f *flag.FlagSet, out io.Writer) {
	_, _ = fmt.Fprintln(out, "usage: gosvn-httpd [options]")
	f.SetOutput(out)
	f.PrintDefaults()
	f.SetOutput(io.Discard)
}

func validateExplicitEmptyFlags(f *flag.FlagSet) error {
	var err error
	f.Visit(func(fl *flag.Flag) {
		if err != nil {
			return
		}
		switch fl.Name {
		case "parent-path", "root-path", "authz-file", "password-file", "locations", "tls-cert", "tls-key":
			if strings.TrimSpace(fl.Value.String()) == "" {
				err = fmt.Errorf("--%s must not be empty", fl.Name)
			}
		}
	})
	return err
}

func writeCLIError(stderr io.Writer, err error, includeUsage bool) {
	if err == nil {
		return
	}
	_, _ = fmt.Fprintf(stderr, "gosvn-httpd: %s\n", sanitizeLogLine(err.Error()))
	if includeUsage {
		_, _ = fmt.Fprintln(stderr, usageHint)
	}
}

// sanitizeLogLine replaces ASCII control bytes (including CR, LF, NUL, and ESC
// terminal sequences) with '?' so untrusted inputs cannot forge log entries.
func sanitizeLogLine(s string) string {
	clean := true
	for i := range len(s) {
		if s[i] < ' ' || s[i] == 0x7f {
			clean = false
			break
		}
	}
	if clean {
		return s
	}
	b := []byte(s)
	for i, c := range b {
		if c < ' ' || c == 0x7f {
			b[i] = '?'
		}
	}
	return string(b)
}

type sanitizedLineWriter struct {
	mu  sync.Mutex
	out io.Writer
}

func (w *sanitizedLineWriter) Write(p []byte) (int, error) {
	if w == nil || w.out == nil || len(p) == 0 {
		return len(p), nil
	}
	trimmed := strings.TrimRight(string(p), "\r\n")
	sanitized := sanitizeLogLine(trimmed) + "\n"
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, err := io.WriteString(w.out, sanitized); err != nil {
		return 0, fmt.Errorf("write log line: %w", err)
	}
	return len(p), nil
}

func newSanitizedLogger(out io.Writer) *slog.Logger {
	if out == nil {
		out = io.Discard
	}
	return slog.New(slog.NewTextHandler(&sanitizedLineWriter{out: out}, &slog.HandlerOptions{Level: slog.LevelWarn}))
}

func (o *options) newHTTPServer(handler http.Handler, stderr io.Writer) (*http.Server, error) {
	if err := o.checkServer(); err != nil {
		return nil, err
	}
	if handler == nil {
		handler = http.NotFoundHandler()
	}
	var tlsCfg *tls.Config
	if o.tlsCert != "" {
		var err error
		tlsCfg, err = loadTLSConfig(o.tlsCert, o.tlsKey)
		if err != nil {
			return nil, err
		}
	}
	errWriter := &sanitizedLineWriter{out: stderr}
	return &http.Server{
		Addr:              o.listen,
		Handler:           handler,
		TLSConfig:         tlsCfg,
		MaxHeaderBytes:    defaultMaxHeaderBytes,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       o.readTimeout,
		WriteTimeout:      o.writeTimeout,
		IdleTimeout:       idleTimeout,
		ErrorLog:          log.New(errWriter, "gosvn-httpd: ", 0),
	}, nil
}

// loadTLSConfig reads PEM certificate and private key files with bounded
// regular-file checks before binding the listener and enforces TLS 1.2+.
func loadTLSConfig(certFile, keyFile string) (*tls.Config, error) {
	certPEM, err := readBoundedConfigFile(certFile, "tls certificate")
	if err != nil {
		return nil, err
	}
	keyPEM, err := readBoundedConfigFile(keyFile, "tls private key")
	if err != nil {
		return nil, err
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("load tls key pair: %w", err)
	}
	return &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{pair},
	}, nil
}

type panicCommitTracker struct {
	http.ResponseWriter
	committed bool
}

func (t *panicCommitTracker) Unwrap() http.ResponseWriter { return t.ResponseWriter }

func (t *panicCommitTracker) WriteHeader(code int) {
	t.committed = true
	t.ResponseWriter.WriteHeader(code)
}

func (t *panicCommitTracker) Write(p []byte) (int, error) {
	t.committed = true
	n, err := t.ResponseWriter.Write(p)
	if err != nil {
		return n, fmt.Errorf("write http response: %w", err)
	}
	return n, nil
}

// recoverMiddleware guards the outer HTTP middleware chain (redirects,
// ServeMux, Basic auth, plain handler, and concurrency limiter) so panics
// outside dav.Handler never dump raw stack traces or credentials via net/http's
// default connection recovery.
func recoverMiddleware(logger *slog.Logger, next http.Handler) http.Handler {
	if next == nil {
		return http.NotFoundHandler()
	}
	if logger == nil {
		logger = slog.Default()
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tracker := &panicCommitTracker{ResponseWriter: w}
		defer func() {
			rec := recover()
			if rec == nil {
				return
			}
			if err, ok := rec.(error); ok && errors.Is(err, http.ErrAbortHandler) {
				panic(http.ErrAbortHandler)
			}
			logger.Error("gosvn-httpd: request panic")
			if tracker.committed {
				panic(http.ErrAbortHandler)
			}
			hdr := tracker.Header()
			hdr.Del("Content-Length")
			hdr.Del("Content-Encoding")
			hdr.Del("Content-Disposition")
			hdr.Del("ETag")
			hdr.Del("Last-Modified")
			hdr.Del("Accept-Ranges")
			http.Error(tracker, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		}()
		next.ServeHTTP(tracker, r)
	})
}
