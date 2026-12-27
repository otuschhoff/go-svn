package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/term"

	"github.com/otuschhoff/go-svn/client"
	"github.com/otuschhoff/go-svn/config"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
	"github.com/otuschhoff/go-svn/wc"
)

func (cmd *command) checkout(ctx context.Context, args []string) error {
	flags := newFlagSet("checkout", cmd.stderr)
	version := flags.String("compatible-version", "", "compatible client version")
	store := flags.String("store-pristine", "", "store pristine texts")
	revision := flags.String("revision", "", "revision")
	flags.StringVar(revision, "r", "", "revision")
	depthValue := flags.String("depth", "unknown", "checkout depth")
	ignoreExternals := flags.Bool("ignore-externals", false, "ignore externals")
	force := flags.Bool("force", false, "force obstructions")
	if err := flags.Parse(args); err != nil {
		return fmt.Errorf("parse checkout flags: %w", err)
	}
	targets, destinations, err := checkoutTargets(flags.Args())
	if err != nil {
		return err
	}
	operative, err := parseRevision(*revision)
	if err != nil {
		return err
	}
	depth := svn.DepthUnknown
	if *depthValue != "unknown" {
		depth, err = svn.ParseDepth(*depthValue)
	}
	if err != nil {
		return err
	}
	format, err := cmd.client.WorkingCopyFormat(*version)
	if err != nil {
		return err
	}
	setting, err := parseStorePristine(*store)
	if err != nil {
		return err
	}
	options := wc.UpdateOptions{Depth: depth, IgnoreExternals: *ignoreExternals, Force: *force, Format: format, StorePristine: setting}
	cmd.checkingOut = true
	defer func() { cmd.checkingOut = false }()
	for i, target := range targets {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !isURL(target) {
			return svn.NewError(svn.ErrBadURL, fmt.Sprintf("'%s' does not appear to be a URL", target))
		}
		rev, err := cmd.client.CheckoutAt(ctx, target, destinations[i], operative, options)
		if rev.IsValid() {
			fmt.Fprintf(cmd.stdout, "Checked out revision %d.\n", rev)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// checkoutTargets finds the directory for each URL. A last argument that is not a URL names
// the directory of a single URL, or the parent directory of several.
func checkoutTargets(args []string) ([]string, []string, error) {
	if len(args) == 0 {
		return nil, nil, svn.ErrCLInsufficientArgs
	}
	parent := ""
	if last := len(args) - 1; !isURL(args[last]) {
		if last == 0 {
			return nil, nil, svn.ErrCLArgParsingError
		}
		if last == 1 {
			return args[:1], args[1:], nil
		}
		args, parent = args[:last], args[last]
	}
	destinations := make([]string, len(args))
	for i, target := range args {
		source, _, err := client.SplitPegTarget(target)
		if err != nil {
			return nil, nil, err
		}
		destinations[i] = filepath.Join(parent, svnpath.URIBasename(source))
	}
	return args, destinations, nil
}

// parseStorePristine returns nil if the default of the repository or client applies.
func parseStorePristine(value string) (*bool, error) {
	switch strings.ToLower(value) {
	case "":
		return nil, nil
	case "yes", "true", "on", "1":
		return new(true), nil
	case "no", "false", "off", "0":
		return new(false), nil
	default:
		return nil, svn.NewError(svn.ErrCLArgParsingError, fmt.Sprintf("Unknown value '%s' for --store-pristine.\nSupported values: yes, no", value))
	}
}

// conflictCounts collects the notifications that the conflict summary reports.
type conflictCounts struct {
	texts, properties, trees, skipped int
	acceptedTexts, acceptedProps      int
	acceptedTrees                     int
	open                              []notify.Notify // conflicts raised and not yet resolved by the user
}

func (cmd *command) conflictSummary() (notify.Func, func()) {
	c := &conflictCounts{}
	return c.add, func() { cmd.printConflicts(c) }
}

// close counts the open conflicts that are resolved by now.
func (c *conflictCounts) close(resolved func(string) (bool, error)) error {
	var open []notify.Notify
	for _, n := range c.open {
		ok, err := resolved(n.Path)
		if err != nil {
			return err
		}
		if !ok {
			open = append(open, n)
			continue
		}
		n.Action = notify.ActionResolved
		c.add(n)
	}
	c.open = open
	return nil
}

func (c *conflictCounts) add(n notify.Notify) {
	if n.Action == notify.ActionTreeConflict || n.Action == notify.ActionUpdateUpdate && (n.ContentState == 'C' || n.PropertyState == 'C') {
		c.open = append(c.open, n)
	}
	switch n.Action { //nolint:exhaustive // the other actions do not affect the summary
	case notify.ActionResolved:
		if n.ContentState == 'C' {
			c.acceptedTexts++
		}
		if n.PropertyState == 'C' {
			c.acceptedProps++
		}
		if n.ContentState != 'C' && n.PropertyState != 'C' {
			c.acceptedTrees++
		}
	case notify.ActionResolvedTree:
		c.acceptedTrees++
	case notify.ActionResolvedText:
		c.acceptedTexts++
	case notify.ActionUpdateUpdate:
		if n.ContentState == 'C' {
			c.texts++
		}
		if n.PropertyState == 'C' {
			c.properties++
		}
	case notify.ActionTreeConflict:
		c.trees++
	case notify.ActionSkip:
		c.skipped++
	}
}

func (cmd *command) printConflicts(c *conflictCounts) {
	if c.texts+c.properties+c.trees+c.skipped == 0 {
		return
	}
	fmt.Fprintln(cmd.stdout, "Summary of conflicts:")
	cmd.printConflictCount("Text", c.texts, c.acceptedTexts)
	cmd.printConflictCount("Property", c.properties, c.acceptedProps)
	cmd.printConflictCount("Tree", c.trees, c.acceptedTrees)
	if c.skipped != 0 {
		fmt.Fprintf(cmd.stdout, "  Skipped paths: %d\n", c.skipped)
	}
}

func (cmd *command) printConflictCount(label string, total, resolved int) {
	if resolved > 0 {
		fmt.Fprintf(cmd.stdout, "  %s conflicts: %d remaining (and %d already resolved)\n", label, total-resolved, resolved)
	} else if total != 0 {
		fmt.Fprintf(cmd.stdout, "  %s conflicts: %d\n", label, total)
	}
}

func (cmd *command) update(ctx context.Context, args []string) error {
	flags := newFlagSet("update", cmd.stderr)
	diff3 := flags.String("diff3-cmd", "", "external merge executable")
	var changelists stringListFlag
	flags.Var(&changelists, "changelist", "restrict to changelist")
	revision := flags.String("revision", "", "revision")
	flags.StringVar(revision, "r", "", "revision")
	depthValue := flags.String("depth", "unknown", "update depth")
	setDepthValue := flags.String("set-depth", "", "sticky depth")
	ignoreExternals := flags.Bool("ignore-externals", false, "ignore externals")
	force := flags.Bool("force", false, "force obstructions")
	parents := flags.Bool("parents", false, "create parents")
	adopt := flags.Bool("adds-as-modification", false, "merge plain local additions with incoming additions")
	acceptValue := flags.String("accept", "postpone", "conflict choice")
	if err := flags.Parse(args); err != nil {
		return fmt.Errorf("parse update flags: %w", err)
	}
	targets := defaultTargets(flags.Args())
	rev, err := parseRevision(*revision)
	if err != nil {
		return err
	}
	accept, tool := *acceptValue, ""
	if accept == "edit" || accept == "launch" {
		if cmd.global.nonInteractive {
			return svn.NewError(svn.ErrCLArgParsingError, "Cannot use an external conflict tool in non-interactive mode")
		}
		accept, tool = "postpone", accept
	}
	options, err := updateOptions(*depthValue, *setDepthValue, accept)
	if err != nil {
		return err
	}
	options.IgnoreExternals, options.Force, options.Parents = *ignoreExternals, *force, *parents
	options.ExternalDiff3 = *diff3
	options.AddsAsModification = *adopt
	if len(changelists) > 0 {
		targets, err = cmd.changelistMembers(ctx, targets, changelists, options.Depth)
		if err != nil {
			return err
		}
	}
	return cmd.updateTargets(ctx, targets, rev, options, tool)
}

func (cmd *command) changelistMembers(ctx context.Context, targets, changelists []string, depth svn.Depth) ([]string, error) {
	var selected []string
	for _, target := range targets {
		_, err := cmd.client.Status(ctx, target, svn.Revision{}, wc.StatusOptions{Verbose: true, Depth: depth}, func(s *wc.Status) error {
			if slices.Contains(changelists, s.Changelist) {
				selected = append(selected, s.Path)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return selected, nil
}

// updateTargets updates each target. A nonempty tool, "edit" or "launch", handles text conflicts.
func (cmd *command) updateTargets(ctx context.Context, targets []string, rev svn.Revision, options wc.UpdateOptions, tool string) error {
	accept := options.Accept
	options.Accept = wc.ConflictPostpone
	conflicts := &conflictCounts{}
	var summary strings.Builder
	trees := make(map[string]bool)
	count := func(n notify.Notify) {
		if n.Action == notify.ActionTreeConflict {
			if trees[n.Path] {
				return // An update can report the conflict of a moved directory twice.
			}
			trees[n.Path] = true
		}
		conflicts.add(n)
	}
	missing := 0
	for _, target := range targets {
		if err := ctx.Err(); err != nil {
			return err
		}
		updated, found, err := cmd.updateTarget(ctx, target, rev, options, tool, count)
		if err != nil {
			return err
		}
		if !found {
			missing++
		}
		if len(targets) == 1 {
			continue
		}
		if !found {
			conflicts.add(notify.Notify{Action: notify.ActionSkip})
		} else if updated.IsValid() {
			fmt.Fprintf(&summary, "  Updated '%s' to r%d.\n", cmd.displayPath(target), updated)
		}
	}
	if err := cmd.acceptConflicts(ctx, conflicts, accept); err != nil {
		return err
	}
	defer cmd.printConflicts(conflicts)
	if missing == len(targets) {
		return svn.NewError(svn.ErrWCNotWorkingCopy, "None of the targets are working copies")
	}
	if summary.Len() > 0 {
		fmt.Fprintf(cmd.stdout, "Summary of updates:\n%s", summary.String())
	}
	return nil
}

// acceptConflicts resolves the conflicts that an update left.
func (cmd *command) acceptConflicts(ctx context.Context, conflicts *conflictCounts, accept wc.ConflictChoice) error {
	if accept == wc.ConflictPostpone || len(conflicts.open) == 0 {
		return nil
	}
	paths := make([]string, len(conflicts.open))
	for i, n := range conflicts.open {
		paths[i] = n.Path
	}
	slices.Sort(paths)
	if err := cmd.resolveAll(ctx, slices.Compact(paths), accept, svn.DepthEmpty, false); err != nil {
		return err
	}
	return conflicts.close(func(string) (bool, error) { return true, nil })
}

// updateTarget reports false for a target that is not a working copy.
func (cmd *command) updateTarget(ctx context.Context, target string, rev svn.Revision, options wc.UpdateOptions, tool string, count notify.Func) (svn.Revnum, bool, error) {
	started := options.SetDepth != nil && *options.SetDepth == svn.DepthExclude
	excluded := started
	cmd.updateChanged = false
	var conflicts []string
	options.Started = func() {
		if !started {
			fmt.Fprintf(cmd.stdout, "Updating '%s':\n", cmd.displayPath(target))
			started = true
		}
	}
	options.Notify = func(n notify.Notify) {
		if tool != "" && n.Action == notify.ActionUpdateUpdate && n.ContentState == 'C' {
			conflicts = append(conflicts, n.Path)
		}
		switch n.Action { //nolint:exhaustive // the other actions are part of the update
		case notify.ActionSkip:
		case notify.ActionCommitDeleted: // cropped before the update
			cmd.updateChanged = true
		default:
			options.Started()
		}
		count(n)
	}
	updated, err := cmd.client.UpdateAt(ctx, target, rev, options)
	if errors.Is(err, svn.ErrWCNotWorkingCopy) && (excluded || !started) {
		fmt.Fprintf(cmd.stdout, "Skipped '%s'\n", cmd.displayPath(target))
		return svn.InvalidRevnum, false, nil
	}
	if updated.IsValid() && (err == nil || errors.Is(err, svn.ErrCLErrorProcessingExternals)) {
		cmd.printUpdatedRevision(updated)
	}
	if err != nil || !updated.IsValid() {
		return updated, true, err
	}
	return updated, true, cmd.externalConflicts(ctx, conflicts, tool, count)
}

func (cmd *command) printUpdatedRevision(revision svn.Revnum) {
	if cmd.updateChanged {
		fmt.Fprintf(cmd.stdout, "Updated to revision %d.\n", revision)
	} else {
		fmt.Fprintf(cmd.stdout, "At revision %d.\n", revision)
	}
}

func (cmd *command) externalConflicts(ctx context.Context, paths []string, tool string, count notify.Func) error {
	for _, p := range paths {
		if err := cmd.externalConflict(ctx, p, tool, count); err != nil {
			return err
		}
	}
	return nil
}

func (cmd *command) switchWorkingCopy(ctx context.Context, args []string) error {
	flags := newFlagSet("switch", cmd.stderr)
	diff3 := flags.String("diff3-cmd", "", "external merge executable")
	ignore := flags.Bool("ignore-ancestry", false, "allow unrelated targets")
	relocate := flags.Bool("relocate", false, "relocate working copy")
	setDepth := flags.String("set-depth", "", "sticky depth")
	accept := flags.String("accept", "postpone", "conflict choice")
	revision := flags.String("revision", "", "revision")
	flags.StringVar(revision, "r", "", "revision")
	depthValue := flags.String("depth", "unknown", "update depth")
	ignoreExternals := flags.Bool("ignore-externals", false, "ignore externals")
	force := flags.Bool("force", false, "force obstructions")
	if err := flags.Parse(args); err != nil {
		return fmt.Errorf("parse switch flags: %w", err)
	}
	if *relocate {
		if *ignore || *force || *revision != "" || *setDepth != "" || *depthValue != "unknown" {
			return svn.ErrCLArgParsingError
		}
		return cmd.relocateTargets(ctx, flags.Args(), *ignoreExternals)
	}
	if flags.NArg() == 0 {
		return svn.ErrCLInsufficientArgs
	}
	if flags.NArg() > 2 {
		return svn.ErrCLArgParsingError
	}
	target := "."
	if flags.NArg() == 2 {
		target = flags.Arg(1)
	}
	rev, err := parseRevision(*revision)
	if err != nil {
		return err
	}
	options, err := updateOptions(*depthValue, *setDepth, *accept)
	if err != nil {
		return err
	}
	options.ExternalDiff3 = *diff3
	options.IgnoreAncestry, options.IgnoreExternals, options.Force = *ignore, *ignoreExternals, *force
	choice := options.Accept
	options.Accept = wc.ConflictPostpone
	conflicts := &conflictCounts{}
	options.Notify = conflicts.add
	updated, err := cmd.client.SwitchAt(ctx, target, flags.Arg(0), rev, options)
	if updated.IsValid() && (err == nil || errors.Is(err, svn.ErrCLErrorProcessingExternals)) {
		cmd.printUpdatedRevision(updated)
	}
	if err != nil {
		return err
	}
	if err = cmd.acceptConflicts(ctx, conflicts, choice); err != nil {
		return err
	}
	cmd.printConflicts(conflicts)
	return nil
}

func (cmd *command) commit(ctx context.Context, args []string) error {
	flags := newFlagSet("commit", cmd.stderr)
	revprops := commitProperties(flags)
	depthValue := flags.String("depth", "infinity", "commit depth")
	keepLocks := flags.Bool("no-unlock", false, "keep locks")
	keepChangelists := flags.Bool("keep-changelists", false, "retain changelists")
	includeExternals := flags.Bool("include-externals", false, "include externals")
	changelists := stringListFlag{}
	flags.Var(&changelists, "changelist", "operate only on changelist")
	if err := flags.Parse(args); err != nil {
		return fmt.Errorf("parse commit flags: %w", err)
	}
	var logMessage func() (string, error)
	var logValue string
	if cmd.global.messageFile != "" || cmd.global.messageSet {
		value, err := cmd.logMessage(ctx)
		if err != nil {
			return err
		}
		logValue = value
	} else {
		logMessage = func() (string, error) { return cmd.logMessage(ctx) }
	}
	depth, err := svn.ParseDepth(*depthValue)
	if err != nil {
		return err
	}
	targets := defaultTargets(flags.Args())
	cmd.shallowCopyDepth = depth
	cmd.commitBase = commitBase(targets)
	info, err := cmd.client.CommitTargets(ctx, targets, wc.CommitOptions{RevisionProperties: revprops(logValue), LogMessage: logMessage, Depth: depth, KeepLocks: *keepLocks, KeepChangelists: *keepChangelists, IncludeExternals: *includeExternals, Changelists: changelists})
	if errors.Is(err, svn.ErrClientNoVersionedParent) {
		return nil
	}
	if err != nil {
		if cmd.commitDeltas > 0 {
			fmt.Fprintf(cmd.stdout, "Transmitting file data %s\n", strings.Repeat(".", cmd.commitDeltas))
		}
		if code, _ := svn.ErrorCode(err); code == svn.ErrWCLocked {
			return svn.Wrap(code, "Commit failed (details follow):", err) // printed below the hint about cleanup
		}
		fmt.Fprintf(cmd.stderr, "%s: E%06d: Commit failed (details follow):\n", diagnosticName(), errorCode(err))
	}
	cmd.warnPostCommit(info)
	return err
}

// commitBase returns the directory that commit notifications are relative to, or an empty string.
func commitBase(targets []string) string {
	if len(targets) != 1 {
		return ""
	}
	cwd, err := os.Getwd()
	if err != nil {
		return ""
	}
	base, err := filepath.Abs(targets[0])
	if err != nil {
		return ""
	}
	if rel, err := filepath.Rel(base, cwd); err != nil || !filepath.IsLocal(rel) {
		return ""
	}
	return base
}

func (cmd *command) addOptions(auto, noAuto bool) (wc.AddOptions, error) {
	if auto && noAuto {
		return wc.AddOptions{}, svn.ErrCLArgParsingError
	}
	cfg := cmd.client.Callbacks.Config
	enabled, err := cfg.GetBool("miscellany", "enable-auto-props", false)
	if err != nil {
		return wc.AddOptions{}, err
	}
	opts := wc.AddOptions{NoAutoProps: noAuto, DetectMIMEType: true, GlobalIgnores: cfg.GetList("miscellany", "global-ignores", nil)}
	if _, ok := cfg.File("config").Lookup("miscellany", "global-ignores"); !ok {
		opts.GlobalIgnores = config.New().GetList("miscellany", "global-ignores", nil)
	}
	if auto || enabled {
		opts.ConfigAutoProps = cfg.File("config").Section("auto-props")
	}
	return opts, nil
}

func (cmd *command) add(ctx context.Context, args []string) error {
	flags := newFlagSet("add", cmd.stderr)
	force := flags.Bool("force", false, "force")
	parents := flags.Bool("parents", false, "create parents")
	noIgnore := flags.Bool("no-ignore", false, "disregard ignores")
	auto := flags.Bool("auto-props", false, "enable automatic properties")
	noAuto := flags.Bool("no-auto-props", false, "disable automatic properties")
	depthValue := flags.String("depth", "infinity", "operation depth")
	if err := flags.Parse(args); err != nil {
		return fmt.Errorf("parse add flags: %w", err)
	}
	if flags.NArg() == 0 {
		return svn.ErrCLInsufficientArgs
	}
	depth, err := svn.ParseDepth(*depthValue)
	if err != nil {
		return err
	}
	opts, err := cmd.addOptions(*auto, *noAuto)
	if err != nil {
		return err
	}
	opts.Depth, opts.Force, opts.Parents, opts.NoIgnore = depth, *force, *parents, *noIgnore
	var failure error
	for _, target := range flags.Args() {
		if err := cmd.client.Add(ctx, target, opts); err != nil {
			code, _ := svn.ErrorCode(err)
			switch code { //nolint:exhaustive // other errors stop the command
			case svn.ErrEntryExists:
				failure = svn.Wrap(svn.ErrIllegalTarget, "Could not add all targets because some targets are already versioned", svn.ErrIllegalTarget)
			case svn.ErrWCPathNotFound:
				failure = svn.Wrap(svn.ErrIllegalTarget, "Could not add all targets because some targets don't exist", svn.ErrIllegalTarget)
			default:
				return err
			}
			if !cmd.global.quiet {
				fmt.Fprintf(cmd.stderr, "%s: warning: W%06d: %s\n", diagnosticName(), int(code), errorText(err))
			}
		}
	}
	return failure
}

func (cmd *command) delete(ctx context.Context, args []string) error {
	flags := newFlagSet("delete", cmd.stderr)
	force := flags.Bool("force", false, "force")
	keepLocal := flags.Bool("keep-local", false, "keep local files")
	revprops := commitProperties(flags)
	if err := flags.Parse(args); err != nil {
		return fmt.Errorf("parse delete flags: %w", err)
	}
	if flags.NArg() == 0 {
		return svn.ErrCLInsufficientArgs
	}
	if allURLs(flags.Args()) {
		logMessage, err := cmd.logMessage(ctx)
		if err != nil {
			return err
		}
		return cmd.client.DeleteURLs(ctx, flags.Args(), revprops(logMessage), cmd.printCommitted)
	}
	// One target that cannot be deleted leaves all the others alone.
	for _, dryRun := range [...]bool{true, false} {
		for _, target := range flags.Args() {
			if err := ctx.Err(); err != nil {
				return err
			}
			err := cmd.client.Delete(ctx, target, wc.DeleteOptions{KeepLocal: *keepLocal, Force: *force, DryRun: dryRun})
			if errors.Is(err, svn.ErrUnversionedResource) {
				return svn.Wrap(svn.ErrUnversionedResource, "Use --force to override this restriction (local modifications may be lost)", err)
			}
			if errors.Is(err, svn.ErrClientModified) {
				return svn.Wrap(svn.ErrClientModified, "Use --force to override this restriction (local modifications may be lost)", err)
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func (cmd *command) copy(ctx context.Context, args []string) error {
	return cmd.copyOrMove(ctx, args, false)
}

func (cmd *command) move(ctx context.Context, args []string) error {
	return cmd.copyOrMove(ctx, args, true)
}

func (cmd *command) copyOrMove(ctx context.Context, args []string, move bool) error {
	name := "copy"
	if move {
		name = "move"
	}
	flags := newFlagSet(name, cmd.stderr)
	revisionValue := flags.String("revision", "", "copy revision")
	flags.StringVar(revisionValue, "r", "", "copy revision")
	revprops := commitProperties(flags)
	ignore := flags.Bool("ignore-externals", false, "skip external checkouts")
	pin := flags.Bool("pin-externals", false, "pin externals")
	parents := flags.Bool("parents", false, "create parents")
	mixed := flags.Bool("allow-mixed-revisions", false, "allow mixed revisions")
	if move {
		flags.Bool("force", false, "force")
	}
	if err := flags.Parse(args); err != nil {
		return fmt.Errorf("parse %s flags: %w", name, err)
	}
	if flags.NArg() < 2 {
		return svn.ErrCLInsufficientArgs
	}
	sources := flags.Args()[:flags.NArg()-1]
	dst := flags.Arg(flags.NArg() - 1)
	if !move { // svn takes the destination of a move literally.
		dst = strings.TrimSuffix(dst, "@")
	}
	rev, err := parseRevision(*revisionValue)
	if err != nil {
		return err
	}
	if move {
		sources, err = moveSources(sources, dst, rev)
		rev = svn.Revision{} // A move is always from HEAD or the working copy.
	} else {
		err = checkCopySources(sources, dst, false)
	}
	if err != nil {
		return err
	}
	if !isURL(dst) {
		return cmd.client.CopyToWCWithOptions(ctx, sources, dst, rev, *parents, move, client.CopyURLOptions{AllowMixedRevisions: *mixed, PinExternals: *pin, IgnoreExternals: *ignore})
	}
	msg, err := cmd.logMessage(ctx)
	if err != nil {
		return err
	}
	root, dest, _, err := cmd.client.ResolveCommitURL(ctx, dst)
	if err != nil {
		return err
	}
	cmd.copyToURL = !isURL(sources[0])
	defer func() { cmd.copyToURL = false }()
	commit, err := cmd.client.CopyToURL(ctx, root, sources, dest, rev, *parents, move, client.CopyURLOptions{RevisionProperties: revprops(msg), PinExternals: *pin})
	if err == nil {
		cmd.printCommitted(commit)
	}
	return err
}

// moveSources checks the arguments of a move and returns its sources in the form that the client expects.
func moveSources(sources []string, dst string, rev svn.Revision) ([]string, error) {
	if rev.Kind != svn.RevisionUnspecified && rev.Kind != svn.RevisionHead {
		return nil, svn.NewError(svn.ErrUnsupportedFeature, "Cannot specify revisions (except HEAD) with move operations")
	}
	names := make([]string, len(sources))
	for i, source := range sources {
		name, err := (targetRules{noPeg: true}).trimPeg(source)
		if err != nil {
			return nil, err
		}
		names[i] = name
	}
	if err := checkCopySources(names, dst, true); err != nil {
		return nil, err
	}
	for i := range names {
		names[i] += "@" // Any other @ belongs to the name.
	}
	return names, nil
}

func checkCopySources(sources []string, dst string, move bool) error {
	for _, src := range sources {
		if isURL(src) != isURL(sources[0]) || move && isURL(src) != isURL(dst) {
			return svn.ErrIllegalTarget
		}
	}
	if move && len(sources) == 1 && sources[0] == dst && isURL(dst) {
		return svn.NewError(svn.ErrUnsupportedFeature, fmt.Sprintf("Cannot move URL '%s' into itself", dst))
	}
	return nil
}

func (cmd *command) mkdir(ctx context.Context, args []string) error {
	flags := newFlagSet("mkdir", cmd.stderr)
	parents := flags.Bool("parents", false, "create parents")
	revprops := commitProperties(flags)
	if err := flags.Parse(args); err != nil {
		return fmt.Errorf("parse mkdir flags: %w", err)
	}
	if flags.NArg() == 0 {
		return svn.ErrCLInsufficientArgs
	}
	if allURLs(flags.Args()) {
		return cmd.mkdirURLs(ctx, flags.Args(), *parents, revprops)
	}
	for _, target := range flags.Args() {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := cmd.client.Mkdir(ctx, target, *parents); err != nil {
			return mkdirHint(err, *parents)
		}
	}
	return nil
}

func (cmd *command) mkdirURLs(ctx context.Context, targets []string, parents bool, revprops func(string) svn.Props) error {
	logMessage, err := cmd.logMessage(ctx)
	if err != nil {
		return err
	}
	root, paths, _, err := cmd.repositoryTargets(ctx, targets)
	if err != nil {
		return err
	}
	info, err := cmd.client.MkdirURL(ctx, root, paths, parents, revprops(logMessage))
	if err != nil {
		return mkdirHint(err, parents)
	}
	cmd.printCommitted(info)
	return nil
}

// mkdirHint adds the advice of svn/mkdir-cmd.c to an error.
func mkdirHint(err error, parents bool) error {
	code, _ := svn.ErrorCode(err)
	switch {
	case errors.Is(err, os.ErrExist):
		return svn.Wrap(code, "Try 'svn add' or 'svn add --non-recursive' instead?", err)
	case !parents && (errors.Is(err, os.ErrNotExist) || errors.Is(err, svn.ErrFSNotDirectory) || errors.Is(err, svn.ErrFSNotFound)):
		return svn.Wrap(code, "Try 'svn mkdir --parents' instead?", err)
	default:
		return err
	}
}

func (cmd *command) revert(ctx context.Context, args []string) error {
	flags := newFlagSet("revert", cmd.stderr)
	depthValue := flags.String("depth", "empty", "operation depth")
	var changelists stringListFlag
	flags.Var(&changelists, "changelist", "restrict to changelist")
	removeAdded := flags.Bool("remove-added", false, "remove added paths")
	if err := flags.Parse(args); err != nil {
		return fmt.Errorf("parse revert flags: %w", err)
	}
	if flags.NArg() == 0 {
		return svn.ErrCLInsufficientArgs
	}
	depth, err := svn.ParseDepth(*depthValue)
	if err != nil {
		return err
	}
	for _, target := range flags.Args() {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := cmd.client.Revert(ctx, target, wc.RevertOptions{Depth: depth, RemoveAdded: *removeAdded, Changelists: changelists, Skip: func(p string) { cmd.notify(notify.Notify{Action: notify.ActionSkip, Path: p, ContentState: 'W'}) }, Notify: func(p string) { fmt.Fprintf(cmd.stdout, "Reverted '%s'\n", cmd.displayPath(p)) }})
		if errors.Is(err, svn.ErrWCPathNotFound) || errors.Is(err, svn.ErrWCNotWorkingCopy) {
			fmt.Fprintf(cmd.stdout, "Skipped '%s'\n", cmd.displayPath(target))
			continue
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (cmd *command) resolve(ctx context.Context, args []string, deprecated bool) error {
	flags := newFlagSet("resolve", cmd.stderr)
	acceptValue := flags.String("accept", "", "conflict choice")
	depthValue := flags.String("depth", "empty", "operation depth")
	if err := flags.Parse(args); err != nil {
		return fmt.Errorf("parse resolve flags: %w", err)
	}
	if flags.NArg() == 0 && deprecated {
		return svn.ErrCLInsufficientArgs
	}
	targets := defaultTargets(flags.Args())
	depth, err := svn.ParseDepth(*depthValue)
	if err != nil {
		return err
	}
	if deprecated {
		return cmd.resolved(ctx, targets, depth)
	}
	if *acceptValue == "" {
		interactive, intErr := cmd.isInteractive()
		if intErr != nil {
			return intErr
		}
		if interactive {
			return cmd.resolveInteractive(ctx, targets, depth)
		}
		*acceptValue = "working"
	}
	return cmd.resolveAutomatic(ctx, targets, *acceptValue, depth, depth == svn.DepthEmpty)
}

// resolved marks conflicts as resolved. Unlike resolve, it only warns about targets that fail, like resolved-cmd.c.
func (cmd *command) resolved(ctx context.Context, targets []string, depth svn.Depth) error {
	if fn := cmd.client.Callbacks.Notify; fn != nil {
		defer func() { cmd.client.Callbacks.Notify = fn }()
		last := ""
		cmd.client.Callbacks.Notify = func(n notify.Notify) {
			switch n.Action { //nolint:exhaustive // the other actions are unchanged
			case notify.ActionResolved, notify.ActionResolvedText, notify.ActionResolvedTree:
				if n.Path == last {
					return // One line for a file with text and property conflicts.
				}
				n.Action, last = notify.ActionResolved, n.Path
			}
			fn(n)
		}
	}
	for _, target := range targets {
		err := cmd.client.ResolveConflicts(ctx, target, depth, func(context.Context, client.ConflictDescription) (wc.ConflictChoice, error) {
			return wc.ConflictWorking, nil
		})
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil {
			cmd.flushStdout()
			fmt.Fprintf(cmd.stderr, "%s: warning: W%06d: %s\n", diagnosticName(), errorCode(err), errorText(err))
		}
	}
	return nil
}

func (cmd *command) resolveAutomatic(ctx context.Context, targets []string, acceptValue string, depth svn.Depth, mustExist bool) error {
	switch acceptValue {
	case "postpone", "edit", "launch":
		return svn.NewError(svn.ErrCLArgParsingError, "invalid 'accept' ARG")
	}
	choice, err := parseAccept(acceptValue)
	if err != nil {
		return err
	}
	return cmd.resolveAll(ctx, targets, choice, depth, mustExist)
}

func (cmd *command) resolveAll(ctx context.Context, targets []string, choice wc.ConflictChoice, depth svn.Depth, mustExist bool) error {
	if choice == wc.ConflictMineConflict && cmd.client.Callbacks.Notify != nil {
		fn := cmd.client.Callbacks.Notify
		defer func() { cmd.client.Callbacks.Notify = fn }()
		cmd.client.Callbacks.Notify = func(n notify.Notify) {
			if n.Action == notify.ActionUpdateCompleted {
				fmt.Fprintf(cmd.stdout, "Updated to revision %d.\n", n.Revision)
				return
			}
			fn(n)
		}
	}
	failed := false
	for _, target := range targets {
		if err := ctx.Err(); err != nil {
			return err
		}
		targetFailed, err := cmd.resolveTarget(ctx, target, choice, depth, mustExist)
		if err != nil {
			return err
		}
		failed = failed || targetFailed
	}
	if failed {
		return svn.NewError(svn.ErrWCConflictResolverFailure, "Failure occurred resolving one or more conflicts")
	}
	return nil
}

func (cmd *command) resolveTarget(ctx context.Context, target string, choice wc.ConflictChoice, depth svn.Depth, mustExist bool) (bool, error) {
	if mustExist {
		if _, err := cmd.client.DescribeConflict(ctx, target); err != nil {
			return false, err
		}
	}
	failed := false
	seen := map[string]bool{}
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		descriptions, err := cmd.client.DescribeConflicts(ctx, target, depth)
		if err != nil {
			return false, err
		}
		found := false
		for _, d := range descriptions {
			if seen[d.Path] {
				continue
			}
			seen[d.Path], found = true, true
			ok, err := cmd.resolveOne(ctx, d.Path, choice)
			if err != nil {
				return false, err
			}
			failed = failed || !ok
		}
		// Only mine-conflict raises new conflicts, on children moved out of the directory.
		if !found || choice != wc.ConflictMineConflict {
			return failed, nil
		}
	}
}

// resolveOne reports false, after a warning, if the choice does not apply to the conflict.
func (cmd *command) resolveOne(ctx context.Context, path string, choice wc.ConflictChoice) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	err := cmd.client.ResolveConflicts(ctx, path, svn.DepthEmpty, func(_ context.Context, d client.ConflictDescription) (wc.ConflictChoice, error) {
		// Only the library can take a whole side of a tree conflict; that discards local changes.
		if d.Tree && (choice == wc.ConflictMine || choice == wc.ConflictTheirs) {
			return choice, svn.ErrClientConflictOptionNotApplicable
		}
		return choice, nil
	})
	if errors.Is(err, svn.ErrClientConflictOptionNotApplicable) {
		cmd.flushStdout()
		fmt.Fprintf(cmd.stderr, "%s: warning: W195024: Inapplicable conflict resolution option given for conflicted path '%s'\n", diagnosticName(), path)
		return false, nil
	}
	if e, ok := errors.AsType[*svn.Error](err); ok && e.Code == svn.ErrWCLocked && e.Child != nil {
		cmd.flushStdout()
		fmt.Fprintf(cmd.stderr, "%s: warning: W155004: %s\n", diagnosticName(), errorText(e.Child))
		return false, nil //nolint:nilerr // reported as a warning
	}
	return err == nil, err
}

func (cmd *command) cleanup(ctx context.Context, args []string) error {
	flags := newFlagSet("cleanup", cmd.stderr)
	flags.String("diff3-cmd", "", "deprecated and ignored")
	vacuum := flags.Bool("vacuum-pristines", false, "remove unused pristines")
	removeUnversioned := flags.Bool("remove-unversioned", false, "remove unversioned paths")
	removeIgnored := flags.Bool("remove-ignored", false, "remove ignored paths")
	includeExternals := flags.Bool("include-externals", false, "include externals")
	if err := flags.Parse(args); err != nil {
		return fmt.Errorf("parse cleanup flags: %w", err)
	}
	for _, target := range defaultTargets(flags.Args()) {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Without these options cleanup recovers the working copy and breaks its locks.
		tidy := *removeUnversioned || *removeIgnored || *vacuum
		opts := wc.CleanupOptions{RemoveUnversioned: *removeUnversioned, RemoveIgnored: *removeIgnored, VacuumPristines: *vacuum || !tidy, IncludeExternals: *includeExternals, KeepLocks: tidy}
		if !cmd.global.quiet {
			opts.Notify = cmd.notifyCleanup
		}
		if err := cmd.client.CleanupWithOptions(ctx, target, opts); err != nil {
			switch {
			case tidy && errors.Is(err, svn.ErrWCLocked):
				return svn.Wrap(svn.ErrWCLocked, fmt.Sprintf("Working copy locked; if no other Subversion client is currently using the working copy, try running '%s cleanup' without the --remove-unversioned and --remove-ignored options first.", programName()), err)
			case tidy && errors.Is(err, svn.ErrWCNotWorkingCopy):
				return svn.Wrap(svn.ErrCLArgParsingError, "Cannot remove unversioned or ignored items from something that is not a working copy", err)
			}
			return err
		}
	}
	return nil
}

func (cmd *command) notifyCleanup(name string, external bool) {
	if external {
		fmt.Fprintf(cmd.stdout, "Performing cleanup on external item at '%s'.\n", cmd.displayPath(name))
	} else {
		fmt.Fprintf(cmd.stdout, "D         %s\n", cmd.displayPath(name))
	}
}

func (cmd *command) upgrade(ctx context.Context, args []string) error {
	flags := newFlagSet("upgrade", cmd.stderr)
	version := flags.String("compatible-version", "", "compatible client version")
	if err := flags.Parse(args); err != nil {
		return fmt.Errorf("parse upgrade flags: %w", err)
	}
	for _, target := range defaultTargets(flags.Args()) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := cmd.client.UpgradeTo(ctx, target, *version, func(name string, skipped bool) {
			if !cmd.global.quiet {
				verb := "Upgraded"
				if skipped {
					verb = "Skipped"
				}
				fmt.Fprintf(cmd.stdout, "%s '%s'\n", verb, cmd.displayPath(name))
			}
		}); err != nil {
			return err
		}
		if *version == "" && !cmd.global.quiet {
			if err := cmd.suggestUpgrade(ctx, target); err != nil {
				return err
			}
		}
	}
	return nil
}

// suggestUpgrade tells that upgrade without a version did not choose the newest format.
func (cmd *command) suggestUpgrade(ctx context.Context, target string) error {
	db, err := wc.Open(ctx, target, wc.Options{})
	if err != nil {
		return err
	}
	if db.Format() < wc.MaxFormat {
		fmt.Fprintf(cmd.stdout, "svn: The target working copy '%s' is at version 1.8; the highest version supported by this client can be specified with '--compatible-version=1.15'.\n", filepath.Clean(target))
	}
	return db.Close()
}

func updateOptions(depthValue, setDepthValue, acceptValue string) (wc.UpdateOptions, error) {
	depth, err := svn.ParseDepth(depthValue)
	if err != nil {
		return wc.UpdateOptions{}, err
	}
	accept, err := parseAccept(acceptValue)
	if err != nil {
		return wc.UpdateOptions{}, err
	}
	options := wc.UpdateOptions{Depth: depth, Accept: accept}
	if setDepthValue != "" {
		setDepth, err := svn.ParseDepth(setDepthValue)
		if err != nil {
			return wc.UpdateOptions{}, err
		}
		options.SetDepth = &setDepth
	}
	return options, nil
}

func parseAccept(value string) (wc.ConflictChoice, error) {
	switch value {
	case "postpone":
		return wc.ConflictPostpone, nil
	case "working":
		return wc.ConflictWorking, nil
	case "base":
		return wc.ConflictBase, nil
	case "mine-full", "mine", "mf":
		return wc.ConflictMine, nil
	case "theirs-full", "theirs", "tf":
		return wc.ConflictTheirs, nil
	case "mine-conflict", "mc":
		return wc.ConflictMineConflict, nil
	case "theirs-conflict", "tc":
		return wc.ConflictTheirsConflict, nil
	default:
		return wc.ConflictPostpone, svn.NewError(svn.ErrCLArgParsingError, fmt.Sprintf("'%s' is not a valid --accept value", value))
	}
}

func defaultTargets(values []string) []string {
	if len(values) == 0 {
		return []string{"."}
	}
	return values
}

func isURL(value string) bool {
	return svnpath.IsURL(value) || strings.HasPrefix(value, "^/")
}

func allURLs(values []string) bool {
	for _, value := range values {
		if !isURL(value) {
			return false
		}
	}
	return true
}

func (cmd *command) repositoryTargets(ctx context.Context, values []string) (string, []string, svn.Revnum, error) {
	var root string
	var revision svn.Revnum
	paths := make([]string, 0, len(values))
	for _, value := range values {
		itemRoot, itemPath, itemRevision, err := cmd.client.ResolveCommitURL(ctx, value)
		if err != nil {
			return "", nil, svn.InvalidRevnum, err
		}
		if root != "" && root != itemRoot {
			return "", nil, svn.InvalidRevnum, errors.New("targets are in different repositories")
		}
		root, revision = itemRoot, itemRevision
		paths = append(paths, itemPath)
	}
	return root, paths, revision, nil
}

func commitProperties(flags *flag.FlagSet) func(string) svn.Props {
	p := svn.Props{}
	flags.Func("with-revprop", "revision property NAME[=VALUE]", func(s string) error {
		name, v, _ := strings.Cut(s, "=")
		if !props.ValidPropertyName(name) {
			return invalidPropertyName(name)
		}
		if name == props.Log || name == props.Date || name == props.Author {
			return fmt.Errorf("invalid commit revision property %q", name)
		}
		p[name] = []byte(v)
		return nil
	})
	return func(log string) svn.Props { p[props.Log] = []byte(log); return p }
}

func (cmd *command) messageText(label string) (string, error) {
	value := cmd.global.message
	if cmd.global.messageFile != "" {
		contents, err := readInput(cmd.stdin, cmd.global.messageFile)
		if err != nil {
			return "", err
		}
		value = string(contents)
	}
	if strings.IndexByte(value, 0) >= 0 {
		return "", svn.NewError(svn.ErrCLBadLogMessage, label+" contains a zero byte")
	}
	return cmd.normalizedText(value, strings.ToLower(label))
}

func (cmd *command) logMessage(ctx context.Context) (string, error) {
	if cmd.global.messageSet || cmd.global.messageFile != "" {
		return cmd.messageText("Log message")
	}
	input, _ := cmd.stdin.(*os.File)
	if cmd.global.nonInteractive || !cmd.global.forceInteractive && (input == nil || !term.IsTerminal(int(input.Fd()))) {
		return "", svn.NewError(svn.ErrCLInsufficientArgs, "Cannot invoke editor to get log message when non-interactive")
	}
	editor := firstNonempty(cmd.global.editor, os.Getenv("SVN_EDITOR"), os.Getenv("VISUAL"), os.Getenv("EDITOR"))
	if strings.TrimSpace(editor) == "" {
		return "", errors.New("no editor configured; use --message or --file")
	}
	contents, err := cmd.editValue(ctx, editor, "svn-commit.tmp", nil)
	if err != nil {
		return "", svn.NewError(svn.ErrExternalProgram, fmt.Sprintf("Commit failed (details follow): %v", err))
	}
	if strings.TrimSpace(string(contents)) == "" {
		return "", errors.New("empty log message")
	}
	return cmd.normalizedText(string(contents), "log message")
}

func firstNonempty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

type stringListFlag []string

func (values *stringListFlag) String() string { return strings.Join(*values, ",") }
func (values *stringListFlag) Set(value string) error {
	*values = append(*values, value)
	return nil
}
