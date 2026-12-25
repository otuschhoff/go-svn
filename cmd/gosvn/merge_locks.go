package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/term"

	"github.com/otuschhoff/go-svn/client"
	"github.com/otuschhoff/go-svn/internal/cmdsplit"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
	"github.com/otuschhoff/go-svn/wc"
)

func (cmd *command) lock(ctx context.Context, args []string) error {
	flags := newFlagSet("lock", cmd.stderr)
	force := flags.Bool("force", false, "steal lock")
	if err := flags.Parse(args); err != nil {
		return fmt.Errorf("parse lock flags: %w", err)
	}
	if flags.NArg() == 0 {
		return svn.ErrCLInsufficientArgs
	}
	message, err := cmd.messageText("Lock comment")
	if err != nil {
		return err
	}
	return cmd.lockTargets(ctx, flags.Args(), "obtained", func(target string) error {
		if _, lockErr := cmd.client.Lock(ctx, target, client.LockOptions{Comment: message, Force: *force}); lockErr != nil {
			return fmt.Errorf("lock %s: %w", target, lockErr)
		}
		return nil
	})
}

func (cmd *command) lockTargets(ctx context.Context, targets []string, verb string, operation func(string) error) error {
	if len(targets) == 0 {
		return svn.ErrCLArgParsingError
	}
	if !isURL(targets[0]) {
		var err error
		targets, err = cmd.prepareLocalLockTargets(ctx, targets)
		if err != nil {
			return err
		}
	}
	failed := false
	for _, target := range targets {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := operation(target); err != nil {
			code := errorCode(err)
			if !isLockWarningCode(code) {
				return err
			}
			fmt.Fprintf(cmd.stderr, "%s: warning: W%06d: %s\n", diagnosticName(), code, errorText(err))
			failed = true
		}
	}
	if failed {
		return svn.NewError(svn.ErrIllegalTarget, "One or more locks could not be "+verb)
	}
	return nil
}

func (cmd *command) prepareLocalLockTargets(ctx context.Context, targets []string) ([]string, error) {
	valid := targets[:0]
	for _, p := range targets {
		if strings.EqualFold(filepath.Base(p), ".svn") {
			fmt.Fprintf(cmd.stderr, "%s: Skipping argument: E200025: '%s' ends in a reserved name\n", diagnosticName(), p)
			continue
		}
		valid = append(valid, p)
	}
	if len(valid) == 0 {
		return nil, svn.ErrCLInsufficientArgs
	}
	abs := make([]string, len(valid))
	for i, p := range valid {
		a, err := filepath.Abs(p)
		if err != nil {
			return nil, fmt.Errorf("abs %s: %w", p, err)
		}
		abs[i] = a
	}
	base, _, err := svnpath.DirentCondense(abs, false)
	if err != nil {
		return nil, fmt.Errorf("condense lock targets: %w", err)
	}
	if base == abs[0] {
		base = filepath.Dir(base)
	}
	if _, err = wc.FindRoot(ctx, base); err == nil {
		cmd.commitBase = base
	}
	return abs, nil
}

const (
	// svn_error_codes.h: SVN_ERR_CATEGORY_SIZE is 5000; FS (160000) and REPOS
	// (165000) errors other than post-hook failures are non-fatal per-target
	// warnings in svn/lock-cmd.c and svn/unlock-cmd.c.
	svnErrorCategorySize        = 5000
	svnLockWarningCategoryStart = int(svn.ErrFSGeneral)
	svnLockWarningCategoryEnd   = int(svn.ErrReposLocked) + svnErrorCategorySize
)

func isLockWarningCode(code int) bool {
	if code == int(svn.ErrReposPostLockHookFailed) || code == int(svn.ErrReposPostUnlockHookFailed) {
		return false
	}
	return (code >= svnLockWarningCategoryStart && code < svnLockWarningCategoryEnd) || code == int(svn.ErrRANotAuthorized)
}

func (cmd *command) unlock(ctx context.Context, args []string) error {
	flags := newFlagSet("unlock", cmd.stderr)
	force := flags.Bool("force", false, "break lock")
	if err := flags.Parse(args); err != nil {
		return fmt.Errorf("parse unlock flags: %w", err)
	}
	if flags.NArg() == 0 {
		return svn.ErrCLInsufficientArgs
	}
	return cmd.lockTargets(ctx, flags.Args(), "released", func(target string) error {
		return cmd.client.Unlock(ctx, target, *force)
	})
}

func (cmd *command) export(ctx context.Context, args []string) error {
	flags := newFlagSet("export", cmd.stderr)
	native := flags.String("native-eol", "", "native line ending style")
	ignoreKeywords := flags.Bool("ignore-keywords", false, "do not expand keywords")
	depth := depthFlag(flags, svn.DepthInfinity)
	revision := flags.String("revision", "", "revision")
	flags.StringVar(revision, "r", "", "revision")
	force := flags.Bool("force", false, "overwrite")
	ignoreExternals := flags.Bool("ignore-externals", false, "ignore externals")
	if err := flags.Parse(args); err != nil {
		return fmt.Errorf("parse export flags: %w", err)
	}
	if flags.NArg() == 0 {
		return svn.ErrCLInsufficientArgs
	}
	if flags.NArg() > 2 {
		return svn.ErrCLArgParsingError
	}
	source, _, err := client.SplitPegTarget(flags.Arg(0))
	if err != nil {
		return err
	}
	destination := filepath.Base(strings.TrimSuffix(source, "/"))
	if flags.NArg() == 2 {
		destination = flags.Arg(1)
	}
	parsed, err := parseRevision(*revision)
	if err != nil {
		return err
	}
	rev, err := cmd.client.Export(ctx, flags.Arg(0), destination, client.ExportOptions{
		Depth:           depth,
		InfoOptions:     client.InfoOptions{Revision: parsed},
		Force:           *force,
		IgnoreExternals: *ignoreExternals,
		NativeEOL:       *native,
		IgnoreKeywords:  *ignoreKeywords,
	})
	if errors.Is(err, os.ErrExist) {
		return svn.NewError(svn.ErrAPRExist, fmt.Sprintf("Can't create directory '%s': File exists", destination))
	}
	if err != nil {
		return fmt.Errorf("export: %w", err)
	}
	if rev.IsValid() && isURL(flags.Arg(0)) {
		fmt.Fprintf(cmd.stdout, "Exported revision %d.\n", rev)
	} else {
		fmt.Fprintln(cmd.stdout, "Export complete.")
	}
	return nil
}

func (cmd *command) importPath(ctx context.Context, args []string) error {
	flags := newFlagSet("import", cmd.stderr)
	auto := flags.Bool("auto-props", false, "enable automatic properties")
	noAuto := flags.Bool("no-auto-props", false, "disable automatic properties")
	force := flags.Bool("force", false, "skip unsupported nodes")
	depth := depthFlag(flags, svn.DepthInfinity)
	revprops := commitProperties(flags)
	parents := flags.Bool("parents", true, "create parents")
	noIgnore := flags.Bool("no-ignore", false, "disregard ignores")
	if err := flags.Parse(args); err != nil {
		return fmt.Errorf("parse import flags: %w", err)
	}
	source, target := ".", flags.Arg(0)
	switch flags.NArg() {
	case 0:
		return svn.NewError(svn.ErrCLInsufficientArgs, "Repository URL required when importing")
	case 1:
	case 2: //nolint:mnd // path and URL
		source, target = flags.Arg(0), flags.Arg(1)
	default:
		return svn.NewError(svn.ErrCLArgParsingError, "Too many arguments to import command")
	}
	if !isURL(target) {
		return svn.NewError(svn.ErrCLArgParsingError, fmt.Sprintf("Invalid URL '%s'", target))
	}
	logMessage, err := cmd.logMessage(ctx)
	if err != nil {
		return err
	}
	root, destination, _, err := cmd.client.ResolveCommitURL(ctx, target)
	if err != nil {
		return fmt.Errorf("resolve import URL: %w", err)
	}
	opts, err := cmd.addOptions(*auto, *noAuto)
	if err != nil {
		return err
	}
	info, err := cmd.client.Import(ctx, source, root, destination, client.ImportOptions{
		RevisionProperties: revprops(logMessage),
		Depth:              *depth,
		Parents:            *parents,
		NoIgnore:           *noIgnore,
		Force:              *force,
		GlobalIgnores:      opts.GlobalIgnores,
		ConfigAutoProps:    opts.ConfigAutoProps,
		NoAutoProps:        *noAuto,
	})
	if err != nil {
		return fmt.Errorf("import: %w", err)
	}
	if info.Revision.IsValid() {
		fmt.Fprintf(cmd.stdout, "Committing transaction...\nCommitted revision %d.\n", info.Revision)
	}
	return nil
}

type mergeFlags struct {
	verbose        bool
	diff3          string
	mixed          bool
	reintegrate    bool
	depth          svn.Depth
	extensions     string
	ranges         []svn.RevisionRange
	recordOnly     bool
	ignoreAncestry bool
	dryRun         bool
	force          bool
	acceptValue    string
	args           []string
}

func (cmd *command) merge(ctx context.Context, args []string) error {
	mf, err := cmd.parseMergeFlags(args)
	if err != nil {
		return err
	}
	options, err := cmd.buildMergeOptions(mf, args)
	if err != nil {
		return err
	}
	conflicts := &conflictCounts{}
	options.Notify = conflicts.add
	options.Warn = func(warnErr error) {
		letter := 'E'
		if errors.Is(warnErr, svn.ErrClientConflictOptionNotApplicable) {
			letter = 'W'
		}
		fmt.Fprintf(cmd.stderr, "%s: warning: %c%06d: %s\n", diagnosticName(), letter, errorCode(warnErr), errorText(warnErr))
	}

	two, err := classifyMergeSources(mf.args, mf.ranges)
	if err != nil {
		return err
	}
	target, err := cmd.resolveMergeTarget(ctx, mf.args, two)
	if err != nil {
		return err
	}
	if mf.verbose && !mf.reintegrate {
		fmt.Fprintln(cmd.stdout, "--- Merging")
	}
	for retry := true; retry; {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		err = cmd.dispatchMerge(ctx, mf, two, target, options)
		var resolveErr error
		if retry, resolveErr = cmd.resolveMergeConflicts(ctx, conflicts, options, args, err); resolveErr != nil {
			return resolveErr
		}
	}
	// svn prints no summary after this error.
	// errors.Is would match every error with this code.
	if failure, ok := errors.AsType[*svn.Error](err); ok && failure == client.ErrConflictsUnresolved {
		return err
	}
	cmd.printConflicts(conflicts)
	return err
}

// resolveMergeConflicts asks for the conflicts of a merge. It returns true if that resolved
// all conflicts that stopped the merge before its last range.
func (cmd *command) resolveMergeConflicts(ctx context.Context, conflicts *conflictCounts, options client.MergeOptions, args []string, mergeErr error) (bool, error) {
	stopped := errors.Is(mergeErr, svn.ErrWCFoundConflict)
	if len(conflicts.open) == 0 || options.DryRun || mergeErr != nil && !stopped || hasAcceptOption(args) {
		return false, nil
	}
	interactive, err := cmd.isInteractive()
	if err != nil || !interactive {
		return false, err
	}
	paths := make([]string, len(conflicts.open))
	for i, n := range conflicts.open {
		paths[i] = n.Path
	}
	slices.Sort(paths)
	if err = cmd.resolveInteractive(ctx, slices.Compact(paths), svn.DepthEmpty); err != nil {
		return false, err
	}
	if err = conflicts.close(func(p string) (bool, error) {
		c, describeErr := cmd.client.DescribeConflict(ctx, p)
		if errors.Is(describeErr, svn.ErrWCPathNotFound) {
			return true, nil
		}
		return c == nil, describeErr
	}); err != nil {
		return false, err
	}
	return stopped && len(conflicts.open) == 0, nil
}

func hasAcceptOption(args []string) bool {
	return slices.ContainsFunc(args, func(arg string) bool { return arg == "--accept" || strings.HasPrefix(arg, "--accept=") })
}

func (cmd *command) parseMergeFlags(args []string) (mergeFlags, error) {
	flags := newFlagSet("merge", cmd.stderr)
	var mf mergeFlags
	flags.BoolVar(&mf.verbose, "verbose", false, "show merge progress")
	flags.StringVar(&mf.diff3, "diff3-cmd", "", "external merge executable")
	flags.BoolVar(&mf.mixed, "allow-mixed-revisions", false, "allow mixed revisions")
	flags.BoolVar(&mf.reintegrate, "reintegrate", false, "reintegrate branch")
	depth := depthFlag(flags, svn.DepthUnknown)
	flags.StringVar(&mf.extensions, "extensions", "", "diff options")
	flags.StringVar(&mf.extensions, "x", "", "diff options")
	addRange := func(value string) error {
		r, err := parseRevisionRanges(value)
		mf.ranges = append(mf.ranges, r...)
		return err
	}
	addChange := func(value string) error {
		r, err := parseChangeRanges([]string{value})
		mf.ranges = append(mf.ranges, r...)
		return err
	}
	flags.Func("revision", "revision range", addRange)
	flags.Func("r", "revision range", addRange)
	flags.Func("change", "change number", addChange)
	flags.Func("c", "change number", addChange)
	flags.BoolVar(&mf.recordOnly, "record-only", false, "record mergeinfo only")
	flags.BoolVar(&mf.ignoreAncestry, "ignore-ancestry", false, "ignore ancestry")
	flags.BoolVar(&mf.dryRun, "dry-run", false, "do not change working copy")
	flags.BoolVar(&mf.force, "force", false, "force")
	flags.StringVar(&mf.acceptValue, "accept", "postpone", "conflict choice")
	if err := flags.Parse(args); err != nil {
		return mf, fmt.Errorf("parse merge flags: %w", err)
	}
	if flags.NArg() == 0 {
		return mf, svn.NewError(svn.ErrCLInsufficientArgs, "Merge source required")
	}
	if flags.NArg() > 3 {
		return mf, svn.NewError(svn.ErrCLArgParsingError, "Too many arguments given")
	}
	mf.depth = *depth
	mf.args = flags.Args()
	return mf, nil
}

func (cmd *command) buildMergeOptions(mf mergeFlags, rawArgs []string) (client.MergeOptions, error) {
	x, err := diffExtensions(mf.extensions)
	if err != nil {
		return client.MergeOptions{}, err
	}
	accept, err := parseAccept(mf.acceptValue)
	if err != nil {
		return client.MergeOptions{}, err
	}
	if err = checkReintegrateOptions(mf); err != nil {
		return client.MergeOptions{}, err
	}
	depth := mf.depth
	if depth == svn.DepthUnknown {
		depth = svn.DepthInfinity
	}
	options := client.MergeOptions{
		ExternalDiff3:       mf.diff3,
		IgnoreSpaceChange:   x.IgnoreSpaceChange,
		IgnoreAllSpace:      x.IgnoreAllSpace,
		IgnoreEOL:           x.IgnoreEOL,
		Ranges:              mf.ranges,
		Depth:               depth,
		AllowMixedRevisions: mf.mixed,
		RecordOnly:          mf.recordOnly,
		IgnoreAncestry:      mf.ignoreAncestry,
		DryRun:              mf.dryRun,
		Force:               mf.force,
		Accept:              accept,
	}
	if err = cmd.configureInteractiveMerge(&options, rawArgs); err != nil {
		return client.MergeOptions{}, err
	}
	return options, nil
}

// checkReintegrateOptions reports the first option that --reintegrate excludes, in the order of svn.
func checkReintegrateOptions(mf mergeFlags) error {
	if !mf.reintegrate {
		return nil
	}
	exclusive := func(message string) error { return svn.NewError(svn.ErrCLMutuallyExclusiveArgs, message) }
	switch {
	case len(mf.ranges) > 0:
		return svn.NewError(svn.ErrCLArgParsingError, "-r and -c can't be used with --reintegrate")
	case mf.ignoreAncestry:
		return exclusive("--reintegrate cannot be used with --ignore-ancestry")
	case mf.recordOnly:
		return exclusive("--reintegrate cannot be used with --record-only")
	case mf.depth != svn.DepthUnknown:
		return exclusive("--depth cannot be used with --reintegrate")
	case mf.force:
		return exclusive("--force cannot be used with --reintegrate")
	case len(mf.args) == 3:
		return svn.NewError(svn.ErrCLArgParsingError, "--reintegrate can only be used with a single merge source")
	case mf.mixed:
		return exclusive("--allow-mixed-revisions cannot be used with --reintegrate")
	}
	return nil
}

func (cmd *command) configureInteractiveMerge(options *client.MergeOptions, rawArgs []string) error {
	input, _ := cmd.stdin.(*os.File)
	isTTY := input != nil && term.IsTerminal(int(input.Fd()))
	if (!cmd.global.forceInteractive && !isTTY) || cmd.global.nonInteractive || options.DryRun {
		return nil
	}
	if hasAcceptOption(rawArgs) {
		return nil
	}
	interactive, err := cmd.client.Callbacks.Config.GetBool("miscellany", "interactive-conflicts", true)
	if err != nil {
		return fmt.Errorf("read interactive-conflicts: %w", err)
	}
	options.FollowMove = func(missing, previous string) bool {
		if !interactive {
			return false
		}
		fmt.Fprintf(cmd.stderr, "Tree conflict on '%s':\nApplying incoming changes to '%s'.\n", missing, previous)
		return true
	}
	return nil
}

func classifyMergeSources(args []string, ranges []svn.RevisionRange) (bool, error) {
	if len(args) == 3 && len(ranges) > 0 {
		return false, svn.NewError(svn.ErrCLArgParsingError, "Too many arguments given")
	}
	if len(args) < 2 {
		return false, nil
	}
	_, peg, err := client.SplitPegTarget(args[1])
	if err != nil {
		return false, fmt.Errorf("parse merge source %s: %w", args[1], err)
	}
	two := len(args) == 3 || isURL(args[1]) || peg.Kind != svn.RevisionUnspecified
	if err = validateTwoSourceMerge(args, ranges, two); err != nil {
		return false, err
	}
	if !two || len(args) == 3 {
		if err = checkExplicitMergeTarget(args); err != nil {
			return false, err
		}
	}
	return two, nil
}

func validateTwoSourceMerge(args []string, ranges []svn.RevisionRange, two bool) error {
	if !two {
		return nil
	}
	if isURL(args[0]) != isURL(args[1]) {
		return svn.NewError(svn.ErrCLArgParsingError, "Merge sources must both be either paths or URLs")
	}
	if len(ranges) > 0 {
		return svn.NewError(svn.ErrCLArgParsingError, "Cannot specify a revision range with two URLs")
	}
	if isURL(args[0]) {
		return nil
	}
	return validateLocalMergeSources(args[:2])
}

func validateLocalMergeSources(sources []string) error {
	for _, arg := range sources {
		src, r, err := client.SplitPegTarget(arg)
		if err != nil {
			return fmt.Errorf("parse merge source %s: %w", arg, err)
		}
		switch r.Kind {
		case svn.RevisionHead, svn.RevisionNumber, svn.RevisionDate:
		case svn.RevisionUnspecified, svn.RevisionCommitted, svn.RevisionPrevious, svn.RevisionBase, svn.RevisionWorking:
			return svn.NewError(svn.ErrClientBadRevision, fmt.Sprintf("Invalid merge source '%s'; a working copy path can only be used with a repository revision (a number, a date, or head)", src))
		}
	}
	return nil
}

func checkExplicitMergeTarget(args []string) error {
	last := len(args) - 1
	if args[last] == "" {
		args[last] = "."
	}
	p := args[last]
	if _, err := os.Lstat(p); errors.Is(err, os.ErrNotExist) {
		abs, _ := filepath.Abs(p)
		return svn.NewError(svn.ErrWCPathNotFound, fmt.Sprintf("The node '%s' was not found.", abs))
	}
	return nil
}

func (cmd *command) resolveMergeTarget(ctx context.Context, args []string, two bool) (string, error) {
	if (two && len(args) == 3) || (!two && len(args) == 2) {
		return args[len(args)-1], nil
	}
	// svn/merge-cmd.c:425-477: matching file basenames can imply the target.
	candidate, err := cmd.mergeTargetCandidate(ctx, args[0])
	if err != nil {
		return "", err
	}
	if two {
		other, otherErr := mergeSourceBasename(args[1])
		if otherErr != nil {
			return "", otherErr
		}
		if other != candidate {
			candidate = "."
		}
	}
	if stat, statErr := os.Stat(candidate); statErr == nil && stat.Mode().IsRegular() {
		return candidate, nil
	}
	return ".", nil
}

func (cmd *command) mergeTargetCandidate(ctx context.Context, raw string) (string, error) {
	candidate, _, err := client.SplitPegTarget(raw)
	if err != nil {
		return "", fmt.Errorf("parse merge target candidate: %w", err)
	}
	if !isURL(candidate) {
		return candidate, nil
	}
	base, err := url.PathUnescape(path.Base(candidate))
	if err != nil {
		return "", fmt.Errorf("unescape merge source: %w", err)
	}
	if !filepath.IsLocal(base) || filepath.Base(base) != base {
		return "", svn.ErrRAIllegalURL
	}
	if info, infoErr := cmd.client.WorkingInfo(ctx, "."); infoErr == nil && path.Base(info.URL) == base {
		return ".", nil
	}
	return base, nil
}

func mergeSourceBasename(raw string) (string, error) {
	other, _, err := client.SplitPegTarget(raw)
	if err != nil {
		return "", fmt.Errorf("parse second merge source: %w", err)
	}
	if !isURL(other) {
		return other, nil
	}
	unescaped, err := url.PathUnescape(path.Base(other))
	if err != nil {
		return "", fmt.Errorf("unescape second merge source: %w", err)
	}
	return unescaped, nil
}

func (cmd *command) dispatchMerge(ctx context.Context, mf mergeFlags, two bool, target string, options client.MergeOptions) error {
	if two {
		if err := cmd.client.MergeTwoSources(ctx, client.DiffTarget{Target: mf.args[0]}, client.DiffTarget{Target: mf.args[1]}, target, options); err != nil {
			return fmt.Errorf("merge: %w", err)
		}
		return nil
	}
	if mf.reintegrate {
		if err := cmd.client.Reintegrate(ctx, mf.args[0], target, options); err != nil {
			return fmt.Errorf("reintegrate: %w", err)
		}
		return nil
	}
	if err := cmd.client.Merge(ctx, mf.args[0], target, options); err != nil {
		return fmt.Errorf("merge: %w", err)
	}
	return nil
}

func (cmd *command) changelist(ctx context.Context, args []string) error {
	flags := newFlagSet("changelist", cmd.stderr)
	depth := depthFlag(flags, svn.DepthEmpty)
	var filters stringListFlag
	flags.Var(&filters, "changelist", "restrict to changelist")
	remove := flags.Bool("remove", false, "remove changelist")
	if err := flags.Parse(args); err != nil {
		return fmt.Errorf("parse changelist flags: %w", err)
	}
	minimum := 2
	if *remove {
		minimum = 1
	}
	if flags.NArg() < minimum {
		return svn.ErrCLInsufficientArgs
	}
	name, targets := "", flags.Args()
	if !*remove {
		name, targets = flags.Arg(0), flags.Args()[1:]
	}
	missing := false
	for _, target := range targets {
		if err := ctx.Err(); err != nil {
			return err
		}
		notFound, err := cmd.applyChangelistTarget(ctx, target, name, *depth, filters)
		if err != nil {
			return err
		}
		missing = missing || notFound
	}
	if missing {
		return svn.Wrap(svn.ErrIllegalTarget, "Could not set changelists on all targets because some targets don't exist", svn.ErrIllegalTarget)
	}
	return nil
}

func (cmd *command) applyChangelistTarget(ctx context.Context, target, name string, depth svn.Depth, filters []string) (bool, error) {
	err := cmd.client.WalkTargets(ctx, target, svn.Revision{}, depth, func(p string) error {
		if match, matchErr := cmd.matchesChangelist(ctx, p, filters); !match {
			return matchErr
		}
		return cmd.client.SetChangelist(ctx, p, name)
	})
	if errors.Is(err, svn.ErrWCPathNotFound) {
		p, _ := filepath.Abs(target)
		fmt.Fprintf(cmd.stderr, "%s: warning: W155010: The node '%s' was not found.\n", diagnosticName(), p)
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("changelist %s: %w", target, err)
	}
	return false, nil
}

func parseChangeRanges(values []string) ([]svn.RevisionRange, error) {
	var ranges []svn.RevisionRange
	for _, value := range values {
		items := strings.FieldsFunc(value, isChangeSeparator)
		if len(items) == 0 {
			return nil, changeSyntaxError(value)
		}
		for _, item := range items {
			r, err := parseChangeItem(item)
			if err != nil {
				return nil, err
			}
			ranges = append(ranges, r)
		}
	}
	return ranges, nil
}

func isChangeSeparator(r rune) bool { return r == ',' || unicode.IsSpace(r) }

func changeSyntaxError(argument string) error {
	return svn.NewError(svn.ErrCLArgParsingError, fmt.Sprintf("Syntax error in change argument '%s'", argument))
}

func parseChangeItem(argument string) (svn.RevisionRange, error) {
	item := strings.TrimLeft(argument, "r")
	reverse := strings.HasPrefix(item, "-")
	first, last, span := strings.Cut(strings.TrimPrefix(item, "-"), "-")
	a, err := strconv.ParseInt(strings.TrimLeft(first, "r"), 10, 64)
	if err != nil || a <= 0 || reverse && span {
		return svn.RevisionRange{}, changeSyntaxError(argument)
	}
	b := a
	if span {
		b, err = strconv.ParseInt(strings.TrimLeft(last, "r"), 10, 64)
		if err != nil || b <= 0 {
			return svn.RevisionRange{}, changeSyntaxError(argument)
		}
	}
	if reverse || a > b {
		b--
	} else {
		a--
	}
	return svn.RevisionRange{
		Start: svn.Revision{Kind: svn.RevisionNumber, Number: svn.Revnum(a)},
		End:   svn.Revision{Kind: svn.RevisionNumber, Number: svn.Revnum(b)},
	}, nil
}

// conflict-callbacks.c: edit accepts the result, launch leaves exit 1 unresolved.
func (cmd *command) externalConflict(ctx context.Context, p, mode string, count notify.Func) error {
	c, err := cmd.client.DescribeConflict(ctx, p)
	if err != nil {
		return fmt.Errorf("describe conflict %s: %w", p, err)
	}
	if c == nil || !c.Text || c.Property || c.Tree {
		return nil
	}
	parts, args, skip, err := cmd.externalConflictTool(c, mode)
	if err != nil || skip {
		return err
	}
	process := exec.CommandContext(ctx, parts[0], append(parts[1:], args...)...) //nolint:gosec // user-configured SVN_EDITOR / SVN_MERGE
	if mode == "edit" {
		process.Dir = filepath.Dir(c.Path)
	}
	process.Stdin, process.Stdout, process.Stderr = cmd.stdin, cmd.stdout, cmd.stderr
	if runErr := process.Run(); runErr != nil {
		unresolved, handleErr := cmd.handleExternalConflictError(ctx, mode, process.Args, runErr)
		if handleErr != nil || unresolved {
			return handleErr
		}
	}
	if err = cmd.client.Resolve(ctx, p); err != nil {
		return fmt.Errorf("resolve %s: %w", p, err)
	}
	resolved := notify.Notify{Action: notify.ActionResolvedText, Path: p}
	cmd.notify(resolved)
	count(resolved)
	return nil
}

func (cmd *command) externalConflictTool(c *client.ConflictDescription, mode string) ([]string, []string, bool, error) {
	tool := firstNonempty(cmd.global.editor, os.Getenv("SVN_EDITOR"), os.Getenv("VISUAL"), os.Getenv("EDITOR"))
	args := []string{filepath.Base(c.Path)}
	if mode == "launch" {
		if c.BasePath == "" || c.TheirsPath == "" || c.MinePath == "" {
			return nil, nil, true, nil
		}
		tool = os.Getenv("SVN_MERGE")
		args = []string{c.BasePath, c.TheirsPath, c.MinePath, c.Path, c.Path}
	}
	parts, err := cmdsplit.Split(tool)
	if err != nil {
		return nil, nil, false, svn.Wrap(svn.ErrExternalProgram, err.Error(), err)
	}
	if len(parts) == 0 {
		return nil, nil, false, svn.NewError(svn.ErrExternalProgram, "No external conflict tool configured")
	}
	return parts, args, false, nil
}

func (cmd *command) handleExternalConflictError(ctx context.Context, mode string, args []string, err error) (bool, error) {
	if ctx.Err() != nil {
		return false, fmt.Errorf("conflict tool canceled: %w", ctx.Err())
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() < 0 {
		return false, svn.Wrap(svn.ErrExternalProgram, err.Error(), err)
	}
	if mode == "launch" {
		if exit.ExitCode() == 1 {
			return true, nil
		}
		return false, svn.Wrap(svn.ErrExternalProgram, err.Error(), err)
	}
	fmt.Fprintf(cmd.stderr, "system('%s') returned %d\n", strings.Join(args, " "), exit.ExitCode()<<8)
	return false, nil
}
