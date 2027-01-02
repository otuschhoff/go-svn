package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/svnio"
	svnprops "github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	maxRevpropInputBytes = 16 << 20
	dumpOutputFileMode   = 0o600
	defaultCreateShard   = 1000
	maxSupportedSVNMinor = 15
)

type flagRequirement struct {
	set  bool
	name string
	cmds []string
}

func validateOptionsForSubcommand(sub string, o *cliOptions) error {
	rules := [...]flagRequirement{
		{o.quiet, "-q [--quiet]", []string{"pack", "verify", "rmtxns", "hotcopy", "dump", "load", "rmlocks"}},
		{o.revisionSet, "-r [--revision]", []string{"verify", "lstxns", "dump", "load", "setrevprop", "delrevprop"}},
		{o.txnSet, "-t [--transaction]", []string{"setrevprop", "delrevprop"}},
		{o.fileSet, "-F [--file]", []string{"dump", "load"}},
		{o.fsTypeSet, "--fs-type", []string{"create"}},
		{o.compatibleVerSet, "--compatible-version", []string{"create"}},
		{o.pre14, "--pre-1.4-compatible", []string{"create"}},
		{o.pre15, "--pre-1.5-compatible", []string{"create"}},
		{o.pre16, "--pre-1.6-compatible", []string{"create"}},
		{o.metadataOnly, "--metadata-only", []string{"verify"}},
		{o.skipRepCache, "--skip-rep-cache", []string{"verify"}},
		{o.incremental, "--incremental", []string{"hotcopy", "dump"}},
		{o.deltas, "--deltas", []string{"dump"}},
		{o.ignoreUUID, "--ignore-uuid", []string{"load"}},
		{o.forceUUID, "--force-uuid", []string{"load"}},
		{o.ignoreDates, "--ignore-dates", []string{"load"}},
		{o.usePreCommitHook, "--use-pre-commit-hook", []string{"load"}},
		{o.usePostCommitHook, "--use-post-commit-hook", []string{"load"}},
		{o.usePreRevpropHook, "--use-pre-revprop-change-hook", []string{"setrevprop", "delrevprop"}},
		{o.usePostRevpropHook, "--use-post-revprop-change-hook", []string{"setrevprop", "delrevprop"}},
		{o.parentDirSet, "--parent-dir", []string{"load"}},
		{o.cacheFlagSet, "-M [--memory-cache-size]", []string{"pack", "verify", "dump", "load"}},
	}
	for _, rule := range rules {
		if rule.set && !slices.Contains(rule.cmds, sub) {
			return svn.NewError(svn.ErrCLArgParsingError, fmt.Sprintf("Subcommand '%s' doesn't accept option '%s'", sub, rule.name))
		}
	}
	if o.ignoreUUID && o.forceUUID {
		return svn.NewError(svn.ErrCLMutuallyExclusiveArgs, "--ignore-uuid and --force-uuid are mutually exclusive")
	}
	if o.revisionSet && o.txnSet {
		return svn.NewError(svn.ErrCLMutuallyExclusiveArgs, "--revision (-r) and --transaction (-t) are mutually exclusive")
	}
	return nil
}

func executeSubcommand(ctx context.Context, sub string, args []string, o *cliOptions, stdin io.Reader, stdout, stderr io.Writer) error {
	switch sub {
	case "create":
		return runCreate(ctx, args, o)
	case "pack":
		return runPack(ctx, args, o, stdout)
	case "verify":
		return runVerify(ctx, args, o, stdout)
	case "lstxns":
		return runListTxns(ctx, args, o, stdout)
	case "rmtxns":
		return runRemoveTxns(ctx, args, o, stdout)
	case "hotcopy":
		return runHotcopy(ctx, args, o)
	case "dump":
		return runDump(ctx, args, o, stdout, stderr)
	case "load":
		return runLoad(ctx, args, o, stdin, stdout)
	case "setuuid":
		return runSetUUID(ctx, args)
	case "lslocks":
		return runListLocks(ctx, args, stdout)
	case "rmlocks":
		return runRemoveLocks(ctx, args, o, stdout)
	case "setrevprop":
		return runSetRevprop(ctx, args, o, stdin)
	case "delrevprop":
		return runDelRevprop(ctx, args, o)
	case "info":
		return runInfo(ctx, args, stdout)
	default:
		return svn.NewError(svn.ErrCLArgParsingError, fmt.Sprintf("Unknown subcommand: '%s'", sub))
	}
}

func requireExactArgs(args []string, want int) error {
	if len(args) < want {
		return svn.NewError(svn.ErrCLInsufficientArgs, "Not enough arguments provided")
	}
	if len(args) > want {
		return svn.NewError(svn.ErrCLArgParsingError, "Too many arguments provided")
	}
	return nil
}

func parseAdminRevRange(raw string) (svn.Revnum, svn.Revnum, error) {
	rr, err := svn.ParseRevisionRange(raw)
	if err != nil {
		return 0, 0, svn.NewError(svn.ErrCLArgParsingError, fmt.Sprintf("Invalid revision specifier '%s'", raw))
	}
	start, ok := resolveAdminRevisionToken(rr.Start)
	if !ok {
		return 0, 0, svn.NewError(svn.ErrCLArgParsingError, fmt.Sprintf("Invalid revision specifier '%s'", raw))
	}
	end, ok := resolveAdminRevisionToken(rr.End)
	if !ok {
		return 0, 0, svn.NewError(svn.ErrCLArgParsingError, fmt.Sprintf("Invalid revision specifier '%s'", raw))
	}
	return start, end, nil
}

func resolveAdminRevisionToken(r svn.Revision) (svn.Revnum, bool) {
	switch r.Kind { //nolint:exhaustive // only numeric and HEAD revisions are valid on local repository admin commands
	case svn.RevisionHead:
		return svn.InvalidRevnum, true
	case svn.RevisionNumber:
		return r.Number, r.Number >= 0
	default:
		return 0, false
	}
}

func parseSingleAdminRev(raw string, youngest svn.Revnum) (svn.Revnum, error) {
	if strings.Contains(raw, ":") {
		return 0, svn.NewError(svn.ErrCLArgParsingError, fmt.Sprintf("Only a single revision is supported, got '%s'", raw))
	}
	start, _, err := parseAdminRevRange(raw)
	if err != nil {
		return 0, err
	}
	if start == svn.InvalidRevnum {
		return youngest, nil
	}
	if start > youngest {
		return 0, svn.NewError(svn.ErrFSNoSuchRevision, fmt.Sprintf("No such revision %d", start))
	}
	return start, nil
}

func resolveAdminBounds(start, end, youngest svn.Revnum) (svn.Revnum, svn.Revnum, error) {
	if start == svn.InvalidRevnum {
		start = youngest
	}
	if end == svn.InvalidRevnum {
		end = youngest
	}
	if start > youngest || end > youngest {
		return 0, 0, svn.NewError(svn.ErrCLArgParsingError, fmt.Sprintf("Revisions must not be greater than the youngest revision (%d)", youngest))
	}
	if start > end {
		return 0, 0, svn.NewError(svn.ErrCLArgParsingError, fmt.Sprintf("First revision cannot be higher than second (%d > %d)", start, end))
	}
	return start, end, nil
}

func resolveCompatibleFormat(o *cliOptions) (repos.CreateOptions, error) {
	format := 8
	if o.compatibleVerSet {
		parsedFmt, err := parseCompatibleVersionString(o.compatibleVer)
		if err != nil {
			return repos.CreateOptions{}, err
		}
		format = min(format, parsedFmt)
	}
	if o.pre16 {
		format = min(format, 3)
	}
	if o.pre15 {
		format = min(format, 2)
	}
	if o.pre14 {
		format = min(format, 1)
	}
	shard := int64(defaultCreateShard)
	if format < 3 {
		shard = 0
	}
	return repos.CreateOptions{Format: format, ShardSize: shard}, nil
}

func parseCompatibleVersionString(ver string) (int, error) {
	parts := strings.Split(strings.TrimSpace(ver), ".")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, svn.NewError(svn.ErrCLArgParsingError, fmt.Sprintf("Invalid version number '%s'", ver))
	}
	major, err := strconv.Atoi(parts[0])
	if err != nil || major != 1 {
		return 0, svn.NewError(svn.ErrCLArgParsingError, fmt.Sprintf("Unsupported compatible version '%s'", ver))
	}
	minorPart, _, _ := strings.Cut(parts[1], "-")
	minor, err := strconv.Atoi(minorPart)
	if err != nil || minor < 0 || minor > maxSupportedSVNMinor {
		return 0, svn.NewError(svn.ErrCLArgParsingError, fmt.Sprintf("Unsupported compatible version '%s'", ver))
	}
	if len(parts) == 3 {
		patchPart, _, _ := strings.Cut(parts[2], "-")
		if _, pErr := strconv.Atoi(patchPart); pErr != nil {
			return 0, svn.NewError(svn.ErrCLArgParsingError, fmt.Sprintf("Invalid version number '%s'", ver))
		}
	}
	switch {
	case minor <= 3:
		return 1, nil
	case minor == 4:
		return 2, nil
	case minor == 5:
		return 3, nil
	case minor == 6 || minor == 7:
		return 4, nil
	case minor == 8:
		return 6, nil
	case minor == 9:
		return 7, nil
	default:
		return 8, nil
	}
}

func runCreate(ctx context.Context, args []string, o *cliOptions) error {
	if err := requireExactArgs(args, 1); err != nil {
		return err
	}
	if o.fsTypeSet && o.fsType != "fsfs" {
		return svn.NewError(svn.ErrFSUnknownFSType, fmt.Sprintf("Unknown or unsupported fs-type '%s' (only 'fsfs' is supported)", o.fsType))
	}
	createOpts, err := resolveCompatibleFormat(o)
	if err != nil {
		return err
	}
	repo, err := repos.Create(ctx, args[0], createOpts)
	if err != nil {
		return err
	}
	return repo.Close()
}

func openAdminRepo(ctx context.Context, path string, o *cliOptions) (*repos.Repository, error) {
	if o != nil && o.cacheFlagSet && o.buildCache != nil {
		return repos.OpenWithCache(ctx, path, o.buildCache())
	}
	return repos.Open(ctx, path)
}

func runPack(ctx context.Context, args []string, o *cliOptions, stdout io.Writer) error {
	if err := requireExactArgs(args, 1); err != nil {
		return err
	}
	repo, err := openAdminRepo(ctx, args[0], o)
	if err != nil {
		return err
	}
	defer func() { _ = repo.Close() }()

	var notify fs.PackNotifyFunc
	if !o.quiet {
		inRevShard := false
		notify = func(shard int64, action fs.PackAction) error {
			switch action {
			case fs.PackActionStart:
				inRevShard = true
				fmt.Fprintf(stdout, "Packing revisions in shard %d...", shard)
			case fs.PackActionEnd:
				inRevShard = false
				fmt.Fprintln(stdout, "done.")
			case fs.PackActionStartRevprop:
				if !inRevShard {
					fmt.Fprintf(stdout, "Packing revprops in shard %d...", shard)
				}
			case fs.PackActionEndRevprop:
				if !inRevShard {
					fmt.Fprintln(stdout, "done.")
				}
			}
			return nil
		}
	}
	return repo.Pack(ctx, notify)
}

func runVerify(ctx context.Context, args []string, o *cliOptions, stdout io.Writer) error {
	if err := requireExactArgs(args, 1); err != nil {
		return err
	}
	repo, err := openAdminRepo(ctx, args[0], o)
	if err != nil {
		return err
	}
	defer func() { _ = repo.Close() }()

	youngest, err := repo.Youngest(ctx)
	if err != nil {
		return err
	}
	start, end := svn.Revnum(0), youngest
	if o.revisionSet {
		rawStart, rawEnd, pErr := parseAdminRevRange(o.revision)
		if pErr != nil {
			return pErr
		}
		start, end, err = resolveAdminBounds(rawStart, rawEnd, youngest)
		if err != nil {
			return err
		}
	}
	var notify func(svn.Revnum) error
	if !o.quiet && !o.metadataOnly {
		notify = func(rev svn.Revnum) error {
			fmt.Fprintf(stdout, "* Verified revision %d.\n", rev)
			return nil
		}
	}
	if err = repo.Verify(ctx, start, end, repos.VerifyOptions{
		MetadataOnly: o.metadataOnly,
		SkipRepCache: o.skipRepCache,
		Notify:       notify,
	}); err != nil {
		return err
	}
	if !o.quiet && o.metadataOnly {
		fmt.Fprintf(stdout, "* Verified metadata for revisions %d to %d.\n", start, end)
	}
	return nil
}

func runListTxns(ctx context.Context, args []string, o *cliOptions, stdout io.Writer) error {
	if err := requireExactArgs(args, 1); err != nil {
		return err
	}
	repo, err := repos.Open(ctx, args[0])
	if err != nil {
		return err
	}
	defer func() { _ = repo.Close() }()

	maxBase := svn.InvalidRevnum
	if o.revisionSet {
		youngest, yErr := repo.Youngest(ctx)
		if yErr != nil {
			return yErr
		}
		maxBase, err = parseSingleAdminRev(o.revision, youngest)
		if err != nil {
			return err
		}
	}
	names, err := repo.ListTransactions(ctx)
	if err != nil {
		return err
	}
	for _, name := range names {
		if err = ctx.Err(); err != nil {
			return err
		}
		if maxBase.IsValid() {
			keep, filterErr := txnMatchesMaxBase(ctx, repo, name, maxBase)
			if filterErr != nil {
				return filterErr
			}
			if !keep {
				continue
			}
		}
		fmt.Fprintln(stdout, name)
	}
	return nil
}

func txnMatchesMaxBase(ctx context.Context, repo *repos.Repository, name string, maxBase svn.Revnum) (bool, error) {
	txn, err := repo.OpenTxn(ctx, name)
	if err == nil {
		return txn.BaseRevision() <= maxBase, nil
	}
	// Incomplete/crashed modern FSFS transactions encode "<base>-<seq>" in their
	// directory name even when internal transaction metadata was never finished.
	if baseStr, _, hasDash := strings.Cut(name, "-"); hasDash {
		if baseNum, pErr := strconv.ParseInt(baseStr, 10, 64); pErr == nil && baseNum >= 0 {
			return svn.Revnum(baseNum) <= maxBase, nil
		}
	}
	return false, err
}

func runRemoveTxns(ctx context.Context, args []string, o *cliOptions, stdout io.Writer) error {
	if len(args) < 1 {
		return svn.NewError(svn.ErrCLInsufficientArgs, "Not enough arguments provided")
	}
	repo, err := repos.Open(ctx, args[0])
	if err != nil {
		return err
	}
	defer func() { _ = repo.Close() }()

	for _, txnName := range args[1:] {
		if err = repo.PurgeTransactions(ctx, []string{txnName}); err != nil {
			return err
		}
		if !o.quiet {
			fmt.Fprintf(stdout, "Transaction '%s' removed.\n", txnName)
		}
	}
	return nil
}

func runHotcopy(ctx context.Context, args []string, o *cliOptions) error {
	if err := requireExactArgs(args, 2); err != nil {
		return err
	}
	return repos.Hotcopy(ctx, args[0], args[1], repos.HotcopyOptions{Incremental: o.incremental})
}

func runDump(ctx context.Context, args []string, o *cliOptions, stdout, stderr io.Writer) error {
	if err := requireExactArgs(args, 1); err != nil {
		return err
	}
	repo, err := openAdminRepo(ctx, args[0], o)
	if err != nil {
		return err
	}
	defer func() { _ = repo.Close() }()

	youngest, err := repo.Youngest(ctx)
	if err != nil {
		return err
	}
	start, end := svn.Revnum(0), youngest
	if o.revisionSet {
		rawStart, rawEnd, pErr := parseAdminRevRange(o.revision)
		if pErr != nil {
			return pErr
		}
		start, end, err = resolveAdminBounds(rawStart, rawEnd, youngest)
		if err != nil {
			return err
		}
	}

	dst := stdout
	var outFile *os.File
	if o.fileSet {
		outFile, err = os.OpenFile(o.file, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, dumpOutputFileMode)
		if err != nil {
			return fmt.Errorf("open dump output file %q: %w", o.file, err)
		}
		dst = outFile
	}

	var notify func(svn.Revnum) error
	if !o.quiet {
		notify = func(rev svn.Revnum) error {
			_, wErr := fmt.Fprintf(stderr, "* Dumped revision %d.\n", rev)
			return wErr
		}
	}
	dumpErr := repo.Dump(ctx, dst, repos.DumpOptions{
		StartRevision: start,
		EndRevision:   end,
		ExplicitRange: true,
		Incremental:   o.incremental,
		UseDeltas:     o.deltas,
		Notify:        notify,
	})
	if outFile != nil {
		syncErr := outFile.Sync()
		closeErr := outFile.Close()
		if dumpErr == nil && syncErr != nil {
			dumpErr = fmt.Errorf("sync dump output file %q: %w", o.file, syncErr)
		}
		if dumpErr == nil && closeErr != nil {
			dumpErr = fmt.Errorf("close dump output file %q: %w", o.file, closeErr)
		}
	}
	return dumpErr
}

func runLoad(ctx context.Context, args []string, o *cliOptions, stdin io.Reader, stdout io.Writer) error {
	if err := requireExactArgs(args, 1); err != nil {
		return err
	}
	repo, err := openAdminRepo(ctx, args[0], o)
	if err != nil {
		return err
	}
	defer func() { _ = repo.Close() }()

	uuidAct := repos.UUIDDefault
	if o.ignoreUUID {
		uuidAct = repos.UUIDIgnore
	} else if o.forceUUID {
		uuidAct = repos.UUIDForce
	}

	var start, end svn.Revnum
	if o.revisionSet {
		start, end, err = parseAdminRevRange(o.revision)
		if err != nil {
			return err
		}
		if start == svn.InvalidRevnum {
			return svn.NewError(svn.ErrCLArgParsingError, "Non-numeric revision specified")
		}
		if end != svn.InvalidRevnum && start > end {
			return svn.NewError(svn.ErrCLArgParsingError, fmt.Sprintf("First revision cannot be higher than second (%d > %d)", start, end))
		}
	}

	src := stdin
	if src == nil {
		src = strings.NewReader("")
	}
	if o.fileSet {
		inFile, openErr := os.Open(o.file)
		if openErr != nil {
			return fmt.Errorf("open dump input file %q: %w", o.file, openErr)
		}
		defer func() { _ = inFile.Close() }()
		src = inFile
	}

	var notify func(svn.Revnum, svn.Revnum) error
	if !o.quiet {
		notify = func(orig, committed svn.Revnum) error {
			_, wErr := fmt.Fprintf(stdout, "<<< Started new transaction, based on original revision %d\n\n------- Committed revision %d >>>\n\n", orig, committed)
			return wErr
		}
	}
	return repo.Load(ctx, src, repos.LoadOptions{
		ParentDir:         o.parentDir,
		UUID:              uuidAct,
		StartRevision:     start,
		EndRevision:       end,
		ExplicitRange:     o.revisionSet,
		IgnoreDates:       o.ignoreDates,
		UsePreCommitHook:  o.usePreCommitHook,
		UsePostCommitHook: o.usePostCommitHook,
		Notify:            notify,
	})
}

func runSetUUID(ctx context.Context, args []string) error {
	if len(args) < 1 {
		return svn.NewError(svn.ErrCLInsufficientArgs, "Not enough arguments provided")
	}
	if len(args) > 2 {
		return svn.NewError(svn.ErrCLArgParsingError, "Too many arguments provided")
	}
	repo, err := repos.Open(ctx, args[0])
	if err != nil {
		return err
	}
	defer func() { _ = repo.Close() }()

	newUUID := ""
	if len(args) == 2 {
		newUUID = args[1]
	}
	return repo.SetUUID(ctx, newUUID)
}

func runListLocks(ctx context.Context, args []string, stdout io.Writer) error {
	if len(args) < 1 {
		return svn.NewError(svn.ErrCLInsufficientArgs, "Not enough arguments provided")
	}
	if len(args) > 2 {
		return svn.NewError(svn.ErrCLArgParsingError, "Too many arguments provided")
	}
	repo, err := repos.Open(ctx, args[0])
	if err != nil {
		return err
	}
	defer func() { _ = repo.Close() }()

	filterPath := "/"
	if len(args) == 2 && args[1] != "" {
		filterPath = args[1]
	}
	locks, err := repo.GetLocks(ctx, filterPath, svn.DepthInfinity)
	if err != nil {
		return err
	}
	paths := make([]string, 0, len(locks))
	for p := range locks {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	for _, p := range paths {
		writeLockDescription(stdout, locks[p])
	}
	return nil
}

func writeLockDescription(stdout io.Writer, lk *svn.Lock) {
	if lk == nil {
		return
	}
	created := ""
	if !lk.CreationDate.IsZero() {
		created = lk.CreationDate.Local().Format(lockDateLayout)
	}
	expires := ""
	if !lk.ExpirationDate.IsZero() {
		expires = lk.ExpirationDate.Local().Format(lockDateLayout)
	}
	fmt.Fprintf(stdout, "Path: %s\nUUID Token: %s\nOwner: %s\nCreated: %s\nExpires: %s\n",
		lk.Path, lk.Token, lk.Owner, created, expires)
	if lk.Comment != "" {
		lines := strings.Count(lk.Comment, "\n") + 1
		unit := "lines"
		if lines == 1 {
			unit = "line"
		}
		fmt.Fprintf(stdout, "Comment (%d %s):\n%s\n", lines, unit, lk.Comment)
	}
	fmt.Fprintln(stdout)
}

func runRemoveLocks(ctx context.Context, args []string, o *cliOptions, stdout io.Writer) error {
	if len(args) < 1 {
		return svn.NewError(svn.ErrCLInsufficientArgs, "Not enough arguments provided")
	}
	if len(args) == 1 {
		return nil
	}
	repo, err := repos.Open(ctx, args[0])
	if err != nil {
		return err
	}
	defer func() { _ = repo.Close() }()

	targets := args[1:]
	removed, err := repo.RemoveLocks(ctx, targets)
	if err != nil {
		return err
	}
	if o.quiet {
		return nil
	}
	for i, raw := range targets {
		display := raw
		if !strings.HasPrefix(display, "/") {
			display = "/" + display
		}
		if removed[i] {
			fmt.Fprintf(stdout, "Removed lock on '%s'.\n", display)
		} else {
			fmt.Fprintf(stdout, "Path '%s' isn't locked.\n", display)
		}
	}
	return nil
}

func runSetRevprop(ctx context.Context, args []string, o *cliOptions, stdin io.Reader) error {
	if err := requireExactArgs(args, 3); err != nil {
		return err
	}
	if !o.revisionSet && !o.txnSet {
		return svn.NewError(svn.ErrCLArgParsingError, "Must specify revision (-r) or transaction (-t)")
	}
	propName := args[1]
	if !svnprops.ValidPropertyName(propName) {
		return svn.NewError(svn.ErrClientPropertyName, fmt.Sprintf("'%s' is not a valid Subversion property name", propName))
	}
	value, err := readBoundedAdminInput(stdin, args[2])
	if err != nil {
		return err
	}
	return applyRevOrTxnProp(ctx, args[0], propName, value, o)
}

func runDelRevprop(ctx context.Context, args []string, o *cliOptions) error {
	if err := requireExactArgs(args, 2); err != nil {
		return err
	}
	if !o.revisionSet && !o.txnSet {
		return svn.NewError(svn.ErrCLArgParsingError, "Must specify revision (-r) or transaction (-t)")
	}
	propName := args[1]
	if !svnprops.ValidPropertyName(propName) {
		return svn.NewError(svn.ErrClientPropertyName, fmt.Sprintf("'%s' is not a valid Subversion property name", propName))
	}
	return applyRevOrTxnProp(ctx, args[0], propName, nil, o)
}

func applyRevOrTxnProp(ctx context.Context, repoPath, propName string, value []byte, o *cliOptions) error {
	repo, err := repos.Open(ctx, repoPath)
	if err != nil {
		return err
	}
	defer func() { _ = repo.Close() }()

	if o.txnSet {
		return repo.ChangeTxnProp(ctx, o.txn, propName, value)
	}
	youngest, err := repo.Youngest(ctx)
	if err != nil {
		return err
	}
	rev, err := parseSingleAdminRev(o.revision, youngest)
	if err != nil {
		return err
	}
	view := repo.WithRevpropHooks(o.usePreRevpropHook, o.usePostRevpropHook)
	return view.ChangeRevisionProp(ctx, rev, propName, value, nil, true)
}

func readBoundedAdminInput(stdin io.Reader, path string) ([]byte, error) {
	if path == "-" {
		if stdin == nil {
			return []byte{}, nil
		}
		data, err := io.ReadAll(io.LimitReader(stdin, maxRevpropInputBytes+1))
		if err != nil {
			return nil, fmt.Errorf("read stdin: %w", err)
		}
		if len(data) > maxRevpropInputBytes {
			return nil, svn.NewError(svn.ErrIncorrectParams, fmt.Sprintf("property value from stdin exceeds %d bytes", maxRevpropInputBytes))
		}
		return data, nil
	}
	data, err := svnio.ReadFileLimit(path, maxRevpropInputBytes)
	if err != nil {
		return nil, err
	}
	if data == nil {
		return []byte{}, nil
	}
	return data, nil
}

func runInfo(ctx context.Context, args []string, stdout io.Writer) error {
	if err := requireExactArgs(args, 1); err != nil {
		return err
	}
	repo, err := repos.Open(ctx, args[0])
	if err != nil {
		return err
	}
	defer func() { _ = repo.Close() }()

	info, err := repo.Info(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Path: %s\n", info.Path)
	fmt.Fprintf(stdout, "UUID: %s\n", info.UUID)
	fmt.Fprintf(stdout, "Revisions: %d\n", info.Revisions)
	fmt.Fprintf(stdout, "Repository Format: %d\n", info.RepositoryFormat)
	fmt.Fprintf(stdout, "Compatible With Version: %s\n", info.CompatibleVersion)
	for _, capName := range info.Capabilities {
		fmt.Fprintf(stdout, "Repository Capability: %s\n", capName)
	}
	if info.FSType != "" {
		fmt.Fprintf(stdout, "Filesystem Type: %s\n", info.FSType)
	}
	if info.FSFormat > 0 {
		fmt.Fprintf(stdout, "Filesystem Format: %d\n", info.FSFormat)
		fmt.Fprintf(stdout, "FSFS Sharded: %s\n", yesNo(info.Sharded))
		if info.Sharded {
			fmt.Fprintf(stdout, "FSFS Shard Size: %d\n", info.ShardSize)
			fmt.Fprintf(stdout, "FSFS Shards Packed: %d/%d\n", info.ShardsPacked, info.ShardsTotal)
		}
		fmt.Fprintf(stdout, "FSFS Logical Addressing: %s\n", yesNo(info.LogicalAddressing))
	}
	if info.ConfigFile != "" {
		fmt.Fprintf(stdout, "Configuration File: %s\n", info.ConfigFile)
	}
	fmt.Fprintln(stdout)
	return nil
}

func yesNo(v bool) string {
	if v {
		return "yes"
	}
	return "no"
}
