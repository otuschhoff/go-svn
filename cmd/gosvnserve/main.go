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
	"github.com/otuschhoff/go-svn/internal/buildinfo"
	"github.com/otuschhoff/go-svn/internal/cacheflags"
	"github.com/otuschhoff/go-svn/internal/errctx"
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
	if err := serve(ctx, args, stdin, stdout, stderr); err != nil {
		var diag diagnostic
		if !errors.As(err, &diag) {
			fmt.Fprint(stderr, "gosvnserve: ")
		}
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

const usage = "Type 'gosvnserve --help' for usage."

type serveOptions struct {
	daemon, inetd, tunnel, once, service bool
	quiet, help, ipv6, threads, single   bool
	host, identity, pid, logFile         string
	port                                 int
}

// Subversion 1.15.0 svnserve.c: svnserve__options and sub_main.
func serve(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	var s svnproto.Server
	f := flag.NewFlagSet("gosvnserve", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	var o serveOptions
	serviceMode := o.registerModes(f, &s, args)
	root := f.String("root", "/", "repository root")
	f.StringVar(root, "r", "/", "repository root")
	f.BoolVar(&s.Locator.VirtualHost, "virtual-host", false, "include URL authority under root")
	f.StringVar(&s.ConfigFile, "config-file", "", "override svnserve.conf")
	f.StringVar(&o.host, "listen-host", "", "listen hostname or IP")
	f.IntVar(&o.port, "listen-port", 3690, "TCP port")
	f.StringVar(&o.identity, "tunnel-user", "", "tunnel identity (default OS user)")
	f.StringVar(&o.pid, "pid-file", "", "write process ID after listening")
	f.StringVar(&o.logFile, "log-file", "", "append command and error log")
	version := f.Bool("version", false, "print version")
	f.BoolVar(&o.single, "single-thread", false, "serve one connection at a time")
	f.DurationVar(&s.HandshakeTimeout, "handshake-timeout", 0, "TCP handshake and initial authentication timeout")
	f.DurationVar(&s.IdleTimeout, "idle-timeout", 0, "TCP read timeout after handshake")
	f.DurationVar(&s.WriteTimeout, "write-timeout", 0, "TCP write timeout")
	f.IntVar(&s.MaxAuthAttempts, "max-auth-attempts", 0, "attempts per authentication exchange (0 unlimited)")
	f.IntVar(&s.MaxConnections, "max-threads", 256, "maximum concurrent clients")
	f.Bool("foreground", true, "stay in foreground (always)")
	compression := f.Int("compression", 5, "compression level (0-9)")
	f.IntVar(compression, "c", 5, "compression level (0-9)")
	req := f.Uint64("max-request-size", 16, "request limit in MiB (0 disables)")
	resp := f.Uint64("max-response-size", 0, "response limit in MiB (0 disables)")
	buildCache := cacheflags.Register(f)
	for _, name := range []string{"client-speed", "min-threads"} {
		f.String(name, "", "accepted for compatibility; ignored")
	}
	if err := parseOptions(f, args); err != nil {
		return err
	}
	if o.help {
		fmt.Fprintf(stdout, "usage: gosvnserve [-d | -i | -t | -X%s] [options]\n", serviceMode)
		f.SetOutput(stdout)
		f.PrintDefaults()
		return nil
	}
	if *version {
		if !o.quiet {
			fmt.Fprint(stdout, "gosvnserve, version ")
		}
		fmt.Fprintln(stdout, buildinfo.String())
		return nil
	}
	if err := o.validate(f); err != nil {
		return err
	}
	if s.HandshakeTimeout < 0 || s.IdleTimeout < 0 || s.WriteTimeout < 0 || s.MaxAuthAttempts < 0 {
		return errors.New("timeouts and authentication attempt limit must not be negative")
	}
	s.Locator.Cache = buildCache()
	s.MaxConnections = max(1, s.MaxConnections)
	if o.single {
		s.MaxConnections = 1
	}
	if *req >= 1<<43 || *resp >= 1<<43 {
		return errors.New("size limit out of range")
	}
	s.MaxRequestSize, s.MaxResponseSize = int64(*req<<20), int64(*resp<<20)
	*compression = max(0, min(9, *compression))
	s.Compression = compression
	if err := configurePaths(&s, *root); err != nil {
		return err
	}
	return o.start(ctx, &s, stdin, stdout, stderr)
}

func (o *serveOptions) registerModes(f *flag.FlagSet, s *svnproto.Server, args []string) string {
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
	serviceMode := ""
	if runtime.GOOS == "windows" {
		f.BoolFunc("service", "Windows service mode (Service Control Manager)", func(string) error {
			// APR rejects even --service=true for a no-argument option.
			if i := len(args) - f.NArg() - 1; i >= 0 && i < len(args) && strings.Contains(args[i], "=") {
				return flag.ErrHelp
			}
			o.service = true
			return nil
		})
		serviceMode = " | --service"
	}
	return serviceMode
}

func parseOptions(f *flag.FlagSet, args []string) error {
	err := f.Parse(args)
	if err == nil {
		return nil
	}
	if i := len(args) - f.NArg() - 1; i >= 0 {
		arg := args[i]
		if arg == "--service" || strings.HasPrefix(arg, "--service=") {
			reason := "invalid option"
			if runtime.GOOS == "windows" {
				reason = "erroneous argument"
			}
			return diagnostic("gosvnserve: " + reason + ": " + arg + "\n" + usage)
		}
	}
	return errctx.Wrap("parse svnserve options", err)
}

func (o *serveOptions) validate(f *flag.FlagSet) error {
	modes := 0
	for _, mode := range []bool{o.daemon, o.inetd, o.tunnel, o.once, o.service} {
		if mode {
			modes++
		}
	}
	if f.NArg() != 0 {
		return diagnostic(usage)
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
	return o.validateValues(f)
}

func (o *serveOptions) validateValues(f *flag.FlagSet) error {
	var optionErr error
	f.Visit(func(fl *flag.Flag) {
		switch fl.Name {
		case "tunnel-user":
			if !o.tunnel {
				optionErr = diagnostic("gosvnserve: E205000: Option --tunnel-user is only valid in tunnel mode")
			} else if o.identity == "" {
				optionErr = errors.New("--tunnel-user requires -t and a nonempty username")
			}
		case "config-file", "pid-file", "log-file", "listen-host":
			if fl.Value.String() == "" {
				optionErr = fmt.Errorf("empty --%s", fl.Name)
			}
		}
	})
	return optionErr
}

func configurePaths(s *svnproto.Server, root string) error {
	if root == "" {
		return errors.New("empty root")
	}
	var err error
	s.Locator.Root, err = filepath.Abs(root)
	if err != nil {
		return errctx.Wrap("resolve repository root", err)
	}
	info, err := os.Stat(s.Locator.Root)
	if err != nil {
		return errctx.Wrap("stat repository root", err)
	}
	if !info.IsDir() {
		return errors.New("root is not a directory")
	}
	if s.ConfigFile == "" {
		return nil
	}
	s.ConfigFile, err = filepath.Abs(s.ConfigFile)
	if err != nil {
		return errctx.Wrap("resolve config file", err)
	}
	file, err := os.Open(s.ConfigFile)
	if err != nil {
		return errctx.Wrap("open config file", err)
	}
	_, err = config.Parse(file)
	_ = file.Close()
	if err != nil {
		return errors.New("invalid config file")
	}
	return nil
}

func (o *serveOptions) start(ctx context.Context, s *svnproto.Server, stdin io.Reader, stdout, stderr io.Writer) error {
	if o.logFile != "" {
		logHandle, openErr := os.OpenFile(o.logFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if openErr != nil {
			return fmt.Errorf("open log file: %w", openErr)
		}
		defer logHandle.Close()
		s.Logger = slog.New(&logHandler{out: logHandle})
	} else if o.once && !o.quiet {
		s.Logger = slog.New(&logHandler{out: stderr})
	}
	if err := o.resolveIdentity(); err != nil {
		return err
	}
	if o.service {
		return runService(ctx, s, func() (net.Listener, error) { return o.listen(ctx) })
	}
	var l net.Listener
	if o.daemon || o.once {
		var err error
		l, err = o.listen(ctx)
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
	return serveConnections(ctx, s, l, o.once, o.identity, stdin, stdout)
}

func (o *serveOptions) resolveIdentity() error {
	if !o.tunnel || o.identity != "" {
		return nil
	}
	u, err := user.Current()
	if err != nil {
		return errctx.Wrap("get default tunnel user", err)
	}
	o.identity = u.Username
	if o.identity == "" {
		return errors.New("unknown tunnel user")
	}
	return nil
}

func (o *serveOptions) listen(ctx context.Context) (net.Listener, error) {
	l, err := listen(ctx, o.host, o.port, o.ipv6)
	if err != nil {
		return nil, err
	}
	if o.pid != "" {
		if err := writePID(o.pid); err != nil {
			_ = l.Close()
			return nil, err
		}
	}
	return l, nil
}

// Like svnserve.c:write_pid_file, replace rather than follow an old symlink.
func writePID(path string) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".gosvnserve-pid-*")
	if err != nil {
		return errctx.Wrap("create temporary PID file", err)
	}
	defer func() { _ = os.Remove(file.Name()) }()
	_, err = fmt.Fprintln(file, os.Getpid())
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	return errctx.Wrap("publish PID file", os.Rename(file.Name(), path))
}

func serveConnections(ctx context.Context, s *svnproto.Server, l net.Listener, once bool, identity string, stdin io.Reader, stdout io.Writer) error {
	done := make(chan error, 1)
	go func() {
		defer func() {
			if recover() != nil {
				done <- errors.New("gosvnserve: serve panic")
			}
		}()
		if l != nil && !once {
			done <- s.Serve(l)
			return
		}
		var rw io.ReadWriter = struct {
			io.Reader
			io.Writer
		}{stdin, stdout}
		if once {
			conn, err := l.Accept()
			if err != nil {
				done <- err
				return
			}
			_ = l.Close()
			rw = conn
		}
		done <- s.ServeConn(ctx, rw, identity)
	}()
	select {
	case err := <-done:
		if ctx.Err() == nil {
			return err
		}
	case <-ctx.Done():
	}
	return shutdownServer(s, l, once, stdin, stdout)
}

// Unblock a pending accept or stdio operation before waiting for active sessions.
func shutdownServer(s *svnproto.Server, l net.Listener, once bool, stdin io.Reader, stdout io.Writer) error {
	if once {
		_ = l.Close()
	} else if l == nil {
		for _, stream := range []any{stdin, stdout} {
			if closer, ok := stream.(io.Closer); ok {
				_ = closer.Close()
			}
		}
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return errctx.Wrap("shut down svnserve", s.Shutdown(shutdown))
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
			return nil, errctx.Wrap("resolve listen address", err)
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
	return l, errctx.Wrap("listen for SVN connections", err)
}
