// Command gosvnsync is a non-interactive svnsync client.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/otuschhoff/go-svn/auth"
	"github.com/otuschhoff/go-svn/config"
	"github.com/otuschhoff/go-svn/internal/buildinfo"
	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/ra"
	_ "github.com/otuschhoff/go-svn/ra/ralocal"
	_ "github.com/otuschhoff/go-svn/radav"
	_ "github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
	"github.com/otuschhoff/go-svn/svnsync"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	err := run(ctx, os.Args[1:], os.Stdout)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "svnsync:", err)
		os.Exit(1)
	}
}

// svnsync.c (1.15.0): resolve_revnums.
func revisions(value string) (svn.Revnum, svn.Revnum, error) {
	if value == "" {
		return 0, svn.InvalidRevnum, nil
	}
	rr, err := svn.ParseRevisionRange(value)
	if err != nil {
		return 0, 0, errctx.Wrap("parse revision range", err)
	}
	for _, r := range []*svn.Revision{&rr.Start, &rr.End} {
		if r.Kind == svn.RevisionHead {
			r.Number = svn.InvalidRevnum
		} else if r.Kind != svn.RevisionNumber {
			return 0, 0, &svn.Error{Code: svn.ErrCLArgParsingError, Message: fmt.Sprintf("Invalid revision range '%s'", value)}
		}
	}
	return rr.Start.Number, rr.End.Number, nil
}

type credentials struct {
	user string
	pass *string
}

func (c credentials) open(ctx context.Context, url string, cfg *config.Config, noCache bool) (ra.Session, error) {
	baton := auth.NewCommandLineBaton(cfg, noCache)
	baton.DefaultUsername = c.user
	baton.DefaultPassword = c.pass
	session, _, err := ra.Open(ctx, url, &ra.Callbacks{Config: cfg, Auth: baton})
	return session, errctx.Wrap("open repository session", err)
}

type cliError string

func (e cliError) Error() string { return string(e) }

const usage = `usage: svnsync SUBCOMMAND [ARGS & OPTIONS ...]
  initialize (init) DEST_URL SOURCE_URL [--allow-non-empty]
  synchronize (sync) DEST_URL [SOURCE_URL]
  copy-revprops DEST_URL [SOURCE_URL] [-r REV[:REV2]]
  info DEST_URL
  help [SUBCOMMAND]`

type command struct {
	mirror                   svnsync.Mirror
	source, dest             credentials
	allow, noCache           bool
	name, destURL, sourceURL string
	start, end               svn.Revnum
}

func run(ctx context.Context, args []string, out io.Writer) error {
	var c command
	var quiet, help, showVersion bool
	var dir, rev string
	var both credentials
	f := flag.NewFlagSet("svnsync", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	for prefix, creds := range map[string]*credentials{"source-": &c.source, "sync-": &c.dest, "": &both} {
		f.StringVar(&creds.user, prefix+"username", "", "authentication username")
		f.Func(prefix+"password", "authentication password", func(value string) error {
			creds.pass = &value
			return nil
		})
	}
	f.StringVar(&dir, "config-dir", "", "configuration directory")
	f.BoolVar(&c.noCache, "no-auth-cache", false, "do not save credentials")
	f.Bool("non-interactive", false, "never prompt (default)")
	f.BoolVar(&c.allow, "allow-non-empty", false, "accept existing matching history")
	f.BoolVar(&c.mirror.DisableLocking, "disable-locking", false, "use external locking")
	f.BoolVar(&c.mirror.StealLock, "steal-lock", false, "steal a stale lock")
	f.BoolVar(&c.mirror.SkipUnchanged, "skip-unchanged", false, "skip identical revprops")
	f.StringVar(&c.mirror.SourcePropEncoding, "source-prop-encoding", "", "source svn:* property encoding")
	f.BoolVar(&quiet, "q", false, "suppress progress")
	f.BoolVar(&quiet, "quiet", false, "suppress progress")
	f.StringVar(&rev, "r", "", "revision or range")
	f.StringVar(&rev, "revision", "", "revision or range")
	f.BoolVar(&help, "help", false, "show help")
	f.BoolVar(&help, "h", false, "show help")
	f.BoolVar(&showVersion, "version", false, "show program version")
	positional, err := parseFlags(f, args)
	if err != nil {
		return err
	}
	if showVersion {
		if quiet {
			fmt.Fprintln(out, buildinfo.String())
			return nil
		}
		fmt.Fprintf(out, "gosvnsync, version %s\n", buildinfo.String())
		return nil
	}
	if help || len(positional) > 0 && positional[0] == "help" {
		fmt.Fprintln(out, usage)
		f.SetOutput(out)
		f.PrintDefaults()
		return nil
	}
	if err = c.parseArgs(positional, rev); err != nil {
		return err
	}
	if both != (credentials{}) {
		if c.source != (credentials{}) || c.dest != (credentials{}) {
			return &svn.Error{Code: svn.ErrCLArgParsingError, Message: "Cannot mix shared and source/sync credentials"}
		}
		c.source, c.dest = both, both
	}
	if !quiet {
		c.mirror.Notify = func(s string) { fmt.Fprint(out, s) }
	}
	return c.execute(ctx, dir, out)
}

// svnsync permits options between positional arguments and compact -rN ranges.
func parseFlags(f *flag.FlagSet, args []string) ([]string, error) {
	var positional []string
	for len(args) > 0 {
		if strings.HasPrefix(args[0], "-r") && len(args[0]) > 2 && args[0][2] != '=' {
			args[0] = "-r=" + args[0][2:]
		}
		if err := f.Parse(args); err != nil {
			return nil, errctx.Wrap("parse svnsync options", err)
		}
		args = f.Args()
		if len(args) > 0 {
			positional = append(positional, args[0])
			args = args[1:]
		}
	}
	return positional, nil
}

func (c *command) parseArgs(positional []string, rev string) error {
	if len(positional) < 2 || len(positional) > 3 {
		return errors.New(usage)
	}
	c.name, c.destURL = positional[0], positional[1]
	if len(positional) == 3 {
		c.sourceURL = positional[2]
	}
	switch c.name {
	case "init", "initialize":
		if c.sourceURL == "" {
			return errors.New(usage)
		}
	case "sync", "synchronize":
	case "copy-revprops":
		if c.sourceURL == "" || svnpath.IsURL(c.sourceURL) {
			break
		}
		if rev != "" {
			return &svn.Error{Code: svn.ErrCLArgParsingError, Message: "Multiple revision arguments encountered"}
		}
		rev, c.sourceURL = c.sourceURL, ""
	case "info":
		if c.sourceURL != "" {
			return errors.New(usage)
		}
	default:
		// Preserve CLI text; svnsync.c:2301-2306 exits without an SVN error.
		return cliError("Unknown command: '" + c.name + "'")
	}
	if rev != "" && c.name != "copy-revprops" {
		return &svn.Error{Code: svn.ErrCLArgParsingError, Message: fmt.Sprintf("Subcommand '%s' doesn't accept option '-r'", c.name)}
	}
	var err error
	c.start, c.end, err = revisions(rev)
	return err
}

func (c command) execute(ctx context.Context, dir string, out io.Writer) error {
	m := c.mirror
	cfg, err := config.Load(dir)
	if err != nil {
		return errctx.Wrap("load client configuration", err)
	}
	m.Destination, err = c.dest.open(ctx, c.destURL, cfg, c.noCache)
	if err != nil {
		return err
	}
	defer func() { _ = m.Destination.Close() }()
	if c.sourceURL == "" {
		info, infoErr := svnsync.Info(ctx, m.Destination)
		if infoErr != nil {
			return errctx.Wrap("read mirror metadata", infoErr)
		}
		if c.name == "info" {
			_, err = fmt.Fprintf(out, "Source URL: %s\nSource Repository UUID: %s\nLast Merged Revision: %d\n", info.URL, info.UUID, info.LastMerged)
			return errctx.Wrap("write mirror information", err)
		}
		c.sourceURL = info.URL
	}
	m.Source, err = c.source.open(ctx, c.sourceURL, cfg, c.noCache)
	if err != nil {
		return err
	}
	defer func() { _ = m.Source.Close() }()
	switch c.name {
	case "init", "initialize":
		return errctx.Wrap("initialize mirror", m.Init(ctx, c.allow))
	case "copy-revprops":
		return errctx.Wrap("copy revision properties", m.CopyRevProps(ctx, c.start, c.end))
	default:
		return errctx.Wrap("synchronize mirror", m.Sync(ctx))
	}
}
