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
	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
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
	if err := parseCommandFlags(flags, args); err != nil {
		return err
	}
	if flags.NArg() < 1 || flags.NArg() > 2 {
		return fmt.Errorf("checkout requires a URL and optional destination")
	}
	source, peg, err := client.SplitPegTarget(flags.Arg(0))
	if err != nil {
		return errctx.Wrap("parse checkout source", err)
	}
	destination := filepath.Base(strings.TrimSuffix(source, "/"))
	if flags.NArg() == 2 {
		destination = flags.Arg(1)
	}
	operative, err := parseRevision(*revision)
	if err != nil {
		return err
	}
	if operative.Kind == svn.RevisionUnspecified {
		operative = peg
	}
	depth := svn.DepthUnknown
	if *depthValue != "unknown" {
		depth, err = svn.ParseDepth(*depthValue)
	}
	if err != nil {
		return errctx.Wrap("parse checkout depth", err)
	}
	format, err := cmd.client.WorkingCopyFormat(*version)
	if err != nil {
		return errctx.Wrap("select working copy format", err)
	}
	var setting *bool
	switch strings.ToLower(*store) {
	case "":
	case "yes", "true", "on", "1":
		setting = new(true)
	case "no", "false", "off", "0":
		setting = new(false)
	default:
		return &svn.Error{Code: svn.ErrCLArgParsingError, Message: fmt.Sprintf("Unknown value '%s' for --store-pristine.\nSupported values: yes, no", *store)}
	}
	rev, err := cmd.client.CheckoutAt(ctx, flags.Arg(0), destination, operative, wc.UpdateOptions{Depth: depth, IgnoreExternals: *ignoreExternals, Force: *force, Format: format, StorePristine: setting})
	if err == nil {
		fmt.Fprintf(cmd.stdout, "Checked out revision %d.\n", rev)
	}
	return errctx.Wrap("check out working copy", err)
}

type conflictCounts struct {
	texts, properties int
}

func (c *conflictCounts) add(n notify.Notify) {
	if n.ContentState == 'C' {
		c.texts++
	}
	if n.PropertyState == 'C' {
		c.properties++
	}
}

func (cmd *command) conflictSummary() (notify.Func, func()) {
	var total, accepted conflictCounts
	var trees, skipped int
	var resolved, resolvedTrees []string
	count := func(n notify.Notify) {
		switch n.Action { //nolint:exhaustive // Only conflict and skip notifications contribute to this summary.
		case notify.ActionResolved:
			accepted.add(n)
		case notify.ActionResolvedTree:
			resolvedTrees = append(resolvedTrees, displayPath(n.Path))
		case notify.ActionResolvedText:
			resolved = append(resolved, displayPath(n.Path))
		case notify.ActionUpdateUpdate:
			total.add(n)
		case notify.ActionTreeConflict:
			trees++
		case notify.ActionSkip:
			skipped++
		}
	}
	return count, func() {
		if total.texts+total.properties+trees+skipped == 0 {
			return
		}
		for _, p := range resolved {
			fmt.Fprintf(cmd.stdout, "Merge conflicts in '%s' marked as resolved.\n", p)
		}
		for _, p := range resolvedTrees {
			fmt.Fprintf(cmd.stdout, "Tree conflict at '%s' marked as resolved.\n", p)
		}
		fmt.Fprintln(cmd.stdout, "Summary of conflicts:")
		cmd.printConflictCount("Text", total.texts, len(resolved)+accepted.texts)
		cmd.printConflictCount("Property", total.properties, accepted.properties)
		cmd.printConflictCount("Tree", trees, len(resolvedTrees))
		if skipped != 0 {
			fmt.Fprintf(cmd.stdout, "  Skipped paths: %d\n", skipped)
		}
	}
}

func (cmd *command) printConflictCount(kind string, total, resolved int) {
	if resolved > 0 {
		fmt.Fprintf(cmd.stdout, "  %s conflicts: %d remaining (and %d already resolved)\n", kind, total-resolved, resolved)
	} else if total != 0 {
		fmt.Fprintf(cmd.stdout, "  %s conflicts: %d\n", kind, total)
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
	if err := parseCommandFlags(flags, args); err != nil {
		return err
	}
	targets := defaultTargets(flags.Args())
	rev, err := parseRevnum(*revision)
	if err != nil {
		return err
	}
	accept := *acceptValue
	var tool string
	if accept == "edit" || accept == "launch" {
		if cmd.global.nonInteractive {
			return &svn.Error{Code: svn.ErrCLArgParsingError, Message: "Cannot use an external conflict tool in non-interactive mode"}
		}
		tool, accept = accept, "postpone"
	}
	options, err := updateOptions(*depthValue, *setDepthValue, accept)
	if err != nil {
		return err
	}
	options.IgnoreExternals, options.Force, options.Parents = *ignoreExternals, *force, *parents
	options.ExternalDiff3 = *diff3
	options.AddsAsModification = *adopt
	if len(changelists) > 0 {
		targets, err = cmd.updateChangelists(ctx, targets, changelists, options.Depth)
		if err != nil {
			return err
		}
	}
	return cmd.updateTargets(ctx, targets, rev, options, tool)
}

func (cmd *command) updateChangelists(ctx context.Context, targets, changelists []string, depth svn.Depth) ([]string, error) {
	var selected []string
	for _, target := range targets {
		_, err := cmd.client.Status(ctx, target, svn.Revision{}, wc.StatusOptions{Verbose: true, Depth: depth}, func(s *wc.Status) error {
			if slices.Contains(changelists, s.Changelist) {
				selected = append(selected, s.Path)
			}
			return nil
		})
		if err != nil {
			return nil, errctx.Wrap("collect update changelists", err)
		}
	}
	return selected, nil
}

func (cmd *command) updateTargets(ctx context.Context, targets []string, rev svn.Revnum, options wc.UpdateOptions, tool string) error {
	count, summarize := cmd.conflictSummary()
	defer summarize()
	var summary strings.Builder
	missing := 0
	for _, target := range targets {
		updated, skipped, err := cmd.updateTarget(ctx, target, rev, options, tool, count)
		if err != nil {
			return err
		}
		if skipped {
			missing++
			if len(targets) > 1 {
				count(notify.Notify{Action: notify.ActionSkip})
			}
		} else if len(targets) > 1 && updated.IsValid() {
			fmt.Fprintf(&summary, "  Updated '%s' to r%d.\n", displayPath(target), updated)
		}
	}
	if missing == len(targets) {
		return &svn.Error{Code: svn.ErrWCNotWorkingCopy, Message: "None of the targets are working copies"}
	}
	if summary.Len() > 0 {
		fmt.Fprintf(cmd.stdout, "Summary of updates:\n%s", summary.String())
	}
	return nil
}

// Only a non-working-copy error before the first update notification is a skip.
func (cmd *command) updateTarget(ctx context.Context, target string, rev svn.Revnum, options wc.UpdateOptions, tool string, count notify.Func) (svn.Revnum, bool, error) {
	started := false
	cmd.updateChanged = false
	var conflicts []string
	exclude := options.SetDepth != nil && *options.SetDepth == svn.DepthExclude
	options.Notify = func(n notify.Notify) {
		if tool != "" && n.Action == notify.ActionUpdateUpdate && n.ContentState == 'C' {
			conflicts = append(conflicts, n.Path)
		}
		if !started && n.Action != notify.ActionSkip && !exclude {
			fmt.Fprintf(cmd.stdout, "Updating '%s':\n", displayPath(target))
			started = true
		}
		count(n)
	}
	updated, err := cmd.client.Update(ctx, target, rev, options)
	if errors.Is(err, svn.ErrWCNotWorkingCopy) && !started {
		fmt.Fprintf(cmd.stdout, "Skipped '%s'\n", displayPath(target))
		return updated, true, nil
	}
	if err != nil || !updated.IsValid() {
		return updated, false, errctx.Wrap("update working copy", err)
	}
	prefix := "At"
	if cmd.updateChanged {
		prefix = "Updated to"
	}
	fmt.Fprintf(cmd.stdout, "%s revision %d.\n", prefix, updated)
	for _, p := range conflicts {
		if err := cmd.externalConflict(ctx, p, tool, count); err != nil {
			return updated, false, err
		}
	}
	return updated, false, nil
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
	if err := parseCommandFlags(flags, args); err != nil {
		return err
	}
	if *relocate {
		if *ignore || *force || *revision != "" || *setDepth != "" || *depthValue != "unknown" {
			return svn.ErrCLArgParsingError
		}
		return cmd.relocateTargets(ctx, flags.Args(), *ignoreExternals)
	}
	if flags.NArg() < 1 || flags.NArg() > 2 {
		return fmt.Errorf("switch requires a URL and optional working-copy path")
	}
	target := "."
	if flags.NArg() == 2 {
		target = flags.Arg(1)
	}
	rev, err := parseRevnum(*revision)
	if err != nil {
		return err
	}
	options, err := updateOptions(*depthValue, *setDepth, *accept)
	if err != nil {
		return err
	}
	options.ExternalDiff3 = *diff3
	options.IgnoreAncestry, options.IgnoreExternals, options.Force = *ignore, *ignoreExternals, *force
	updated, err := cmd.client.Switch(ctx, target, flags.Arg(0), rev, options)
	if err == nil {
		fmt.Fprintf(cmd.stdout, "Updated to revision %d.\n", updated)
	}
	return errctx.Wrap("switch working copy", err)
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
	if err := parseCommandFlags(flags, args); err != nil {
		return err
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
		return errctx.Wrap("parse commit depth", err)
	}
	targets := defaultTargets(flags.Args())
	cmd.shallowCopyDepth = depth
	if len(targets) == 1 {
		cmd.setCommitBase(targets[0])
	}
	info, err := cmd.client.CommitTargets(ctx, targets, wc.CommitOptions{RevisionProperties: revprops(logValue), LogMessage: logMessage, Depth: depth, KeepLocks: *keepLocks, KeepChangelists: *keepChangelists, IncludeExternals: *includeExternals, Changelists: changelists})
	if errors.Is(err, svn.ErrClientNoVersionedParent) {
		return nil
	}
	if err != nil {
		if cmd.commitDeltas > 0 {
			fmt.Fprintf(cmd.stdout, "Transmitting file data %s\n", strings.Repeat(".", cmd.commitDeltas))
		}
		fmt.Fprintf(cmd.stderr, "%s: E%06d: Commit failed (details follow):\n", diagnosticName(), errorCode(err))
	}
	if info != nil && info.PostCommitError != "" {
		fmt.Fprintf(cmd.stdout, "\nWarning: %s\n", info.PostCommitError)
	}
	return errctx.Wrap("commit targets", err)
}

// Anchor commit notifications at a single target only when it contains the working directory.
func (cmd *command) setCommitBase(target string) {
	cwd, err := os.Getwd()
	if err != nil {
		return
	}
	base, err := filepath.Abs(target)
	if err != nil {
		return
	}
	if rel, err := filepath.Rel(base, cwd); err == nil && filepath.IsLocal(rel) {
		cmd.commitBase = base
	}
}

func (cmd *command) addOptions(auto, noAuto bool) (wc.AddOptions, error) {
	if auto && noAuto {
		return wc.AddOptions{}, svn.ErrCLArgParsingError
	}
	cfg := cmd.client.Callbacks.Config
	enabled, err := cfg.GetBool("miscellany", "enable-auto-props", false)
	if err != nil {
		return wc.AddOptions{}, errctx.Wrap("read enable-auto-props", err)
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
	if err := parseCommandFlags(flags, args); err != nil {
		return err
	}
	if flags.NArg() == 0 {
		return fmt.Errorf("add requires a target")
	}
	depth, err := svn.ParseDepth(*depthValue)
	if err != nil {
		return errctx.Wrap("parse add depth", err)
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
			switch code { //nolint:exhaustive // Only already-versioned and missing targets allow add to continue.
			case svn.ErrEntryExists:
				failure = &svn.Error{Code: svn.ErrIllegalTarget, Message: "Could not add all targets because some targets are already versioned"}
			case svn.ErrWCPathNotFound:
				failure = &svn.Error{Code: svn.ErrIllegalTarget, Message: "Could not add all targets because some targets don't exist"}
			default:
				return errctx.Wrap("add target", err)
			}
			if !cmd.global.quiet {
				fmt.Fprintf(cmd.stderr, "%s: warning: W%06d: %s\n", diagnosticName(), int(code), err)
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
	if err := parseCommandFlags(flags, args); err != nil {
		return err
	}
	if flags.NArg() == 0 {
		return fmt.Errorf("delete requires a target")
	}
	if allURLs(flags.Args()) {
		logMessage, err := cmd.logMessage(ctx)
		if err != nil {
			return err
		}
		return errctx.Wrap("delete repository targets", cmd.client.DeleteURLs(ctx, flags.Args(), revprops(logMessage), func(info *ra.CommitInfo) {
			fmt.Fprintf(cmd.stdout, "Committing transaction...\nCommitted revision %d.\n", info.Revision)
		}))
	}
	for _, target := range flags.Args() {
		if err := cmd.client.Delete(ctx, target, wc.DeleteOptions{KeepLocal: *keepLocal, Force: *force}); err != nil {
			return errctx.Wrap("delete working copy target", err)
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
	if err := parseCommandFlags(flags, args); err != nil {
		return err
	}
	if flags.NArg() < 2 {
		return fmt.Errorf("%s requires source and destination", name)
	}
	if strings.HasPrefix(flags.Arg(flags.NArg()-1), "^/") {
		if err := cmd.client.ResolveRelativeTargets(ctx, flags.Args()); err != nil {
			return errctx.Wrap("resolve copy targets", err)
		}
	}
	sources := flags.Args()[:flags.NArg()-1]
	dst := strings.TrimSuffix(flags.Arg(flags.NArg()-1), "@")
	rev, err := parseRevision(*revisionValue)
	if err != nil {
		return err
	}
	if err = validateCopyTargets(sources, dst, move); err != nil {
		return err
	}
	if !isURL(dst) {
		return errctx.Wrap("copy or move to working copy", cmd.client.CopyToWCWithOptions(ctx, sources, dst, rev, *parents, move, client.CopyURLOptions{AllowMixedRevisions: *mixed, PinExternals: *pin, IgnoreExternals: *ignore}))
	}
	msg, err := cmd.logMessage(ctx)
	if err != nil {
		return err
	}
	root, dest, _, err := cmd.client.ResolveCommitURL(ctx, dst)
	if err != nil {
		return errctx.Wrap("resolve copy destination", err)
	}
	commit, err := cmd.client.CopyToURL(ctx, root, sources, dest, rev, *parents, move, client.CopyURLOptions{RevisionProperties: revprops(msg), PinExternals: *pin})
	if err == nil {
		cmd.notify(notify.Notify{Action: notify.ActionCommitFinalizing})
		cmd.notify(notify.Notify{Action: notify.ActionCommitCompleted, Revision: commit.Revision})
	}
	return errctx.Wrap("commit copy or move", err)
}

func validateCopyTargets(sources []string, dst string, move bool) error {
	for _, src := range sources {
		if isURL(src) != isURL(sources[0]) || move && isURL(src) != isURL(dst) {
			return svn.ErrIllegalTarget
		}
	}
	if move && len(sources) == 1 && sources[0] == dst && isURL(dst) {
		return &svn.Error{Code: svn.ErrUnsupportedFeature, Message: fmt.Sprintf("Cannot move URL '%s' into itself", dst)}
	}
	return nil
}

func (cmd *command) mkdir(ctx context.Context, args []string) error {
	flags := newFlagSet("mkdir", cmd.stderr)
	parents := flags.Bool("parents", false, "create parents")
	revprops := commitProperties(flags)
	if err := parseCommandFlags(flags, args); err != nil {
		return err
	}
	if flags.NArg() == 0 {
		return fmt.Errorf("mkdir requires a target")
	}
	if allURLs(flags.Args()) {
		return cmd.mkdirURLs(ctx, flags.Args(), *parents, revprops)
	}
	for _, target := range flags.Args() {
		if err := cmd.client.Mkdir(ctx, target, *parents); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return &svn.Error{Code: svn.ErrWCPathNotFound, Message: fmt.Sprintf("Try 'svn mkdir --parents' instead: %v", err)}
			}
			return errctx.Wrap("create working copy directory", err)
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
	if (errors.Is(err, svn.ErrFSNotDirectory) || errors.Is(err, svn.ErrFSNotFound)) && !parents {
		return &svn.Error{Code: svn.ErrFSNotDirectory, Message: fmt.Sprintf("Try 'svn mkdir --parents' instead? %v", err)}
	}
	if err == nil {
		fmt.Fprintf(cmd.stdout, "Committing transaction...\nCommitted revision %d.\n", info.Revision)
	}
	return errctx.Wrap("create repository directories", err)
}

func (cmd *command) revert(ctx context.Context, args []string) error {
	flags := newFlagSet("revert", cmd.stderr)
	depthValue := flags.String("depth", "empty", "operation depth")
	var changelists stringListFlag
	flags.Var(&changelists, "changelist", "restrict to changelist")
	removeAdded := flags.Bool("remove-added", false, "remove added paths")
	if err := parseCommandFlags(flags, args); err != nil {
		return err
	}
	if flags.NArg() == 0 {
		return fmt.Errorf("revert requires a target")
	}
	depth, err := svn.ParseDepth(*depthValue)
	if err != nil {
		return errctx.Wrap("parse revert depth", err)
	}
	for _, target := range flags.Args() {
		err := cmd.client.Revert(ctx, target, wc.RevertOptions{Depth: depth, RemoveAdded: *removeAdded, Changelists: changelists, Skip: func(p string) { cmd.notify(notify.Notify{Action: notify.ActionSkip, Path: p, ContentState: 'W'}) }, Notify: func(p string) { fmt.Fprintf(cmd.stdout, "Reverted '%s'\n", displayPath(p)) }})
		if errors.Is(err, svn.ErrWCPathNotFound) || errors.Is(err, svn.ErrWCNotWorkingCopy) {
			fmt.Fprintf(cmd.stdout, "Skipped '%s'\n", displayPath(target))
			continue
		}
		if err != nil {
			return errctx.Wrap("revert target", err)
		}
	}
	return nil
}

func (cmd *command) resolve(ctx context.Context, args []string) error {
	flags := newFlagSet("resolve", cmd.stderr)
	acceptValue := flags.String("accept", "working", "conflict choice")
	depthValue := flags.String("depth", "empty", "operation depth")
	if err := parseCommandFlags(flags, args); err != nil {
		return err
	}
	switch *acceptValue {
	case "postpone", "edit", "launch":
		return &svn.Error{Code: svn.ErrCLArgParsingError, Message: "invalid 'accept' ARG"}
	}
	if flags.NArg() == 0 {
		return fmt.Errorf("resolve requires a target")
	}
	choice, err := parseAccept(*acceptValue)
	if err != nil {
		return err
	}
	depth, err := svn.ParseDepth(*depthValue)
	if err != nil {
		return errctx.Wrap("parse resolve depth", err)
	}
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
	for _, target := range flags.Args() {
		var victim string
		err := cmd.client.ResolveConflicts(ctx, target, depth, func(_ context.Context, d client.ConflictDescription) (wc.ConflictChoice, error) {
			victim = d.Path
			return choice, nil
		})
		if errors.Is(err, svn.ErrClientConflictOptionNotApplicable) {
			fmt.Fprintf(cmd.stderr, "%s: warning: W195024: Inapplicable conflict resolution option given for conflicted path '%s'\n", diagnosticName(), victim)
			return &svn.Error{Code: svn.ErrWCConflictResolverFailure, Message: "Failure occurred resolving one or more conflicts"}
		}
		if err != nil {
			return errctx.Wrap("resolve conflicts", err)
		}
	}
	return nil
}

func (cmd *command) cleanup(ctx context.Context, args []string) error {
	flags := newFlagSet("cleanup", cmd.stderr)
	flags.String("diff3-cmd", "", "deprecated and ignored")
	vacuum := flags.Bool("vacuum-pristines", false, "remove unused pristines")
	removeUnversioned := flags.Bool("remove-unversioned", false, "remove unversioned paths")
	removeIgnored := flags.Bool("remove-ignored", false, "remove ignored paths")
	includeExternals := flags.Bool("include-externals", false, "include externals")
	if err := parseCommandFlags(flags, args); err != nil {
		return err
	}
	opts := wc.CleanupOptions{RemoveUnversioned: *removeUnversioned, RemoveIgnored: *removeIgnored, VacuumPristines: *vacuum || !*removeUnversioned && !*removeIgnored, IncludeExternals: *includeExternals}
	if !cmd.global.quiet {
		opts.Notify = func(name string, external bool) {
			if external {
				fmt.Fprintf(cmd.stdout, "Performing cleanup on external item at '%s'.\n", displayPath(name))
			} else {
				fmt.Fprintf(cmd.stdout, "D         %s\n", displayPath(name))
			}
		}
	}
	for _, target := range defaultTargets(flags.Args()) {
		if err := cmd.client.CleanupWithOptions(ctx, target, opts); err != nil {
			if errors.Is(err, svn.ErrWCLocked) {
				return &svn.Error{Code: svn.ErrWCLocked, Message: "Working copy locked; run 'svn cleanup' without removal options first"}
			}
			return errctx.Wrap("clean up working copy", err)
		}
	}
	return nil
}

func (cmd *command) upgrade(ctx context.Context, args []string) error {
	flags := newFlagSet("upgrade", cmd.stderr)
	version := flags.String("compatible-version", "", "compatible client version")
	if err := parseCommandFlags(flags, args); err != nil {
		return err
	}
	for _, target := range defaultTargets(flags.Args()) {
		if err := cmd.client.UpgradeTo(ctx, target, *version, func(name string, skipped bool) {
			if !cmd.global.quiet {
				verb := "Upgraded"
				if skipped {
					verb = "Skipped"
				}
				fmt.Fprintf(cmd.stdout, "%s '%s'\n", verb, displayPath(name))
			}
		}); err != nil {
			return errctx.Wrap("upgrade working copy", err)
		}
	}
	return nil
}

func updateOptions(depthValue, setDepthValue, acceptValue string) (wc.UpdateOptions, error) {
	depth, err := svn.ParseDepth(depthValue)
	if err != nil {
		return wc.UpdateOptions{}, errctx.Wrap("parse update depth", err)
	}
	accept, err := parseAccept(acceptValue)
	if err != nil {
		return wc.UpdateOptions{}, err
	}
	options := wc.UpdateOptions{Depth: depth, Accept: accept}
	if setDepthValue != "" {
		setDepth, err := svn.ParseDepth(setDepthValue)
		if err != nil {
			return wc.UpdateOptions{}, errctx.Wrap("parse sticky depth", err)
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
		return wc.ConflictPostpone, &svn.Error{Code: svn.ErrCLArgParsingError, Message: fmt.Sprintf("'%s' is not a valid --accept value", value)}
	}
}

func parseRevnum(value string) (svn.Revnum, error) {
	if value == "" || strings.EqualFold(value, "HEAD") {
		return svn.InvalidRevnum, nil
	}
	revision, err := svn.ParseRevision(value)
	if err != nil {
		return svn.InvalidRevnum, errctx.Wrap("parse numeric revision", err)
	}
	if revision.Kind != svn.RevisionNumber {
		return svn.InvalidRevnum, fmt.Errorf("revision must be numeric or HEAD")
	}
	return revision.Number, nil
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
			return "", nil, svn.InvalidRevnum, errctx.Wrap("resolve commit target", err)
		}
		if root != "" && root != itemRoot {
			return "", nil, svn.InvalidRevnum, fmt.Errorf("targets are in different repositories")
		}
		root, revision = itemRoot, itemRevision
		paths = append(paths, itemPath)
	}
	return root, paths, revision, nil
}

func parseCommandFlags(flags *flag.FlagSet, args []string) error {
	err := flags.Parse(args)
	if err == nil {
		return nil
	}
	if errors.Is(err, flag.ErrHelp) {
		return flag.ErrHelp
	}
	return errctx.Wrap("parse "+flags.Name()+" flags", err)
}

func commitProperties(flags *flag.FlagSet) func(string) svn.Props {
	p := svn.Props{}
	flags.Func("with-revprop", "revision property NAME[=VALUE]", func(s string) error {
		name, v, _ := strings.Cut(s, "=")
		if !props.ValidPropertyName(name) {
			return invalidPropertyName(name)
		}
		if name == props.Log || name == props.Date || name == "svn:author" {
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
		return "", &svn.Error{Code: svn.ErrCLBadLogMessage, Message: label + " contains a zero byte"}
	}
	return cmd.normalizedText(value, strings.ToLower(label))
}

func (cmd *command) logMessage(ctx context.Context) (string, error) {
	if cmd.global.messageSet || cmd.global.messageFile != "" {
		return cmd.messageText("Log message")
	}
	input, _ := cmd.stdin.(*os.File)
	if cmd.global.nonInteractive || !cmd.global.forceInteractive && (input == nil || !term.IsTerminal(int(input.Fd()))) {
		return "", &svn.Error{Code: svn.ErrCLInsufficientArgs, Message: "Cannot invoke editor to get log message when non-interactive"}
	}
	editor := firstNonempty(cmd.global.editor, os.Getenv("SVN_EDITOR"), os.Getenv("VISUAL"), os.Getenv("EDITOR"))
	if strings.TrimSpace(editor) == "" {
		return "", fmt.Errorf("no editor configured; use --message or --file")
	}
	contents, err := cmd.editValue(ctx, editor, "svn-commit.tmp", nil)
	if err != nil {
		return "", &svn.Error{Code: svn.ErrExternalProgram, Message: fmt.Sprintf("Commit failed (details follow): %v", err)}
	}
	if strings.TrimSpace(string(contents)) == "" {
		return "", fmt.Errorf("empty log message")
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
