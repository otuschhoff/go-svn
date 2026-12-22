package main

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/otuschhoff/go-svn/client"
	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/svn"
)

func (cmd *command) relocate(ctx context.Context, args []string) error {
	f := newFlagSet("relocate", cmd.stderr)
	ignore := f.Bool("ignore-externals", false, "ignore externals")
	if err := f.Parse(args); err != nil {
		return errctx.Wrap("parse relocate flags", err)
	}
	return cmd.relocateTargets(ctx, f.Args(), *ignore)
}

func (cmd *command) relocateTargets(ctx context.Context, args []string, ignore bool) error {
	if len(args) == 0 {
		return svn.ErrCLArgParsingError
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
			return errctx.Wrap("relocate working copy", err)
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
		return errctx.Wrap("parse mergeinfo flags", err)
	}
	if f.NArg() < 1 || f.NArg() > 2 || !*log && (*verbose || *quiet || *incremental) {
		return svn.ErrCLArgParsingError
	}
	source, target := f.Arg(0), "."
	if f.NArg() == 2 {
		target = f.Arg(1)
	}
	if *show == "" {
		if *log || *r != "" || *depth != svn.DepthUnknown {
			return svn.ErrCLArgParsingError
		}
		summary, err := cmd.client.MergeSummary(ctx, source, target)
		if err != nil {
			return errctx.Wrap("read merge summary", err)
		}
		cmd.printSummary(summary, !isURL(target))
		return nil
	}
	entries, err := cmd.mergeinfoEntries(ctx, source, target, *show, *r, *depth)
	if err != nil {
		return err
	}
	cmd.printMergeinfoEntries(entries, *log, *verbose, *quiet, *incremental)
	return nil
}

func (cmd *command) printMergeinfoEntries(entries []*svn.LogEntry, log, verbose, quiet, incremental bool) {
	for _, e := range entries {
		if log {
			printLog(cmd.stdout, e, verbose, quiet)
			continue
		}
		suffix := ""
		if e.NonInheritable {
			suffix = "*"
		}
		fmt.Fprintf(cmd.stdout, "r%d%s\n", e.Revision, suffix)
	}
	if log && !incremental {
		fmt.Fprintln(cmd.stdout, strings.Repeat("-", 72))
	}
}

func (cmd *command) mergeinfoEntries(ctx context.Context, source, target, show, revision string, depth svn.Depth) ([]*svn.LogEntry, error) {
	if depth == svn.DepthFiles || depth == svn.DepthImmediates {
		return nil, svn.ErrCLArgParsingError
	}
	if show != "merged" && show != "eligible" {
		return nil, svn.ErrCLArgParsingError
	}
	start, end, err := cmd.mergeinfoRange(ctx, source, revision)
	if err != nil {
		return nil, err
	}
	reverse := end.IsValid() && start > end
	if reverse {
		start, end = end, start
	}
	var entries []*svn.LogEntry
	err = cmd.client.MergeinfoLogDepth(ctx, source, target, svn.Revision{}, show == "merged", start, end, depth, func(e *svn.LogEntry) error { entries = append(entries, e); return nil })
	if err != nil {
		return nil, errctx.Wrap("read mergeinfo revisions", err)
	}
	if !reverse {
		slices.Reverse(entries)
	}
	return entries, nil
}

func (cmd *command) mergeinfoRange(ctx context.Context, source, revision string) (svn.Revnum, svn.Revnum, error) {
	if revision == "" {
		return 1, svn.InvalidRevnum, nil
	}
	a, b, err := parseRevisionRange(revision)
	if err != nil {
		return 0, 0, err
	}
	start, err := cmd.client.ResolveRevision(ctx, source, a)
	if err != nil {
		return 0, 0, errctx.Wrap("resolve mergeinfo start revision", err)
	}
	if b.Kind == svn.RevisionUnspecified {
		return start, start, nil
	}
	end, err := cmd.client.ResolveRevision(ctx, source, b)
	return start, end, errctx.Wrap("resolve mergeinfo end revision", err)
}

func (cmd *command) printSummary(s client.MergeSummary, local bool) {
	fmt.Fprint(cmd.stdout, "    youngest common ancestor\n    |         last full merge\n    |         |        tip of branch\n    |         |        |         repository path\n\n")
	left := []string{fmt.Sprintf("  %-8d", s.Ancestor), "  |", "     --| |--", "... /", "    \\", "     --| |--", "", ""}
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
