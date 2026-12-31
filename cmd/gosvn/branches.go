package main

import (
	"context"
	"fmt"
	"slices"

	"github.com/otuschhoff/go-svn/client"
	"github.com/otuschhoff/go-svn/svn"
)

func (cmd *command) relocate(ctx context.Context, args []string) error {
	f := newFlagSet("relocate", cmd.stderr)
	ignore := f.Bool("ignore-externals", false, "ignore externals")
	if err := f.Parse(args); err != nil {
		return fmt.Errorf("parse relocate flags: %w", err)
	}
	return cmd.relocateTargets(ctx, f.Args(), *ignore)
}

func (cmd *command) relocateTargets(ctx context.Context, args []string, ignore bool) error {
	if len(args) == 0 {
		return svn.ErrCLInsufficientArgs
	}
	from, to, targets := "", args[0], args[1:]
	if len(args) > 1 && isURL(args[1]) {
		from, to, targets = args[0], args[1], args[2:]
	} else if len(args) > 2 || !isURL(to) {
		return svn.ErrCLArgParsingError
	}
	for _, p := range defaultTargets(targets) {
		if isURL(p) {
			return svn.ErrCLArgParsingError
		}
		if err := cmd.client.RelocatePrefix(ctx, p, from, to, ignore); err != nil {
			return err
		}
	}
	return nil
}

func (cmd *command) mergeinfo(ctx context.Context, args []string) error {
	f := newFlagSet("mergeinfo", cmd.stderr)
	show := f.String("show-revs", "", "merged or eligible")
	r := f.String("revision", "", "range")
	log := f.Bool("log", false, "show log entries")
	verbose := f.Bool("verbose", false, "show changed paths")
	quiet := f.Bool("quiet", false, "omit messages")
	incremental := f.Bool("incremental", false, "omit separator")
	depth := depthFlag(f, svn.DepthUnknown)
	if err := f.Parse(args); err != nil {
		return fmt.Errorf("parse mergeinfo flags: %w", err)
	}
	if err := validateMergeinfoTargets(f.Args()); err != nil {
		return err
	}
	switch {
	case !*log && *quiet:
		return svn.NewError(svn.ErrCLArgParsingError, "--quiet (-q) option valid only with --log option")
	case !*log && *verbose:
		return svn.NewError(svn.ErrCLArgParsingError, "--verbose (-v) option valid only with --log option")
	case !*log && *incremental:
		return svn.NewError(svn.ErrCLArgParsingError, "--incremental option valid only with --log option")
	case *show == "" && *r != "":
		return svn.NewError(svn.ErrCLArgParsingError, "--revision (-r) option valid only with --show-revs option")
	case *show == "" && *depth != svn.DepthUnknown:
		return svn.NewError(svn.ErrCLArgParsingError, "Depth specification options valid only with --show-revs option")
	case *show == "" && *log:
		return svn.NewError(svn.ErrCLArgParsingError, "--log option valid only with --show-revs option")
	case *depth == svn.DepthFiles || *depth == svn.DepthImmediates:
		return svn.NewError(svn.ErrUnsupportedFeature, "Only depths 'infinity' and 'empty' are currently supported")
	}
	source, target := f.Arg(0), "."
	if f.NArg() == 2 {
		target = f.Arg(1)
	}
	if *show == "" {
		return cmd.printMergeSummary(ctx, source, target)
	}
	entries, err := cmd.mergeinfoEntries(ctx, source, target, *show == "merged", *r, *depth)
	if err != nil {
		return err
	}
	if *log {
		cmd.printMergeinfoLog(entries, *verbose, *quiet, *incremental)
		return nil
	}
	cmd.printMergeinfoRevisions(entries)
	return nil
}

func validateMergeinfoTargets(targets []string) error {
	if len(targets) == 0 {
		return svn.NewError(svn.ErrCLArgParsingError, "Not enough arguments given")
	}
	if len(targets) > 2 {
		return svn.NewError(svn.ErrCLArgParsingError, "Too many arguments given")
	}
	rules := targetRules{parsePeg: true, noWorking: true}
	for _, target := range targets {
		if _, err := rules.trimPeg(target); err != nil {
			return err
		}
	}
	return nil
}

func (cmd *command) printMergeinfoLog(entries []*svn.LogEntry, verbose, quiet, incremental bool) {
	for _, e := range entries {
		printLog(cmd.stdout, e, verbose, quiet)
	}
	if !incremental {
		fmt.Fprintln(cmd.stdout, separatorLine)
	}
}

func (cmd *command) printMergeinfoRevisions(entries []*svn.LogEntry) {
	for _, e := range entries {
		suffix := ""
		if e.NonInheritable {
			suffix = "*"
		}
		fmt.Fprintf(cmd.stdout, "r%d%s\n", e.Revision, suffix)
	}
}

// mergeinfoEntries returns the log entries in the order of the requested range.
func (cmd *command) mergeinfoEntries(ctx context.Context, source, target string, merged bool, r string, depth svn.Depth) ([]*svn.LogEntry, error) {
	start, end := svn.Revnum(1), svn.InvalidRevnum
	if r != "" {
		var err error
		// As in svn, the source need not exist at HEAD.
		if start, end, err = cmd.resolveRange(ctx, target, r); err != nil {
			return nil, err
		}
	}
	reverse := end.IsValid() && start > end
	if reverse {
		start, end = end, start
	}
	var entries []*svn.LogEntry
	err := cmd.client.MergeinfoLogDepth(ctx, source, target, svn.Revision{}, merged, start, end, depth, func(e *svn.LogEntry) error {
		entries = append(entries, e)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !reverse {
		slices.Reverse(entries)
	}
	return entries, nil
}

func (cmd *command) resolveRange(ctx context.Context, target, r string) (svn.Revnum, svn.Revnum, error) {
	a, b, err := parseRevisionRange(r)
	if err != nil {
		return svn.InvalidRevnum, svn.InvalidRevnum, err
	}
	if isWCRevision(a) || isWCRevision(b) {
		return svn.InvalidRevnum, svn.InvalidRevnum, svn.ErrClientBadRevision
	}
	start, err := cmd.client.ResolveRevision(ctx, target, a)
	if err != nil || b.Kind == svn.RevisionUnspecified {
		return start, start, err
	}
	end, err := cmd.client.ResolveRevision(ctx, target, b)
	return start, end, err
}

func (cmd *command) printMergeSummary(ctx context.Context, source, target string) error {
	summary, err := cmd.client.MergeSummary(ctx, source, target)
	if err != nil {
		return err
	}
	cmd.printSummary(summary, !isURL(target))
	return nil
}

func (cmd *command) printSummary(s client.MergeSummary, local bool) {
	fmt.Fprint(cmd.stdout, "    youngest common ancestor\n    |         last full merge\n    |         |        tip of branch\n    |         |        |         repository path\n\n")
	left := []string{fmt.Sprintf("  %-8d", s.Ancestor), "  |", "     --| |--", "... /", "    \\", "     --| |--", "", ""}
	switch s.AncestorPath {
	case s.SourcePath:
		left[2], left[3], left[4] = "-------| |--", "   \\", "    \\"
	case s.TargetPath:
		left[3], left[4], left[5] = "    /", "   /", "-------| |--"
	}
	center := []string{"", "", "---------", "", "", "---------", "", ""}
	if s.Base > s.Ancestor {
		if s.Reintegrate {
			center[3], center[4], center[6], center[7] = "  /", " /", "|", fmt.Sprint(s.Base)
		} else {
			center[0], center[1], center[3], center[4] = fmt.Sprint(s.Base), "|", " \\", "  \\"
		}
	}
	right := []string{fmt.Sprint(s.SourceRevision), "|", "-", "", "", "-", "|", fmt.Sprint(s.TargetRevision)}
	if local {
		right[7] = "WC"
	}
	for i := range left {
		p := ""
		if i == 2 {
			p = "  " + s.SourcePath
		}
		if i == 5 {
			p = "  " + s.TargetPath
		}
		fmt.Fprintf(cmd.stdout, "  %-12s%-9s%-8s%s\n", left[i], center[i], right[i], p)
	}
}
