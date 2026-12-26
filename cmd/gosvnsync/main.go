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
	"slices"
	"strings"
	"syscall"

	"github.com/otuschhoff/go-svn/auth"
	"github.com/otuschhoff/go-svn/config"
	"github.com/otuschhoff/go-svn/internal/buildinfo"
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
		return 0, 0, err
	}
	for _, r := range []*svn.Revision{&rr.Start, &rr.End} {
		if r.Kind == svn.RevisionHead {
			r.Number = svn.InvalidRevnum
		} else if r.Kind != svn.RevisionNumber {
			return 0, 0, svn.NewError(svn.ErrCLArgParsingError, fmt.Sprintf("Invalid revision range '%s'", value))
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
	return session, err
}

type cliError string

func (e cliError) Error() string { return string(e) }

const usage = `usage: svnsync SUBCOMMAND [ARGS & OPTIONS ...]
  initialize (init) DEST_URL SOURCE_URL [--allow-non-empty]
  synchronize (sync) DEST_URL [SOURCE_URL]
  copy-revprops DEST_URL [SOURCE_URL] [-r REV[:REV2]]
  info DEST_URL
  help [SUBCOMMAND]`

type options struct {
	mirror                                       svnsync.Mirror
	quiet, allowNonEmpty, help, version, noCache bool
	configDir, revision                          string
	source, dest, both                           credentials
}

func (o *options) flags() *flag.FlagSet {
	f := flag.NewFlagSet("svnsync", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	for _, entry := range [...]struct {
		prefix string
		creds  *credentials
	}{
		{"source-", &o.source},
		{"sync-", &o.dest},
		{"", &o.both},
	} {
		c := entry.creds
		f.StringVar(&c.user, entry.prefix+"username", "", "authentication username")
		f.Func(entry.prefix+"password", "authentication password", func(value string) error {
			c.pass = &value
			return nil
		})
	}
	f.StringVar(&o.configDir, "config-dir", "", "configuration directory")
	f.BoolVar(&o.noCache, "no-auth-cache", false, "do not save credentials")
	f.Bool("non-interactive", false, "never prompt (default)")
	f.BoolVar(&o.allowNonEmpty, "allow-non-empty", false, "accept existing matching history")
	f.BoolVar(&o.mirror.DisableLocking, "disable-locking", false, "use external locking")
	f.BoolVar(&o.mirror.StealLock, "steal-lock", false, "steal a stale lock")
	f.BoolVar(&o.mirror.SkipUnchanged, "skip-unchanged", false, "skip identical revprops")
	f.StringVar(&o.mirror.SourcePropEncoding, "source-prop-encoding", "", "source svn:* property encoding")
	for _, k := range []string{"q", "quiet"} {
		f.BoolVar(&o.quiet, k, false, "suppress progress")
	}
	for _, k := range []string{"r", "revision"} {
		f.StringVar(&o.revision, k, "", "revision or range")
	}
	f.BoolVar(&o.help, "help", false, "show help")
	f.BoolVar(&o.help, "h", false, "show help")
	f.BoolVar(&o.version, "version", false, "show program version")
	return f
}

// parseArgs returns the positional arguments, between which options may appear.
// Once "--" is encountered, all remaining arguments are treated as positional.
func parseArgs(f *flag.FlagSet, args []string) ([]string, error) {
	args = slices.Clone(args)
	var positional []string
	for len(args) > 0 {
		if args[0] == "--" {
			positional = append(positional, args[1:]...)
			break
		}
		if strings.HasPrefix(args[0], "-r") && len(args[0]) > 2 && args[0][2] != '=' {
			args[0] = "-r=" + args[0][2:]
		}
		if err := f.Parse(args); err != nil {
			return nil, err //nolint:wrapcheck // Printed to the user, who needs no further context.
		}
		remaining := f.Args()
		// If flag.Parse consumed "--", treat all remaining arguments as positional.
		consumed := len(args) - len(remaining)
		if consumed > 0 && args[consumed-1] == "--" {
			positional = append(positional, remaining...)
			break
		}
		args = remaining
		if len(args) > 0 {
			positional = append(positional, args[0])
			args = args[1:]
		}
	}
	return positional, nil
}

func nonNilContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func run(ctx context.Context, args []string, out io.Writer) error {
	ctx = nonNilContext(ctx)
	if out == nil {
		out = io.Discard
	}
	var o options
	f := o.flags()
	positional, err := parseArgs(f, args)
	if err != nil {
		return err
	}
	if o.version {
		if !o.quiet {
			fmt.Fprint(out, "gosvnsync, version ")
		}
		fmt.Fprintln(out, buildinfo.String())
		return nil
	}
	if o.help || len(positional) > 0 && positional[0] == "help" {
		fmt.Fprintln(out, usage)
		f.SetOutput(out)
		f.PrintDefaults()
		return nil
	}
	cmd, err := o.command(positional)
	if err != nil {
		return err
	}
	if o.both != (credentials{}) {
		if o.source != (credentials{}) || o.dest != (credentials{}) {
			return svn.NewError(svn.ErrCLArgParsingError, "Cannot mix shared and source/sync credentials")
		}
		o.source, o.dest = o.both, o.both
	}
	if !o.quiet {
		o.mirror.Notify = func(s string) { fmt.Fprint(out, s) }
	}
	return o.execute(ctx, cmd, out)
}

type command struct {
	name, dest, source string
	start, end         svn.Revnum
}

func (o *options) command(positional []string) (command, error) {
	if len(positional) < 2 || len(positional) > 3 {
		return command{}, errors.New(usage)
	}
	positional = append(positional, "") // An omitted source is empty.
	cmd := command{name: positional[0], dest: positional[1], source: positional[2]}
	switch cmd.name {
	case "init", "initialize":
		if cmd.source == "" {
			return command{}, errors.New(usage)
		}
	case "sync", "synchronize":
	case "copy-revprops":
		if cmd.source != "" && !svnpath.IsURL(cmd.source) {
			if o.revision != "" {
				return command{}, svn.NewError(svn.ErrCLArgParsingError, "Multiple revision arguments encountered")
			}
			o.revision, cmd.source = cmd.source, ""
		}
	case "info":
		if cmd.source != "" {
			return command{}, errors.New(usage)
		}
	default:
		// Preserve CLI text; svnsync.c:2301-2306 exits without an SVN error.
		return command{}, cliError("Unknown command: '" + cmd.name + "'")
	}
	if o.revision != "" && cmd.name != "copy-revprops" {
		return command{}, svn.NewError(svn.ErrCLArgParsingError, fmt.Sprintf("Subcommand '%s' doesn't accept option '-r'", cmd.name))
	}
	var err error
	cmd.start, cmd.end, err = revisions(o.revision)
	return cmd, err
}

func (o *options) execute(ctx context.Context, cmd command, out io.Writer) error {
	cfg, err := config.Load(o.configDir)
	if err != nil {
		return err
	}
	m := &o.mirror
	m.Destination, err = o.dest.open(ctx, cmd.dest, cfg, o.noCache)
	if err != nil {
		return err
	}
	defer func() { _ = m.Destination.Close() }()
	if cmd.source == "" {
		info, infoErr := svnsync.Info(ctx, m.Destination)
		if infoErr != nil {
			return infoErr
		}
		if cmd.name == "info" {
			_, err = fmt.Fprintf(out, "Source URL: %s\nSource Repository UUID: %s\nLast Merged Revision: %d\n", info.URL, info.UUID, info.LastMerged)
			return err
		}
		cmd.source = info.URL
	}
	m.Source, err = o.source.open(ctx, cmd.source, cfg, o.noCache)
	if err != nil {
		return err
	}
	defer func() { _ = m.Source.Close() }()
	switch cmd.name {
	case "init", "initialize":
		return m.Init(ctx, o.allowNonEmpty)
	case "copy-revprops":
		return m.CopyRevProps(ctx, cmd.start, cmd.end)
	default:
		return m.Sync(ctx)
	}
}
