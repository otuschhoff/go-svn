// Command gosvnadmin is a pure-Go Subversion repository administration CLI
// compatible with Apache Subversion's svnadmin.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/otuschhoff/go-svn/fs/fsfs"
	"github.com/otuschhoff/go-svn/internal/buildinfo"
	"github.com/otuschhoff/go-svn/internal/cacheflags"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	exitOK  = 0
	exitErr = 1

	lockDateLayout = "2006-01-02 15:04:05 -0700 (Mon, 02 Jan 2006)"
)

func main() {
	// Restore default signal disposition immediately once the first signal cancels
	// ctx so a second interrupt terminates even if stdin is blocked in a POSIX
	// read(2) syscall (accepted synchronous os.Stdin boundary, matching gosvnsync).
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	stopAfter := context.AfterFunc(ctx, stop)
	code := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	stopAfter()
	stop()
	os.Exit(code)
}

func programName() string {
	if len(os.Args) == 0 || os.Args[0] == "" {
		return "gosvnadmin"
	}
	return strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe")
}

func diagnosticName() string {
	if programName() == "svnadmin" {
		return "svnadmin"
	}
	return "gosvnadmin"
}

type cliOptions struct {
	help               bool
	version            bool
	quiet              bool
	revision           string
	revisionSet        bool
	txn                string
	txnSet             bool
	file               string
	fileSet            bool
	fsType             string
	fsTypeSet          bool
	compatibleVer      string
	compatibleVerSet   bool
	pre14              bool
	pre15              bool
	pre16              bool
	metadataOnly       bool
	skipRepCache       bool
	incremental        bool
	deltas             bool
	ignoreUUID         bool
	forceUUID          bool
	ignoreDates        bool
	usePreCommitHook   bool
	usePostCommitHook  bool
	usePreRevpropHook  bool
	usePostRevpropHook bool
	parentDir          string
	parentDirSet       bool
	cacheFlagSet       bool
	buildCache         func() *fsfs.Cache
}

func (o *cliOptions) flagSet() *flag.FlagSet {
	f := flag.NewFlagSet("gosvnadmin", flag.ContinueOnError)
	f.SetOutput(io.Discard)

	baseBuilder := cacheflags.Register(f)
	o.buildCache = baseBuilder

	for _, k := range [...]string{"h", "?", "help"} {
		f.BoolVar(&o.help, k, false, "show help")
	}
	f.BoolVar(&o.version, "version", false, "show version")
	for _, k := range [...]string{"q", "quiet"} {
		f.BoolVar(&o.quiet, k, false, "quiet output")
	}
	for _, k := range [...]string{"r", "revision"} {
		f.Func(k, "revision or range", func(v string) error {
			if o.revisionSet {
				return svn.NewError(svn.ErrCLArgParsingError, "Multiple revision arguments encountered")
			}
			o.revision = v
			o.revisionSet = true
			return nil
		})
	}
	for _, k := range [...]string{"t", "transaction"} {
		f.Func(k, "transaction name", func(v string) error {
			o.txn = v
			o.txnSet = true
			return nil
		})
	}
	for _, k := range [...]string{"F", "file"} {
		f.Func(k, "input or output file", func(v string) error {
			o.file = v
			o.fileSet = true
			return nil
		})
	}
	f.Func("fs-type", "filesystem backend type", func(v string) error {
		o.fsType = v
		o.fsTypeSet = true
		return nil
	})
	f.Func("compatible-version", "compatible Subversion release", func(v string) error {
		o.compatibleVer = v
		o.compatibleVerSet = true
		return nil
	})
	f.BoolVar(&o.pre14, "pre-1.4-compatible", false, "FSFS format 1")
	f.BoolVar(&o.pre15, "pre-1.5-compatible", false, "FSFS format 2")
	f.BoolVar(&o.pre16, "pre-1.6-compatible", false, "FSFS format 3")
	f.BoolVar(&o.metadataOnly, "metadata-only", false, "verify metadata/indexes only")
	f.BoolVar(&o.skipRepCache, "skip-rep-cache", false, "skip rep-cache verification")
	f.BoolVar(&o.incremental, "incremental", false, "incremental dump or hotcopy")
	f.BoolVar(&o.deltas, "deltas", false, "svndiff deltas in dump")
	f.BoolVar(&o.ignoreUUID, "ignore-uuid", false, "ignore dump UUID")
	f.BoolVar(&o.forceUUID, "force-uuid", false, "force dump UUID")
	f.BoolVar(&o.ignoreDates, "ignore-dates", false, "ignore dump svn:date")
	f.BoolVar(&o.usePreCommitHook, "use-pre-commit-hook", false, "run pre-commit on load")
	f.BoolVar(&o.usePostCommitHook, "use-post-commit-hook", false, "run post-commit on load")
	f.BoolVar(&o.usePreRevpropHook, "use-pre-revprop-change-hook", false, "run pre-revprop-change")
	f.BoolVar(&o.usePostRevpropHook, "use-post-revprop-change-hook", false, "run post-revprop-change")
	f.Func("parent-dir", "load target directory", func(v string) error {
		o.parentDir = v
		o.parentDirSet = true
		return nil
	})
	return f
}

type adminErrWriter struct {
	w   io.Writer
	err error
}

func (ew *adminErrWriter) Write(p []byte) (int, error) {
	if ew.err != nil {
		return 0, ew.err
	}
	n, err := ew.w.Write(p)
	if err != nil {
		ew.err = err
	}
	return n, err
}

func flagTakesSeparateValue(tok string) bool {
	if strings.Contains(tok, "=") {
		return false
	}
	name := strings.TrimLeft(tok, "-")
	switch name {
	case "r", "revision", "t", "transaction", "F", "file", "M", "memory-cache-size",
		"fs-type", "compatible-version", "parent-dir",
		"cache-txdeltas", "cache-fulltexts", "cache-revprops", "cache-nodeprops", "block-read":
		return true
	default:
		return false
	}
}

func expandCompactShortArg(arg string) string {
	for _, short := range [...]string{"-r", "-t", "-F", "-M"} {
		if strings.HasPrefix(arg, short) && len(arg) > len(short) && arg[len(short)] != '=' {
			return short + "=" + arg[len(short):]
		}
	}
	return arg
}

func normalizeFlagTokensOnly(args []string) {
	expectValue := false
	for i, tok := range args {
		if expectValue {
			expectValue = false
			continue
		}
		if tok == "--" {
			return
		}
		if !strings.HasPrefix(tok, "-") || tok == "-" {
			continue
		}
		expanded := expandCompactShortArg(tok)
		args[i] = expanded
		expectValue = flagTakesSeparateValue(expanded)
	}
}

func markVisitedCacheFlags(f *flag.FlagSet, o *cliOptions) {
	f.Visit(func(fl *flag.Flag) {
		switch fl.Name {
		case "M", "memory-cache-size", "cache-txdeltas", "cache-fulltexts", "cache-revprops", "cache-nodeprops", "block-read":
			o.cacheFlagSet = true
		}
	})
}

func parseInterleavedArgs(f *flag.FlagSet, o *cliOptions, rawArgs []string) ([]string, error) {
	args := slices.Clone(rawArgs)
	normalizeFlagTokensOnly(args)
	var positional []string
	for len(args) > 0 {
		if args[0] == "--" {
			positional = append(positional, args[1:]...)
			break
		}
		if err := f.Parse(args); err != nil {
			return nil, svn.NewError(svn.ErrCLArgParsingError, err.Error())
		}
		markVisitedCacheFlags(f, o)
		remaining := f.Args()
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

func nonNilAdminCtx(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	ctx = nonNilAdminCtx(ctx)
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	outW := &adminErrWriter{w: stdout}
	var opts cliOptions
	f := opts.flagSet()
	positional, err := parseInterleavedArgs(f, &opts, args)
	if err != nil {
		reportAdminError(stderr, err)
		return exitErr
	}
	if code, handled := handleMetaFlags(&opts, positional, outW, stderr); handled {
		if code == exitOK && outW.err != nil {
			reportAdminError(stderr, outW.err)
			return exitErr
		}
		return code
	}
	if len(positional) == 0 {
		fmt.Fprintf(stderr, "Type '%s help' for usage.\n", diagnosticName())
		return exitErr
	}
	sub := canonicalSubcommand(positional[0])
	if _, ok := subcommandHelpText(sub); !ok {
		reportAdminError(stderr, svn.NewError(svn.ErrCLArgParsingError, fmt.Sprintf("Unknown subcommand: '%s'\nType '%s help' for usage.", positional[0], diagnosticName())))
		return exitErr
	}
	if err = validateOptionsForSubcommand(sub, &opts); err != nil {
		reportAdminError(stderr, err)
		return exitErr
	}
	if err = executeSubcommand(ctx, sub, positional[1:], &opts, stdin, outW, stderr); err != nil {
		reportAdminError(stderr, err)
		return exitErr
	}
	if outW.err != nil {
		reportAdminError(stderr, outW.err)
		return exitErr
	}
	return exitOK
}

func handleMetaFlags(opts *cliOptions, positional []string, stdout, stderr io.Writer) (int, bool) {
	if opts.version {
		if len(positional) > 0 && canonicalSubcommand(positional[0]) != "help" {
			reportAdminError(stderr, svn.NewError(svn.ErrCLArgParsingError, fmt.Sprintf("Subcommand '%s' doesn't accept option '--version'", positional[0])))
			return exitErr, true
		}
		writeVersion(stdout, opts.quiet)
		return exitOK, true
	}
	if !opts.help && (len(positional) == 0 || canonicalSubcommand(positional[0]) != "help") {
		return exitOK, false
	}
	topics := positional
	if len(positional) > 0 && canonicalSubcommand(positional[0]) == "help" {
		topics = positional[1:]
	}
	if helpErr := writeHelp(stdout, topics); helpErr != nil {
		reportAdminError(stderr, helpErr)
		return exitErr, true
	}
	return exitOK, true
}

func writeVersion(stdout io.Writer, quiet bool) {
	if quiet {
		fmt.Fprintln(stdout, buildinfo.String())
		return
	}
	fmt.Fprintf(stdout, "%s, version %s\n\n", diagnosticName(), buildinfo.String())
	fmt.Fprintln(stdout, "The following repository back-end (FS) modules are available:")
	fmt.Fprintln(stdout)
	fmt.Fprintln(stdout, "* fs_fs : Module for working with a plain file (FSFS) repository.")
}

func writeHelp(stdout io.Writer, topics []string) error {
	if len(topics) == 0 {
		fmt.Fprint(stdout, generalHelpText)
		return nil
	}
	for i, topic := range topics {
		text, ok := subcommandHelpText(topic)
		if !ok {
			return svn.NewError(svn.ErrCLArgParsingError, fmt.Sprintf("\"%s\": unknown command.", topic))
		}
		if i > 0 {
			fmt.Fprintln(stdout)
		}
		fmt.Fprint(stdout, text)
	}
	return nil
}

func reportAdminError(stderr io.Writer, err error) {
	if err == nil {
		return
	}
	name := diagnosticName()
	if code, ok := svn.ErrorCode(err); ok {
		fmt.Fprintf(stderr, "%s: E%06d: %s\n", name, int(code), adminErrorText(err))
		if e, okType := errors.AsType[*svn.Error](err); okType && code == svn.ErrReposPostCommitHookFailed && e.Child != nil {
			fmt.Fprintf(stderr, "%s: E%06d: %s\n", name, int(svn.ErrReposHookFailure), adminErrorText(e.Child))
		}
		return
	}
	fmt.Fprintf(stderr, "%s: E%06d: %s\n", name, int(svn.ErrBase), err.Error())
}

func adminErrorText(err error) string {
	if e, ok := errors.AsType[*svn.Error](err); ok && e.Message != "" {
		return e.Message
	}
	return err.Error()
}
