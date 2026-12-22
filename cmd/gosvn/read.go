package main

import (
	"context"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/otuschhoff/go-svn/client"
	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/internal/svnutf"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

type logOutput struct {
	verbose, quiet, xml, incremental bool
	allProps, noProps, showDiff      bool
	revprops                         stringListFlag
	search                           svnutf.LogSearch
	diff                             client.DiffOptions
	printed                          bool
	parents                          []svn.Revnum
	groups                           []*[]logXMLEntry
}

func (cmd *command) log(ctx context.Context, args []string) error {
	flags := newFlagSet("log", cmd.stderr)
	var out logOutput
	depth := depthFlag(flags, svn.DepthUnknown)
	flags.BoolVar(&out.showDiff, "diff", false, "include differences")
	tool := diffToolFlags(flags)
	merged := flags.Bool("use-merge-history", false, "include merged revisions")
	flags.BoolVar(&out.incremental, "incremental", false, "omit framing")
	flags.BoolVar(&out.allProps, "with-all-revprops", false, "include all revision properties")
	flags.BoolVar(&out.noProps, "with-no-revprops", false, "omit revision properties")
	var changes stringListFlag
	flags.Var(&changes, "change", "changes")
	flags.Var(&out.revprops, "with-revprop", "revision property")
	flags.Func("search", "match log fields against a glob", func(s string) error { return out.search.Add(s, false) })
	flags.Func("search-and", "combine with the previous search pattern", func(s string) error { return out.search.Add(s, true) })
	flags.BoolVar(&out.xml, "xml", false, "output in XML")
	flags.BoolVar(&out.verbose, "verbose", false, "show changed paths")
	flags.BoolVar(&out.verbose, "v", false, "show changed paths")
	flags.BoolVar(&out.quiet, "quiet", false, "omit log messages")
	flags.BoolVar(&out.quiet, "q", false, "omit log messages")
	stopOnCopy := flags.Bool("stop-on-copy", false, "stop on copy")
	limit := flags.Int("limit", 0, "maximum entries")
	flags.IntVar(limit, "l", 0, "maximum entries")
	var revisions stringListFlag
	flags.Var(&revisions, "revision", "revision ranges")
	flags.Var(&revisions, "r", "revision ranges")
	if err := parseCommandFlags(flags, args); err != nil {
		return err
	}
	if *limit <= 0 && slices.ContainsFunc(args, func(arg string) bool { return strings.HasPrefix(arg, "--limit=") }) {
		return &svn.Error{Code: svn.ErrIncorrectParams, Message: "Argument to --limit must be positive"}
	}
	ranges, err := logRanges(revisions, changes)
	if err != nil {
		return err
	}
	if err = out.configure(cmd, tool, *depth); err != nil {
		return err
	}
	targets := defaultTargets(flags.Args())
	paths, err := logPaths(targets)
	if err != nil {
		return err
	}
	opts := client.LogOptions{Paths: paths, IncludeMerged: *merged, Ranges: ranges, RevisionProperties: out.revprops, Limit: *limit, DiscoverChangedPaths: out.verbose, StopOnCopy: *stopOnCopy}
	var result logXML
	out.groups = []*[]logXMLEntry{&result.Entries}
	err = cmd.client.Log(ctx, targets[0], opts, func(entry *svn.LogEntry) error {
		return out.receive(ctx, cmd, targets[0], entry)
	})
	if err != nil {
		return errctx.Wrap("read log", err)
	}
	if out.xml {
		return writeLogXML(cmd.stdout, result, out.incremental)
	}
	if (out.printed || len(out.search) == 0) && !out.incremental {
		fmt.Fprintln(cmd.stdout, strings.Repeat("-", 72))
	}
	return nil
}

func logPaths(targets []string) ([]string, error) {
	if len(targets) == 1 {
		return nil, nil
	}
	if !isURL(targets[0]) {
		return nil, &svn.Error{Code: svn.ErrCLArgParsingError, Message: "When specifying working copy paths, only one target may be given"}
	}
	for _, p := range targets[1:] {
		if filepath.IsAbs(p) || isURL(p) {
			return nil, &svn.Error{Code: svn.ErrCLArgParsingError, Message: fmt.Sprintf("Only relative paths can be specified after a URL for 'svn log', but '%s' is not a relative path", p)}
		}
	}
	return targets[1:], nil
}

func logRanges(revisions, changes []string) ([]svn.RevisionRange, error) {
	ranges, err := parseRevisionRanges(strings.Join(revisions, ","))
	if err != nil || len(changes) == 0 {
		return ranges, err
	}
	if len(revisions) > 0 {
		return nil, svn.ErrCLArgParsingError
	}
	ranges, err = parseChangeRanges(changes)
	if err != nil {
		return nil, err
	}
	// Log includes both endpoints; --change excludes the older endpoint.
	for i, r := range ranges {
		if r.Start.Number < r.End.Number {
			ranges[i].Start.Number++
		} else {
			ranges[i].End.Number++
		}
	}
	return ranges, nil
}

func (out *logOutput) configure(cmd *command, tool *diffTool, depth svn.Depth) error {
	for _, name := range out.revprops {
		if strings.Contains(name, "=") {
			return &svn.Error{Code: svn.ErrCLArgParsingError, Message: "cannot assign with 'with-revprop' option (drop the '=')"}
		}
		if !out.xml {
			return svn.ErrCLArgParsingError
		}
	}
	if err := out.configureDiff(cmd, tool, depth); err != nil {
		return err
	}
	if (out.allProps || out.noProps) && (!out.xml || len(out.revprops) > 0 || out.allProps && out.noProps) {
		return svn.ErrCLArgParsingError
	}
	if out.noProps {
		out.revprops = stringListFlag{}
	}
	return nil
}

func (out *logOutput) configureDiff(cmd *command, tool *diffTool, depth svn.Depth) error {
	if !out.showDiff && depth != svn.DepthUnknown {
		return &svn.Error{Code: svn.ErrCLArgParsingError, Message: "'depth' option requires 'diff' option"}
	}
	if !out.showDiff && (tool.external != "" || tool.internal || tool.extensions != "") {
		return svn.ErrCLArgParsingError
	}
	diff, err := tool.options(cmd)
	if err != nil {
		return err
	}
	diff.Depth, diff.NoDiffDeleted = depth, true
	out.diff = diff
	if out.showDiff && out.xml {
		return svn.ErrCLMutuallyExclusiveArgs
	}
	return nil
}

func (out *logOutput) receive(ctx context.Context, cmd *command, target string, entry *svn.LogEntry) error {
	if !entry.Revision.IsValid() {
		if len(out.parents) > 0 {
			out.parents = out.parents[:len(out.parents)-1]
			out.groups = out.groups[:len(out.groups)-1]
		}
		return nil
	}
	if entry.Revision == 0 && entry.Message == "" {
		return nil
	}
	sort.Slice(entry.ChangedPaths, func(i, j int) bool { return entry.ChangedPaths[i].Path < entry.ChangedPaths[j].Path })
	group := out.groups[len(out.groups)-1]
	if entry.HasChildren {
		// Filtered parents still open a merge group, but don't add an XML node.
		defer func() {
			out.parents = append(out.parents, entry.Revision)
			out.groups = append(out.groups, group)
		}()
	}
	if !out.search.Match(entry, !out.xml, out.quiet) {
		return nil
	}
	if out.xml {
		*group = append(*group, out.xmlEntry(entry))
		group = &(*group)[len(*group)-1].Children
		return nil
	}
	out.printed = true
	printLog(cmd.stdout, entry, out.verbose, out.quiet, out.parents...)
	if out.showDiff && entry.Revision > 0 {
		left := client.DiffTarget{Target: target, Revision: svn.Revision{Kind: svn.RevisionNumber, Number: entry.Revision - 1}}
		right := left
		right.Revision.Number++
		fmt.Fprintln(cmd.stdout)
		if err := cmd.client.Diff(ctx, left, right, cmd.stdout, out.diff); err != nil {
			return errctx.Wrap("show log diff", err)
		}
		fmt.Fprintln(cmd.stdout)
	}
	return nil
}

func (out *logOutput) xmlEntry(entry *svn.LogEntry) logXMLEntry {
	item := makeLogXMLEntry(entry, out.verbose, out.quiet)
	if len(out.parents) > 0 {
		item.ReverseMerge = &entry.SubtractiveMerge
	}
	names := []string(out.revprops)
	if out.allProps {
		names = sortedPropertyNames(entry.RevProps)
	} else if len(names) > 0 || out.noProps {
		item.filterStandardProps(names)
	}
	for _, name := range names {
		switch name {
		case "svn:author", "svn:date", "svn:log":
			continue
		}
		if v, ok := entry.RevProps[name]; ok {
			if item.Revprops == nil {
				item.Revprops = &logProperties{}
			}
			item.Revprops.Properties = append(item.Revprops.Properties, xmlProperty(name, v))
		}
	}
	return item
}

func (item *logXMLEntry) filterStandardProps(names []string) {
	if !slices.Contains(names, "svn:author") {
		item.Author = ""
	}
	if !slices.Contains(names, "svn:date") {
		item.Date = ""
	}
	if !slices.Contains(names, "svn:log") {
		item.Message = nil
	}
}

func writeLogXML(output io.Writer, result logXML, incremental bool) error {
	if incremental {
		encoder := xml.NewEncoder(output)
		for _, entry := range result.Entries {
			if err := encoder.Encode(entry); err != nil {
				return errctx.Wrap("encode log entry", err)
			}
		}
		return errctx.Wrap("flush log entries", encoder.Flush())
	}
	data, err := xml.MarshalIndent(result, "", "\t")
	if err != nil {
		return errctx.Wrap("marshal log XML", err)
	}
	_, err = fmt.Fprintln(output, xml.Header+strings.ReplaceAll(string(data), "\t", ""))
	return errctx.Wrap("write log XML", err)
}

func (cmd *command) blame(ctx context.Context, args []string) error {
	flags := newFlagSet("blame", cmd.stderr)
	force := flags.Bool("force", false, "include binary files")
	merged := flags.Bool("use-merge-history", false, "include merged changes")
	incremental := flags.Bool("incremental", false, "omit XML wrapper")
	extensions := flags.String("extensions", "", "diff options")
	xmlOutput := flags.Bool("xml", false, "output in XML")
	verbose := flags.Bool("verbose", false, "show dates")
	flags.BoolVar(verbose, "v", false, "show dates")
	revision := flags.String("revision", "", "revision range")
	flags.StringVar(revision, "r", "", "revision range")
	if err := parseCommandFlags(flags, args); err != nil {
		return err
	}
	if flags.NArg() == 0 {
		return fmt.Errorf("blame requires at least one target")
	}
	start, end, err := parseRevisionRange(*revision)
	if err != nil {
		return err
	}
	if err = cmd.client.ResolveRelativeTargets(ctx, flags.Args()); err != nil {
		return errctx.Wrap("resolve blame targets", err)
	}
	if *revision != "" && end.Kind == svn.RevisionUnspecified {
		end, start = start, svn.Revision{}
	}
	x, err := diffExtensions(*extensions)
	if err != nil {
		return err
	}
	opts := client.BlameOptions{Start: start, End: end, Force: *force, IncludeMerged: *merged}
	opts.DiffOptions.IgnoreAllSpace, opts.DiffOptions.IgnoreEOL, opts.DiffOptions.IgnoreSpaceChange = x.IgnoreAllSpace, x.IgnoreEOL, x.IgnoreSpaceChange
	return cmd.blameTargets(ctx, flags.Args(), opts, *xmlOutput, *incremental, *verbose)
}

func (cmd *command) blameTargets(ctx context.Context, targets []string, opts client.BlameOptions, xmlOutput, incremental, verbose bool) error {
	if xmlOutput && !incremental {
		fmt.Fprint(cmd.stdout, xml.Header, "<blame>\n")
	}
	var missing bool
	for _, target := range targets {
		notFound, err := cmd.blameTarget(ctx, target, opts, xmlOutput, verbose)
		if err != nil {
			return err
		}
		missing = missing || notFound
	}
	if xmlOutput && !incremental {
		fmt.Fprintln(cmd.stdout, "</blame>")
	}
	if missing {
		return &svn.Error{Code: svn.ErrIllegalTarget, Message: "Could not perform blame on all targets because some targets don't exist"}
	}
	return nil
}

// Buffer XML until blame succeeds so skipped targets leave no partial element.
func (cmd *command) blameTarget(ctx context.Context, target string, opts client.BlameOptions, xmlOutput, verbose bool) (bool, error) {
	var result strings.Builder
	if xmlOutput {
		raw, _, err := client.SplitPegTarget(target)
		if err != nil {
			return false, errctx.Wrap("parse blame target", err)
		}
		result.WriteString("<target\n   path=\"")
		_ = xml.EscapeText(&result, []byte(raw))
		result.WriteString("\">\n")
	}
	err := cmd.client.Blame(ctx, target, opts, func(line client.BlameLine) error {
		if xmlOutput {
			appendBlameXML(&result, line, opts.IncludeMerged)
			return nil
		}
		return cmd.printBlameLine(line, opts.IncludeMerged, verbose)
	})
	switch {
	case errors.Is(err, svn.ErrClientIsBinaryFile):
		fmt.Fprintf(cmd.stderr, "Skipping binary file (use --force to treat as text): '%s'\n", target)
	case errors.Is(err, svn.ErrWCPathNotFound), errors.Is(err, svn.ErrFSNotFile), errors.Is(err, svn.ErrFSNotFound):
		if errors.Is(err, svn.ErrWCPathNotFound) {
			fmt.Fprintf(cmd.stderr, "%s: warning: W155010: The node '%s' was not found.\n", diagnosticName(), target)
		} else {
			fmt.Fprintf(cmd.stderr, "%s: warning: W%06d: %v\n", diagnosticName(), errorCode(err), err)
		}
		return true, nil
	case err != nil:
		return false, err //nolint:wrapcheck // Preserve the blame callback error, including failures from stdout.
	case xmlOutput:
		if _, err := fmt.Fprint(cmd.stdout, result.String(), "</target>\n"); err != nil {
			return false, errctx.Wrap("write blame XML", err)
		}
	}
	return false, nil
}

func appendBlameXML(result *strings.Builder, line client.BlameLine, merged bool) {
	fmt.Fprintf(result, "<entry\n   line-number=\"%d\">\n", line.LineNumber)
	commit := func(r svn.Revnum, author, date string) {
		if !r.IsValid() {
			return
		}
		fmt.Fprintf(result, "<commit\n   revision=\"%d\">\n", r)
		if author != "" {
			result.WriteString("<author>")
			_ = xml.EscapeText(result, []byte(author))
			result.WriteString("</author>\n")
		}
		if date != "" {
			fmt.Fprintf(result, "<date>%s</date>\n", date)
		}
		result.WriteString("</commit>\n")
	}
	commit(line.Revision, line.Author, formatXMLTime(line.Date))
	if merged && line.MergedRevision.IsValid() {
		result.WriteString("<merged\n   path=\"")
		_ = xml.EscapeText(result, []byte(line.MergedPath))
		result.WriteString("\">\n")
		commit(line.MergedRevision, line.MergedAuthor, formatXMLTime(line.MergedDate))
		result.WriteString("</merged>\n")
	}
	result.WriteString("</entry>\n")
}

func (cmd *command) printBlameLine(line client.BlameLine, merged, verbose bool) error {
	if merged {
		if line.Merged {
			fmt.Fprint(cmd.stdout, "G ")
			line.Revision, line.Author, line.Date = line.MergedRevision, line.MergedAuthor, line.MergedDate
		} else {
			fmt.Fprint(cmd.stdout, "  ")
		}
	}
	rev := "-"
	if line.Revision.IsValid() {
		rev = fmt.Sprint(line.Revision)
	}
	if line.Author == "" {
		line.Author = "-"
	}
	fmt.Fprintf(cmd.stdout, "%6s %10.10s ", rev, line.Author)
	if verbose {
		date := "-"
		if !line.Date.IsZero() {
			date = line.Date.Local().Format("2006-01-02 15:04:05 -0700 (Mon, 02 Jan 2006)")
		}
		fmt.Fprint(cmd.stdout, date, " ")
		if merged {
			fmt.Fprintf(cmd.stdout, "%-14s ", line.MergedPath)
		}
	}
	_, err := fmt.Fprintln(cmd.stdout, strings.TrimRight(line.Line, "\r\n"))
	return err //nolint:wrapcheck // Blame stops with the exact writer error returned by its callback.
}

func diffExtensions(value string) (client.DiffOptions, error) {
	var o client.DiffOptions
	args := strings.Fields(value)
	for len(args) > 0 {
		arg := args[0]
		args = args[1:]
		switch arg {
		case "-w", "--ignore-all-space":
			o.IgnoreAllSpace = true
		case "-b", "--ignore-space-change":
			o.IgnoreSpaceChange = true
		case "--ignore-eol-style":
			o.IgnoreEOL = true
		case "-u":
		default:
			if !strings.HasPrefix(arg, "-U") {
				return o, svn.ErrInvalidDiffOption
			}
			n := arg[2:]
			if n == "" && len(args) > 0 {
				n = args[0]
				args = args[1:]
			}
			lines, err := strconv.ParseInt(n, 10, 32)
			if err != nil || lines < 0 {
				return o, svn.ErrInvalidDiffOption
			}
			o.ContextLines = int(lines)
			o.ContextSet = true
		}
	}
	return o, nil
}

type diffTool struct {
	external, extensions string
	internal             bool
}

func diffToolFlags(flags *flag.FlagSet) *diffTool {
	var tool diffTool
	flags.StringVar(&tool.extensions, "extensions", "", "diff options")
	flags.BoolVar(&tool.internal, "internal-diff", false, "use built-in diff")
	flags.StringVar(&tool.external, "diff-cmd", "", "external diff executable")
	return &tool
}

func (tool diffTool) options(cmd *command) (client.DiffOptions, error) {
	if tool.external != "" && !tool.internal {
		return client.DiffOptions{ExternalDiff: append([]string{tool.external}, strings.Fields(tool.extensions)...), ExternalStderr: cmd.stderr}, nil
	}
	return diffExtensions(tool.extensions)
}

func (cmd *command) diff(ctx context.Context, args []string) error {
	flags := newFlagSet("diff", cmd.stderr)
	depth := depthFlag(flags, svn.DepthInfinity)
	old := flags.String("old", "", "old source")
	newer := flags.String("new", "", "new source")
	var changes stringListFlag
	flags.Var(&changes, "change", "change number")
	xmlOutput := flags.Bool("xml", false, "output summary in XML")
	summarize := flags.Bool("summarize", false, "show only changed paths")
	revision := flags.String("revision", "", "revision range")
	flags.StringVar(revision, "r", "", "revision range")
	git := flags.Bool("git", false, "use git diff format")
	tool := diffToolFlags(flags)
	var opts client.DiffOptions
	var changelists stringListFlag
	flags.Var(&changelists, "changelist", "restrict to changelist")
	flags.BoolVar(&opts.Force, "force", false, "compare binary files as text")
	flags.BoolVar(&opts.NoticeAncestry, "notice-ancestry", false, "respect ancestry")
	flags.BoolVar(&opts.IgnoreProperties, "ignore-properties", false, "skip property differences")
	flags.BoolVar(&opts.PropertiesOnly, "properties-only", false, "only compare properties")
	flags.BoolVar(&opts.NoDiffAdded, "no-diff-added", false, "omit added text")
	flags.BoolVar(&opts.NoDiffDeleted, "no-diff-deleted", false, "omit deleted text")
	flags.BoolVar(&opts.PatchCompatible, "patch-compatible", false, "patch compatible")
	flags.BoolVar(&opts.ShowCopiesAsAdds, "show-copies-as-adds", false, "show copies as additions")
	if err := parseCommandFlags(flags, args); err != nil {
		return err
	}
	if err := cmd.configureDiff(args, tool, *xmlOutput, *summarize, &opts); err != nil {
		return err
	}
	opts.Depth, opts.Git, opts.Changelists = *depth, *git, changelists
	targets := defaultTargets(flags.Args())
	if err := cmd.client.ResolveRelativeTargets(ctx, targets); err != nil {
		return errctx.Wrap("resolve diff targets", err)
	}
	if len(targets) == 2 && *old == "" && *newer == "" && *revision == "" && len(changes) == 0 && (isURL(targets[0]) || isURL(targets[1])) {
		*old, *newer = targets[0], targets[1]
		targets = []string{"."}
	}
	if len(targets) == 2 && isURL(targets[0]) != isURL(targets[1]) {
		return &svn.Error{Code: svn.ErrIllegalTarget, Message: "Cannot mix repository and working copy targets"}
	}
	sources := diffSources{old: *old, newer: *newer}
	if err := sources.parseRevisions(*revision, changes); err != nil {
		return err
	}
	return cmd.diffTargets(ctx, targets, sources, opts, *summarize, *xmlOutput)
}

func (cmd *command) configureDiff(args []string, tool *diffTool, xmlOutput, summarize bool, opts *client.DiffOptions) error {
	if xmlOutput && !summarize {
		return &svn.Error{Code: svn.ErrCLArgParsingError, Message: "'--xml' option only valid with '--summarize' option"}
	}
	if summarize {
		for _, arg := range args {
			switch arg {
			case "--git", "--patch-compatible", "--show-copies-as-adds", "--internal-diff", "--no-diff-added", "--no-diff-deleted", "--force":
				return &svn.Error{Code: svn.ErrCLArgParsingError, Message: fmt.Sprintf("'%s' not valid with '--summarize' option", arg)}
			}
		}
	}
	x, err := tool.options(cmd)
	if err != nil {
		return err
	}
	if summarize && len(x.ExternalDiff) > 0 {
		return svn.ErrCLArgParsingError
	}
	opts.ExternalDiff, opts.ExternalStderr = x.ExternalDiff, x.ExternalStderr
	if !opts.Force {
		opts.Force, err = cmd.client.Callbacks.Config.GetBool("miscellany", "diff-ignore-content-type", false)
		if err != nil {
			return errctx.Wrap("read diff-ignore-content-type", err)
		}
	}
	opts.IgnoreEOL, opts.IgnoreSpaceChange, opts.IgnoreAllSpace = x.IgnoreEOL, x.IgnoreSpaceChange, x.IgnoreAllSpace
	opts.ContextLines, opts.ContextSet = x.ContextLines, x.ContextSet
	return nil
}

type diffSources struct {
	old, newer  string
	left, right svn.Revision
}

func (src *diffSources) parseRevisions(revision string, changes []string) error {
	var err error
	if src.old != "" {
		src.left, src.right, err = parseRevisionRange(revision)
	} else {
		src.left, src.right, err = parseDiffRevisions(revision)
	}
	if err != nil {
		return err
	}
	if len(changes) > 0 {
		ranges, parseErr := parseChangeRanges(changes)
		if parseErr != nil {
			return &svn.Error{Code: svn.ErrCLArgParsingError, Message: fmt.Sprintf("Syntax error in change argument '%s'", changes[0])}
		}
		if revision != "" || len(ranges) != 1 || src.old != "" {
			return svn.ErrCLArgParsingError
		}
		src.left, src.right = ranges[0].Start, ranges[0].End
	}
	if src.newer != "" && src.old == "" {
		return svn.ErrCLArgParsingError
	}
	return nil
}

func (src diffSources) pair(target string) (client.DiffTarget, client.DiffTarget, error) {
	left := client.DiffTarget{Target: target, Revision: src.left}
	right := client.DiffTarget{Target: target, Revision: src.right}
	if isURL(target) && right.Revision.Kind == svn.RevisionWorking {
		right.Revision.Kind = svn.RevisionHead
	}
	if src.old == "" {
		return left, right, nil
	}
	if isURL(target) || filepath.IsAbs(target) {
		return left, right, svn.ErrCLArgParsingError
	}
	left, err := client.DiffSource(src.old, target, left.Revision, src.newer != "")
	if err != nil {
		return left, right, errctx.Wrap("resolve old diff source", err)
	}
	right, err = client.DiffSource(firstNonempty(src.newer, src.old), target, right.Revision, true)
	return left, right, errctx.Wrap("resolve new diff source", err)
}

func (cmd *command) diffTargets(ctx context.Context, targets []string, sources diffSources, opts client.DiffOptions, summarize, xmlOutput bool) error {
	var result diffSummaryXML
	for _, target := range targets {
		left, right, err := sources.pair(target)
		if err != nil {
			return err
		}
		if !summarize {
			if err = cmd.client.Diff(ctx, left, right, cmd.stdout, opts); err != nil {
				return errctx.Wrap("diff targets", err)
			}
			continue
		}
		err = cmd.client.DiffSummarize(ctx, left, right, opts, func(summary client.DiffSummary) error {
			return cmd.printDiffSummary(left.Target, right.Target, summary, xmlOutput, &result)
		})
		if err != nil {
			return errctx.Wrap("summarize differences", err)
		}
	}
	if xmlOutput {
		return writeXML(cmd.stdout, result)
	}
	return nil
}

func (cmd *command) printDiffSummary(left, right string, summary client.DiffSummary, xmlOutput bool, result *diffSummaryXML) error {
	name := summary.Path
	if isURL(left) && isURL(right) {
		root, _, err := client.SplitPegTarget(left)
		if err != nil {
			return errctx.Wrap("parse diff summary root", err)
		}
		name = svnpath.URIJoin(root, summary.Path)
	}
	if xmlOutput {
		result.Paths = append(result.Paths, diffSummaryXMLPath{Kind: summary.Kind.String(), Item: diffItem(summary.NodeStatus, summary.TextModified), Props: propsItem(summary.PropertiesChanged), Path: name})
	} else {
		prop := ' '
		if summary.PropertiesChanged {
			prop = 'M'
		}
		item := summary.NodeStatus
		if item == 'M' && !summary.TextModified {
			item = ' '
		}
		fmt.Fprintf(cmd.stdout, "%c%c      %s\n", item, prop, name)
	}
	return nil
}

func parseRevisionRanges(value string) ([]svn.RevisionRange, error) {
	if value == "" {
		return nil, nil
	}
	var ranges []svn.RevisionRange
	for _, item := range strings.Split(value, ",") {
		start, end, err := parseRevisionRange(item)
		if err != nil {
			return nil, err
		}
		if !strings.Contains(item, ":") {
			end = start
		}
		ranges = append(ranges, svn.RevisionRange{Start: start, End: end})
	}
	return ranges, nil
}

func parseRevisionRange(value string) (svn.Revision, svn.Revision, error) {
	if value == "" {
		return svn.Revision{}, svn.Revision{}, nil
	}
	parts := strings.SplitN(value, ":", 2)
	start, err := svn.ParseRevision(parts[0])
	if err != nil {
		return svn.Revision{}, svn.Revision{}, errctx.Wrap("parse start revision", err)
	}
	if len(parts) == 1 {
		return start, svn.Revision{}, nil
	}
	end, err := svn.ParseRevision(parts[1])
	return start, end, errctx.Wrap("parse end revision", err)
}

func parseDiffRevisions(value string) (svn.Revision, svn.Revision, error) {
	if value == "" {
		return svn.Revision{Kind: svn.RevisionBase}, svn.Revision{Kind: svn.RevisionWorking}, nil
	}
	start, end, err := parseRevisionRange(value)
	if err != nil {
		return svn.Revision{}, svn.Revision{}, err
	}
	if !strings.Contains(value, ":") {
		end = svn.Revision{Kind: svn.RevisionWorking}
	}
	return start, end, nil
}

type logXML struct {
	XMLName xml.Name      `xml:"log"`
	Entries []logXMLEntry `xml:"logentry"`
}

type logProperties struct {
	Properties []propertyXML `xml:"property"`
}

type logXMLEntry struct {
	XMLName      xml.Name       `xml:"logentry"`
	ReverseMerge *bool          `xml:"reverse-merge,attr,omitempty"`
	Children     []logXMLEntry  `xml:"logentry"`
	Revision     svn.Revnum     `xml:"revision,attr"`
	Author       string         `xml:"author,omitempty"`
	Date         string         `xml:"date,omitempty"`
	Paths        []logXMLPath   `xml:"paths>path,omitempty"`
	Message      *string        `xml:"msg,omitempty"`
	Revprops     *logProperties `xml:"revprops,omitempty"`
}

type logXMLPath struct {
	Action       string      `xml:"action,attr"`
	Kind         string      `xml:"kind,attr,omitempty"`
	TextMods     *string     `xml:"text-mods,attr,omitempty"`
	PropMods     *string     `xml:"prop-mods,attr,omitempty"`
	CopyfromPath string      `xml:"copyfrom-path,attr,omitempty"`
	CopyfromRev  *svn.Revnum `xml:"copyfrom-rev,attr,omitempty"`
	Path         string      `xml:",chardata"`
}

func makeLogXMLEntry(entry *svn.LogEntry, changedPaths, quiet bool) logXMLEntry {
	result := logXMLEntry{Revision: entry.Revision, Author: entry.Author, Date: formatXMLTime(entry.Date)}
	if _, present := entry.RevProps["svn:log"]; !quiet && (present || entry.Message != "") {
		message := escapeLogMessage(entry.Message)
		result.Message = &message
	}
	if changedPaths {
		for _, change := range entry.ChangedPaths {
			path := logXMLPath{Action: string(change.Action), Kind: change.NodeKind.String(), TextMods: tristateXML(change.TextModified), PropMods: tristateXML(change.PropsModified), CopyfromPath: change.CopyfromPath, Path: change.Path}
			if change.CopyfromPath != "" && change.CopyfromRev.IsValid() {
				revision := change.CopyfromRev
				path.CopyfromRev = &revision
			}
			result.Paths = append(result.Paths, path)
		}
	}
	return result
}

func escapeLogMessage(message string) string {
	// libsvn_subr/xml_escape.c: preserve control bytes as decimal escapes.
	var escaped strings.Builder
	start := 0
	for i, c := range message {
		if (c < 32 || c == 127) && c != '\n' && c != '\r' && c != '\t' {
			escaped.WriteString(message[start:i])
			fmt.Fprintf(&escaped, "?\\%03d", c)
			start = i + 1
		}
	}
	if start > 0 {
		escaped.WriteString(message[start:])
		message = escaped.String()
	}
	return message
}

func printLog(output io.Writer, entry *svn.LogEntry, verbose, quiet bool, parents ...svn.Revnum) {
	fmt.Fprintln(output, strings.Repeat("-", 72))
	lines := strings.Count(entry.Message, "\n") + 1
	author, date := entry.Author, "(no date)"
	if author == "" {
		author = "(no author)"
	}
	if !entry.Date.IsZero() {
		date = entry.Date.Local().Format("2006-01-02 15:04:05 -0700 (Mon, 02 Jan 2006)")
	}
	fmt.Fprintf(output, "r%d | %s | %s", entry.Revision, author, date)
	if !quiet {
		fmt.Fprintf(output, " | %d line", lines)
		if lines != 1 {
			fmt.Fprint(output, "s")
		}
	}
	fmt.Fprintln(output)
	if verbose && len(entry.ChangedPaths) != 0 {
		fmt.Fprintln(output, "Changed paths:")
		for _, change := range entry.ChangedPaths {
			fmt.Fprintf(output, "   %c %s", change.Action, change.Path)
			if change.CopyfromPath != "" && change.CopyfromRev.IsValid() {
				fmt.Fprintf(output, " (from %s:%d)", change.CopyfromPath, change.CopyfromRev)
			}
			fmt.Fprintln(output)
		}
	}
	if len(parents) > 0 {
		printLogParents(output, entry.SubtractiveMerge, parents)
	}
	if !quiet {
		fmt.Fprintf(output, "\n%s\n", entry.Message)
	}
}

func printLogParents(output io.Writer, reverse bool, parents []svn.Revnum) {
	if reverse {
		fmt.Fprint(output, "Reverse merged via:")
	} else {
		fmt.Fprint(output, "Merged via:")
	}
	for i, r := range parents {
		if i != 0 {
			fmt.Fprint(output, ",")
		}
		fmt.Fprintf(output, " r%d", r)
	}
	fmt.Fprintln(output)
}

type blameXML struct {
	XMLName xml.Name         `xml:"blame"`
	Targets []blameXMLTarget `xml:"target"`
}

type blameXMLTarget struct {
	Path    string          `xml:"path,attr"`
	Entries []blameXMLEntry `xml:"entry"`
}

type blameXMLEntry struct {
	LineNumber int       `xml:"line-number,attr"`
	Commit     commitXML `xml:"commit"`
}

type diffSummaryXML struct {
	XMLName xml.Name             `xml:"diff"`
	Paths   []diffSummaryXMLPath `xml:"paths>path"`
}

type diffSummaryXMLPath struct {
	Kind  string `xml:"kind,attr"`
	Item  string `xml:"item,attr"`
	Props string `xml:"props,attr"`
	Path  string `xml:",chardata"`
}

func diffItem(status byte, textModified bool) string {
	if !textModified {
		return "none"
	}
	switch status {
	case 'A':
		return "added"
	case 'D':
		return "deleted"
	case 'M':
		return "modified"
	case 'R':
		return "replaced"
	default:
		return "none"
	}
}

func propsItem(changed bool) string {
	if changed {
		return "modified"
	}
	return "none"
}

type propertiesXML struct {
	XMLName  xml.Name              `xml:"properties"`
	Targets  []propertiesXMLTarget `xml:"target"`
	Revision *revisionXML          `xml:"revprops,omitempty"`
}

type propertiesXMLTarget struct {
	Inherited  []propertyXML `xml:"inherited_property"`
	Path       string        `xml:"path,attr"`
	Properties []propertyXML `xml:"property"`
}

type propertyXML struct {
	Encoding string  `xml:"encoding,attr,omitempty"`
	Name     string  `xml:"name,attr"`
	Value    *string `xml:",chardata"`
}

func tristateXML(value svn.Tristate) *string {
	if value == svn.TristateUnknown {
		return nil
	}
	text := strconv.FormatBool(value == svn.TristateTrue)
	return &text
}

func sortedPropertyNames(properties svn.Props) []string {
	names := make([]string, 0, len(properties))
	for name := range properties {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
