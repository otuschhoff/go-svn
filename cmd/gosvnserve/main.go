// Command gosvnserve serves Subversion repositories over TCP or stdio.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/otuschhoff/go-svn/config"
	"github.com/otuschhoff/go-svn/fs/fsfs"
	"github.com/otuschhoff/go-svn/internal/buildinfo"
	"github.com/otuschhoff/go-svn/internal/cacheflags"
	"github.com/otuschhoff/go-svn/internal/svnio"
	"github.com/otuschhoff/go-svn/server/svnproto"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// Apache prints some option diagnostics without a program-name prefix.
type diagnostic string

func (d diagnostic) Error() string { return string(d) }

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if stderr == nil {
		stderr = io.Discard
	}
	if err := serve(ctx, args, stdin, stdout, stderr); err != nil {
		if _, ok := errors.AsType[diagnostic](err); !ok {
			fmt.Fprint(stderr, "gosvnserve: ")
		}
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

const (
	usage                   = "Type 'gosvnserve --help' for usage."
	defaultListenPort       = 3690
	minListenPort           = 0
	maxListenPort           = 65535
	defaultMaxThreads       = 256
	defaultCompressionLevel = 5
	minCompressionLevel     = 0
	maxCompressionLevel     = 9
	defaultMaxRequestMiB    = 16
	maxSizeLimitMiB         = 1 << 43
	mibShift                = 20
	logFilePerm             = 0o600
	serveShutdownTimeout    = 5 * time.Second
)

var errServePanic = errors.New("gosvnserve: serve panic")

type options struct {
	server                                      svnproto.Server
	daemon, inetd, tunnel, once, service        bool
	quiet, help, version, ipv6, threads, single bool
	root, host, identity, pidFile, logFile      string
	port, compression                           int
	maxRequestMiB, maxResponseMiB               uint64
	buildCache                                  func() *fsfs.Cache
}

// Subversion 1.15.0 svnserve.c: svnserve__options.
func (o *options) flags(args []string) *flag.FlagSet {
	s := &o.server
	f := flag.NewFlagSet("gosvnserve", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	for _, opt := range []struct {
		v                 *bool
		short, long, desc string
	}{
		{&o.daemon, "d", "daemon", "serve TCP in the foreground"},
		{&o.inetd, "i", "inetd", "serve one connection on stdin/stdout"},
		{&o.tunnel, "t", "tunnel", "serve an authenticated tunnel on stdin/stdout"},
		{&o.once, "X", "listen-once", "accept one TCP connection"},
		{&s.ReadOnly, "R", "read-only", "deny writes"},
		{&o.ipv6, "6", "prefer-ipv6", "prefer IPv6 addresses"},
		{&o.threads, "T", "threads", "serve connections concurrently (default)"},
		{&o.quiet, "q", "quiet", "suppress progress"},
		{&o.help, "h", "help", "show usage"},
	} {
		f.BoolVar(opt.v, opt.short, false, opt.desc)
		f.BoolVar(opt.v, opt.long, false, opt.desc)
	}
	if runtime.GOOS == "windows" {
		f.BoolFunc("service", "Windows service mode (Service Control Manager)", func(string) error {
			// APR rejects even --service=true for a no-argument option.
			if i := len(args) - f.NArg() - 1; i >= 0 && i < len(args) && strings.Contains(args[i], "=") {
				return flag.ErrHelp
			}
			o.service = true
			return nil
		})
	}
	f.StringVar(&o.root, "root", "/", "repository root")
	f.StringVar(&o.root, "r", "/", "repository root")
	f.BoolVar(&s.Locator.VirtualHost, "virtual-host", false, "include URL authority under root")
	f.StringVar(&s.ConfigFile, "config-file", "", "override svnserve.conf")
	f.StringVar(&o.host, "listen-host", "", "listen hostname or IP")
	f.IntVar(&o.port, "listen-port", defaultListenPort, "TCP port")
	f.StringVar(&o.identity, "tunnel-user", "", "tunnel identity (default OS user)")
	f.StringVar(&o.pidFile, "pid-file", "", "write process ID after listening")
	f.StringVar(&o.logFile, "log-file", "", "append command and error log")
	f.BoolVar(&o.version, "version", false, "print version")
	f.BoolVar(&o.single, "single-thread", false, "serve one connection at a time")
	f.DurationVar(&s.HandshakeTimeout, "handshake-timeout", 0, "TCP handshake and initial authentication timeout")
	f.DurationVar(&s.IdleTimeout, "idle-timeout", 0, "TCP read timeout after handshake")
	f.DurationVar(&s.WriteTimeout, "write-timeout", 0, "TCP write timeout")
	f.IntVar(&s.MaxAuthAttempts, "max-auth-attempts", 0, "attempts per authentication exchange (0 unlimited)")
	f.IntVar(&s.MaxConnections, "max-threads", 0, "maximum concurrent clients (default 256 with -T, otherwise unlimited)")
	f.Bool("foreground", true, "stay in foreground (always)")
	f.IntVar(&o.compression, "compression", defaultCompressionLevel, "compression level (0-9)")
	f.IntVar(&o.compression, "c", defaultCompressionLevel, "compression level (0-9)")
	f.Uint64Var(&o.maxRequestMiB, "max-request-size", defaultMaxRequestMiB, "request limit in MiB (0 disables)")
	f.Uint64Var(&o.maxResponseMiB, "max-response-size", 0, "response limit in MiB (0 disables)")
	o.buildCache = cacheflags.Register(f)
	for _, name := range []string{"client-speed", "min-threads"} {
		f.String(name, "", "accepted for compatibility; ignored")
	}
	return f
}

func parseArgs(f *flag.FlagSet, args []string) error {
	err := f.Parse(args)
	if err == nil {
		return nil
	}
	if i := len(args) - f.NArg() - 1; i >= 0 && (args[i] == "--service" || strings.HasPrefix(args[i], "--service=")) {
		reason := "invalid option"
		if runtime.GOOS == "windows" {
			reason = "erroneous argument"
		}
		return diagnostic("gosvnserve: " + reason + ": " + args[i] + "\n" + usage)
	}
	return err //nolint:wrapcheck // Printed to the user, who needs no further context.
}

func nonNilContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// svnserve.c: sub_main.
func serve(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	ctx = nonNilContext(ctx)
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	var o options
	f := o.flags(args)
	if err := parseArgs(f, args); err != nil {
		return err
	}
	if o.help {
		serviceMode := ""
		if runtime.GOOS == "windows" {
			serviceMode = " | --service"
		}
		fmt.Fprintf(stdout, "usage: gosvnserve [-d | -i | -t | -X%s] [options]\n", serviceMode)
		f.SetOutput(stdout)
		f.PrintDefaults()
		return nil
	}
	if o.version {
		if !o.quiet {
			fmt.Fprint(stdout, "gosvnserve, version ")
		}
		fmt.Fprintln(stdout, buildinfo.String())
		return nil
	}
	if err := o.checkUsage(f); err != nil {
		return err
	}
	if err := o.applyLimits(); err != nil {
		return err
	}
	if err := o.resolvePaths(); err != nil {
		return err
	}
	if o.logFile != "" {
		logHandle, err := os.OpenFile(o.logFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, logFilePerm)
		if err != nil {
			return fmt.Errorf("open log file: %w", err)
		}
		defer logHandle.Close()
		o.server.Logger = slog.New(&logHandler{out: logHandle})
	} else if o.once && !o.quiet {
		o.server.Logger = slog.New(&logHandler{out: stderr})
	}
	return o.start(ctx, stdin, stdout)
}

func (o *options) checkUsage(f *flag.FlagSet) error {
	if f.NArg() != 0 {
		return diagnostic(usage)
	}
	modes := 0
	for _, mode := range []bool{o.daemon, o.inetd, o.tunnel, o.once, o.service} {
		if mode {
			modes++
		}
	}
	if modes != 1 {
		if runtime.GOOS == "windows" {
			return diagnostic("You must specify exactly one of -d, -i, -t, --service or -X.\n" + usage)
		}
		return diagnostic("You must specify exactly one of -d, -i, -t or -X.\n" + usage)
	}
	if o.threads && o.single {
		return diagnostic("You may only specify one of -T or --single-thread\n" + usage)
	}
	var err error
	f.Visit(func(fl *flag.Flag) {
		if flagErr := o.checkFlag(fl); flagErr != nil {
			err = flagErr
		}
	})
	return err
}

func (o *options) checkFlag(fl *flag.Flag) error {
	switch fl.Name {
	case "tunnel-user":
		if !o.tunnel {
			return diagnostic("gosvnserve: E205000: Option --tunnel-user is only valid in tunnel mode")
		}
		if o.identity == "" {
			return errors.New("--tunnel-user requires -t and a nonempty username")
		}
	case "max-threads":
		o.server.MaxConnections = max(1, o.server.MaxConnections)
	case "config-file", "pid-file", "log-file", "listen-host":
		if fl.Value.String() == "" {
			return fmt.Errorf("empty --%s", fl.Name)
		}
	}
	return nil
}

func (o *options) applyLimits() error {
	s := &o.server
	if o.port < minListenPort || o.port > maxListenPort {
		return errors.New("listen port out of range")
	}
	if s.HandshakeTimeout < 0 || s.IdleTimeout < 0 || s.WriteTimeout < 0 || s.MaxAuthAttempts < 0 {
		return errors.New("timeouts and authentication attempt limit must not be negative")
	}
	s.Locator.Cache = o.buildCache()
	// svnserve.c limits clients only with -T; its default mode forks for each one.
	switch {
	case o.single:
		s.MaxConnections = 1
	case o.threads && s.MaxConnections == 0:
		s.MaxConnections = defaultMaxThreads
	}
	if o.maxRequestMiB >= maxSizeLimitMiB || o.maxResponseMiB >= maxSizeLimitMiB {
		return errors.New("size limit out of range")
	}
	s.MaxRequestSize, s.MaxResponseSize = int64(o.maxRequestMiB<<mibShift), int64(o.maxResponseMiB<<mibShift)
	o.compression = max(minCompressionLevel, min(maxCompressionLevel, o.compression))
	s.Compression = &o.compression
	return nil
}

func (o *options) resolvePaths() error {
	if o.root == "" {
		return errors.New("empty root")
	}
	root, err := filepath.Abs(o.root)
	if err != nil {
		return fmt.Errorf("resolve root: %w", err)
	}
	info, err := os.Stat(root)
	if err != nil {
		return fmt.Errorf("inspect root: %w", err)
	}
	if !info.IsDir() {
		return errors.New("root is not a directory")
	}
	o.server.Locator.Root = root
	if o.server.ConfigFile == "" {
		return nil
	}
	o.server.ConfigFile, err = filepath.Abs(o.server.ConfigFile)
	if err != nil {
		return fmt.Errorf("resolve config file: %w", err)
	}
	file, err := os.Open(o.server.ConfigFile)
	if err != nil {
		return fmt.Errorf("open config file: %w", err)
	}
	defer file.Close()
	cfgInfo, err := file.Stat()
	if err != nil {
		return fmt.Errorf("stat config file: %w", err)
	}
	if !cfgInfo.Mode().IsRegular() {
		return errors.New("config file is not a regular file")
	}
	if _, err = config.Parse(file); err != nil {
		return errors.New("invalid config file")
	}
	return nil
}

func (o *options) start(ctx context.Context, stdin io.Reader, stdout io.Writer) error {
	o.server.BaseContext = func(net.Listener) context.Context { return ctx }
	if o.tunnel && o.identity == "" {
		u, err := user.Current()
		if err != nil {
			return fmt.Errorf("determine tunnel user: %w", err)
		}
		o.identity = u.Username
		if o.identity == "" {
			return errors.New("unknown tunnel user")
		}
	}
	open := func() (net.Listener, error) { return o.listen(ctx) }
	if o.service {
		return runService(ctx, &o.server, open)
	}
	var l net.Listener
	if o.daemon || o.once {
		var err error
		l, err = open()
		if err != nil {
			return err
		}
		defer func() { _ = l.Close() }()
	} else if stdin == os.Stdin && stdout == os.Stdout {
		in, out := pollable(os.Stdin), pollable(os.Stdout)
		defer in.Close()
		defer out.Close()
		stdin, stdout = in, out
	}
	return serveConnections(ctx, &o.server, l, o.once, o.identity, stdin, stdout)
}

func (o *options) listen(ctx context.Context) (net.Listener, error) {
	l, err := listen(ctx, o.host, o.port, o.ipv6)
	if err != nil || o.pidFile == "" {
		return l, err
	}
	if err = writePID(o.pidFile); err != nil {
		_ = l.Close()
		return nil, err
	}
	return l, nil
}

// Like svnserve.c:write_pid_file, replace rather than follow an old symlink.
func writePID(path string) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".gosvnserve-pid-*")
	if err != nil {
		return fmt.Errorf("create PID file: %w", err)
	}
	defer func() { _ = os.Remove(file.Name()) }()
	_, err = fmt.Fprintln(file, os.Getpid())
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	if err = svnio.Rename(file.Name(), path); err != nil {
		return fmt.Errorf("install PID file: %w", err)
	}
	return nil
}

func serveConnections(ctx context.Context, s *svnproto.Server, l net.Listener, once bool, identity string, stdin io.Reader, stdout io.Writer) error {
	done := make(chan error, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				// Use a static error so raw panic payloads cannot leak to stderr.
				done <- errServePanic
			}
		}()
		done <- serveTransport(ctx, s, l, once, identity, stdin, stdout)
	}()
	select {
	case err := <-done:
		if ctx.Err() == nil {
			return err
		}
		shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), serveShutdownTimeout)
		defer cancel()
		return s.Shutdown(shutdown)
	case <-ctx.Done():
	}
	if once && l != nil {
		_ = l.Close()
	} else if l == nil {
		closeStreams(stdin, stdout)
	}
	shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), serveShutdownTimeout)
	defer cancel()
	shutdownErr := s.Shutdown(shutdown)
	<-done //nolint:errcheck // transport error is superseded by shutdownErr after ctx cancellation
	return shutdownErr
}

func serveTransport(ctx context.Context, s *svnproto.Server, l net.Listener, once bool, identity string, stdin io.Reader, stdout io.Writer) error {
	if once {
		conn, err := l.Accept()
		if err != nil {
			return fmt.Errorf("accept connection: %w", err)
		}
		_ = l.Close()
		return s.ServeConn(ctx, conn, identity)
	}
	if l != nil {
		return s.Serve(l) //nolint:contextcheck // s.Serve inherits ctx via s.BaseContext and s.Shutdown
	}
	return s.ServeConn(ctx, struct {
		io.Reader
		io.Writer
	}{stdin, stdout}, identity)
}

// closeStreams interrupts a stalled read or write of a stdio session.
func closeStreams(streams ...any) {
	for _, stream := range streams {
		if closer, ok := stream.(io.Closer); ok {
			_ = closer.Close()
		}
	}
}

func listen(ctx context.Context, host string, port int, ipv6 bool) (net.Listener, error) {
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") && strings.Contains(host, ":") {
		host = host[1 : len(host)-1]
	}
	network := "tcp4"
	if ipv6 {
		network = "tcp6"
	}
	if host != "" {
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("resolve listen host: %w", err)
		}
		if len(ips) == 0 {
			return nil, errors.New("no listen address")
		}
		ip := ips[0]
		for _, candidate := range ips {
			if (candidate.IP.To4() == nil) == ipv6 {
				ip = candidate
				break
			}
		}
		host = ip.String()
		network = "tcp"
	}
	l, err := net.Listen(network, net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return nil, fmt.Errorf("open listener: %w", err)
	}
	return l, nil
}
