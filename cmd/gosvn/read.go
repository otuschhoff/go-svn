package main

import (
	"cmp"
	"context"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/otuschhoff/go-svn/client"
	"github.com/otuschhoff/go-svn/internal/svnutf"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

const (
	// separatorLine is the standard 72-hyphen Subversion CLI record divider.
	separatorLine = "------------------------------------------------------------------------"
	// blameMissingDate right-aligns "-" to len(cliLongDateLayout) (44 bytes).
	blameMissingDate = "                                           -"
)

// logXMLFrame accumulates nested merge-history XML entries by value so growing
// a sibling slice never invalidates an interior pointer to a parent's Children.
type logXMLFrame struct {
	parent    logXMLEntry
	hasParent bool
	entries   []logXMLEntry
}

// logRun holds the log options and the output state that entries share.
type logRun struct {
	cmd     *command
	options client.LogOptions
	search  svnutf.LogSearch
	diff    client.DiffOptions

	xml, incremental, quiet, showDiff, allProps, noProps bool

	parents   []svn.Revnum // the merges that contain the next entry
	xmlFrames []logXMLFrame
}

func (cmd *command) log(ctx context.Context, args []string) error {
	l, targets, err := cmd.parseLog(args)
	if err != nil {
		return err
	}
	if l.xml && !l.incremental {
		fmt.Fprint(cmd.stdout, xml.Header, "<log>\n")
	}
	for _, target := range targets {
		if err = ctx.Err(); err != nil {
			return err
		}
		err = cmd.client.Log(ctx, target, l.options, func(entry *svn.LogEntry) error {
			return l.entry(ctx, target, entry)
		})
		if err != nil {
			return errors.Join(err, l.writeXMLEntries())
		}
		l.parents = l.parents[:0]
		for len(l.xmlFrames) > 1 {
			l.popXMLFrame()
		}
	}
	if err = l.writeXMLEntries(); err != nil || l.incremental {
		return err
	}
	if l.xml {
		fmt.Fprintln(cmd.stdout, "</log>")
	} else {
		fmt.Fprintln(cmd.stdout, separatorLine)
	}
	return nil
}

func (l *logRun) writeXMLEntries() error {
	if len(l.xmlFrames[0].entries) == 0 {
		return nil
	}
	return writeXMLElements(l.cmd.stdout, l.xmlFrames[0].entries)
}

func (cmd *command) parseLog(args []string) (*logRun, []string, error) {
	l := &logRun{cmd: cmd, xmlFrames: []logXMLFrame{{}}}
	flags := newFlagSet("log", cmd.stderr)
	depth := depthFlag(flags, svn.DepthUnknown)
	flags.BoolVar(&l.showDiff, "diff", false, "include differences")
	tool := diffToolFlags(flags)
	flags.BoolVar(&l.options.IncludeMerged, "use-merge-history", false, "include merged revisions")
	flags.BoolVar(&l.incremental, "incremental", false, "omit framing")
	flags.BoolVar(&l.allProps, "with-all-revprops", false, "include all revision properties")
	flags.BoolVar(&l.noProps, "with-no-revprops", false, "omit revision properties")
	var changes, revprops, revisions stringListFlag
	flags.Var(&changes, "change", "changes")
	flags.Var(&revprops, "with-revprop", "revision property")
	flags.Func("search", "match log fields against a glob", func(s string) error { return l.search.Add(s, false) })
	flags.Func("search-and", "combine with the previous search pattern", func(s string) error { return l.search.Add(s, true) })
	flags.BoolVar(&l.xml, "xml", false, "output in XML")
	flags.BoolVar(&l.options.DiscoverChangedPaths, "verbose", false, "show changed paths")
	flags.BoolVar(&l.options.DiscoverChangedPaths, "v", false, "show changed paths")
	flags.BoolVar(&l.quiet, "quiet", false, "omit log messages")
	flags.BoolVar(&l.quiet, "q", false, "omit log messages")
	flags.BoolVar(&l.options.StopOnCopy, "stop-on-copy", false, "stop on copy")
	flags.IntVar(&l.options.Limit, "limit", 0, "maximum entries")
	flags.IntVar(&l.options.Limit, "l", 0, "maximum entries")
	flags.Var(&revisions, "revision", "revision ranges")
	flags.Var(&revisions, "r", "revision ranges")
	if err := flags.Parse(args); err != nil {
		return nil, nil, fmt.Errorf("parse log flags: %w", err)
	}
	limitSet := false
	flags.Visit(func(fl *flag.Flag) {
		limitSet = limitSet || fl.Name == "limit" || fl.Name == "l"
	})
	if limitSet && l.options.Limit <= 0 {
		return nil, nil, svn.NewError(svn.ErrIncorrectParams, "Argument to --limit must be positive")
	}
	var err error
	if l.options.Ranges, err = logRanges(revisions, changes); err != nil {
		return nil, nil, err
	}
	if err = l.setRevprops(revprops); err != nil {
		return nil, nil, err
	}
	if err = l.setDiff(*depth, tool); err != nil {
		return nil, nil, err
	}
	if l.allProps && !l.xml {
		return nil, nil, svn.NewError(svn.ErrCLArgParsingError, "'with-all-revprops' option only valid in XML mode")
	}
	if (l.allProps || l.noProps) && (!l.xml || len(revprops) > 0 || l.allProps && l.noProps) {
		return nil, nil, svn.ErrCLArgParsingError
	}
	targets, err := l.setPaths(defaultTargets(flags.Args()))
	return l, targets, err
}

func logRanges(revisions, changes stringListFlag) ([]svn.RevisionRange, error) {
	ranges, err := parseRevisionRanges(strings.Join(revisions, ","))
	if err != nil || len(changes) == 0 {
		return ranges, err
	}
	if len(revisions) > 0 {
		return nil, svn.NewError(svn.ErrClientBadRevision, "-c and -r are mutually exclusive")
	}
	ranges, err = parseChangeRanges(changes)
	if err != nil {
		return nil, err
	}
	for i, r := range ranges {
		if r.Start.Number < r.End.Number {
			ranges[i].Start.Number++
		} else {
			ranges[i].End.Number++
		}
	}
	return ranges, nil
}

func (l *logRun) setRevprops(names stringListFlag) error {
	for _, name := range names {
		if strings.Contains(name, "=") {
			return svn.NewError(svn.ErrCLArgParsingError, "cannot assign with 'with-revprop' option (drop the '=')")
		}
		if !l.xml {
			return svn.ErrCLArgParsingError
		}
	}
	l.options.RevisionProperties = names
	if l.noProps {
		l.options.RevisionProperties = []string{}
	}
	return nil
}

func (l *logRun) setDiff(depth svn.Depth, tool *diffTool) error {
	if !l.showDiff && depth != svn.DepthUnknown {
		return svn.NewError(svn.ErrCLArgParsingError, "'depth' option requires 'diff' option")
	}
	if !l.showDiff && tool.external != "" {
		return svn.NewError(svn.ErrCLArgParsingError, "'diff-cmd' option requires 'diff' option")
	}
	if !l.showDiff && (tool.internal || tool.extensions != "") {
		return svn.ErrCLArgParsingError
	}
	var err error
	if l.diff, err = tool.options(l.cmd); err != nil {
		return err
	}
	l.diff.Depth, l.diff.NoDiffDeleted = depth, true
	if l.showDiff && l.xml {
		return svn.NewError(svn.ErrCLArgParsingError, "'diff' option is not supported in XML mode")
	}
	return nil
}

// setPaths takes the relative paths that follow a URL and returns the remaining targets.
func (l *logRun) setPaths(targets []string) ([]string, error) {
	if len(targets) == 1 {
		return targets, nil
	}
	if !isURL(targets[0]) {
		return nil, svn.NewError(svn.ErrCLArgParsingError, "When specifying working copy paths, only one target may be given")
	}
	l.options.Paths = targets[1:]
	for _, p := range l.options.Paths {
		if filepath.IsAbs(p) || isURL(p) {
			return nil, svn.NewError(svn.ErrCLArgParsingError, fmt.Sprintf("Only relative paths can be specified after a URL for 'svn log', but '%s' is not a relative path", p))
		}
	}
	return targets[:1], nil
}

func (l *logRun) entry(ctx context.Context, target string, entry *svn.LogEntry) error {
	if !entry.Revision.IsValid() {
		if len(l.parents) > 0 {
			l.parents = l.parents[:len(l.parents)-1]
			l.popXMLFrame()
		}
		return nil
	}
	if entry.Revision == 0 && entry.Message == "" {
		return nil
	}
	// A server also sends the paths of merged revisions that it leaves out. Like svn, keep the last change of a path.
	slices.Reverse(entry.ChangedPaths)
	slices.SortStableFunc(entry.ChangedPaths, func(i, j svn.ChangedPath) int { return cmp.Compare(i.Path, j.Path) })
	entry.ChangedPaths = slices.CompactFunc(entry.ChangedPaths, func(i, j svn.ChangedPath) bool { return i.Path == j.Path })
	matched := l.search.Match(entry, !l.xml, l.quiet)
	if matched && !l.xml {
		if err := l.print(ctx, target, entry); err != nil {
			return err
		}
	}
	if l.xml {
		l.recordXMLEntry(entry, matched)
	}
	if entry.HasChildren {
		l.parents = append(l.parents, entry.Revision)
	}
	return nil
}

func (l *logRun) print(ctx context.Context, target string, entry *svn.LogEntry) error {
	out := l.cmd.stdout
	printLog(out, entry, l.options.DiscoverChangedPaths, l.quiet, l.parents...)
	if !l.showDiff || entry.Revision <= 0 {
		return nil
	}
	left := client.DiffTarget{Target: target, Revision: svn.Revision{Kind: svn.RevisionNumber, Number: entry.Revision - 1}}
	right := left
	right.Revision.Number++
	fmt.Fprintln(out)
	if err := l.cmd.client.Diff(ctx, left, right, out, l.diff); err != nil {
		return err
	}
	fmt.Fprintln(out)
	return nil
}

func (l *logRun) recordXMLEntry(entry *svn.LogEntry, matched bool) {
	if len(l.xmlFrames) == 0 {
		l.xmlFrames = []logXMLFrame{{}}
	}
	if !matched {
		if entry.HasChildren {
			l.xmlFrames = append(l.xmlFrames, logXMLFrame{})
		}
		return
	}
	item := makeLogXMLEntry(entry, l.options.DiscoverChangedPaths, l.quiet)
	l.selectRevprops(&item, entry)
	if len(l.parents) > 0 {
		item.ReverseMerge = &entry.SubtractiveMerge
	}
	if entry.HasChildren {
		l.xmlFrames = append(l.xmlFrames, logXMLFrame{parent: item, hasParent: true})
		return
	}
	top := &l.xmlFrames[len(l.xmlFrames)-1]
	top.entries = append(top.entries, item)
}

func (l *logRun) popXMLFrame() {
	if len(l.xmlFrames) <= 1 {
		return
	}
	top := l.xmlFrames[len(l.xmlFrames)-1]
	l.xmlFrames = l.xmlFrames[:len(l.xmlFrames)-1]
	dst := &l.xmlFrames[len(l.xmlFrames)-1].entries
	if top.hasParent {
		top.parent.Children = top.entries
		*dst = append(*dst, top.parent)
		return
	}
	*dst = append(*dst, top.entries...)
}

func (l *logRun) selectRevprops(item *logXMLEntry, entry *svn.LogEntry) {
	names := l.options.RevisionProperties
	if l.allProps {
		names = sortedPropertyNames(entry.RevProps)
	}
	if len(names) == 0 && !l.noProps {
		return
	}
	if !l.allProps && !slices.Contains(names, props.Author) {
		item.Author = ""
	}
	if !l.allProps && !slices.Contains(names, props.Date) {
		item.Date = ""
	}
	if !l.allProps && !slices.Contains(names, props.Log) {
		item.Message = nil
	}
	var properties []propertyXML
	for _, name := range names {
		if v, ok := entry.RevProps[name]; ok && name != props.Author && name != props.Date && name != props.Log {
			properties = append(properties, xmlProperty(name, v))
		}
	}
	if len(properties) > 0 {
		item.Revprops = &logProperties{properties}
	}
}

// blameOutput formats the lines of blame.
type blameOutput struct {
	cmd                  *command
	xml, merged, verbose bool
}

func (cmd *command) blame(ctx context.Context, args []string) error {
	b := blameOutput{cmd: cmd}
	flags := newFlagSet("blame", cmd.stderr)
	force := flags.Bool("force", false, "include binary files")
	flags.BoolVar(&b.merged, "use-merge-history", false, "include merged changes")
	incremental := flags.Bool("incremental", false, "omit XML wrapper")
	extensions := flags.String("extensions", "", "diff options")
	flags.BoolVar(&b.xml, "xml", false, "output in XML")
	flags.BoolVar(&b.verbose, "verbose", false, "show dates")
	flags.BoolVar(&b.verbose, "v", false, "show dates")
	revision := flags.String("revision", "", "revision range")
	flags.StringVar(revision, "r", "", "revision range")
	if err := flags.Parse(args); err != nil {
		return fmt.Errorf("parse blame flags: %w", err)
	}
	if flags.NArg() == 0 {
		return svn.ErrCLInsufficientArgs
	}
	start, end, err := blameRange(*revision)
	if err != nil {
		return err
	}
	x, err := diffExtensions(*extensions)
	if err != nil {
		return err
	}
	opts := client.BlameOptions{Start: start, End: end, Force: *force, IncludeMerged: b.merged}
	opts.DiffOptions.IgnoreAllSpace, opts.DiffOptions.IgnoreEOL, opts.DiffOptions.IgnoreSpaceChange = x.IgnoreAllSpace, x.IgnoreEOL, x.IgnoreSpaceChange
	if b.xml && !*incremental {
		fmt.Fprint(cmd.stdout, xml.Header, "<blame>\n")
	}
	missing := false
	for _, target := range flags.Args() {
		if err = ctx.Err(); err != nil {
			return err
		}
		found, err := b.target(ctx, target, opts)
		if err != nil {
			return err
		}
		missing = missing || !found
	}
	if b.xml && !*incremental {
		fmt.Fprintln(cmd.stdout, "</blame>")
	}
	if missing {
		return svn.NewError(svn.ErrIllegalTarget, "Could not perform blame on all targets because some targets don't exist")
	}
	return nil
}

// blameRange reads a single revision as the end of the range.
func blameRange(value string) (svn.Revision, svn.Revision, error) {
	start, end, err := parseRevisionRange(value)
	if end.Kind == svn.RevisionUnspecified {
		start, end = end, start
	}
	return start, end, err
}

// target reports false, after a warning, for a target that does not exist.
func (b blameOutput) target(ctx context.Context, target string, opts client.BlameOptions) (bool, error) {
	var result strings.Builder
	receive := b.print
	if b.xml {
		raw, _, err := client.SplitPegTarget(target)
		if err != nil {
			return false, err
		}
		result.WriteString("<target\n   path=\"")
		_, _ = xmlAttribute.WriteString(&result, raw)
		result.WriteString("\">\n")
		receive = func(line client.BlameLine) error {
			b.writeXML(&result, line)
			return nil
		}
	}
	err := b.cmd.client.Blame(ctx, target, opts, receive)
	switch {
	case errors.Is(err, svn.ErrClientIsBinaryFile):
		fmt.Fprintf(b.cmd.stderr, "Skipping binary file (use --force to treat as text): '%s'\n", target)
		return true, nil
	case errors.Is(err, svn.ErrWCPathNotFound):
		fmt.Fprintf(b.cmd.stderr, "%s: warning: W155010: %s\n", diagnosticName(), errorText(err))
		return false, nil
	case errors.Is(err, svn.ErrFSNotFile), errors.Is(err, svn.ErrFSNotFound):
		fmt.Fprintf(b.cmd.stderr, "%s: warning: W%06d: %s\n", diagnosticName(), errorCode(err), errorText(err))
		return false, nil
	case err == nil && b.xml:
		_, err = fmt.Fprint(b.cmd.stdout, result.String(), "</target>\n")
	}
	return true, err
}

func (b blameOutput) writeXML(result *strings.Builder, line client.BlameLine) {
	fmt.Fprintf(result, "<entry\n   line-number=\"%d\">\n", line.LineNumber)
	writeBlameCommit(result, line.Revision, line.Author, formatXMLTime(line.Date))
	if b.merged && line.MergedRevision.IsValid() {
		result.WriteString("<merged\n   path=\"")
		_, _ = xmlAttribute.WriteString(result, line.MergedPath)
		result.WriteString("\">\n")
		writeBlameCommit(result, line.MergedRevision, line.MergedAuthor, formatXMLTime(line.MergedDate))
		result.WriteString("</merged>\n")
	}
	result.WriteString("</entry>\n")
}

func writeBlameCommit(result *strings.Builder, r svn.Revnum, author, date string) {
	if !r.IsValid() {
		return
	}
	fmt.Fprintf(result, "<commit\n   revision=\"%d\">\n", r)
	if author != "" {
		result.WriteString("<author>")
		_, _ = xmlText.WriteString(result, author)
		result.WriteString("</author>\n")
	}
	if date != "" {
		fmt.Fprintf(result, "<date>%s</date>\n", date)
	}
	result.WriteString("</commit>\n")
}

func (b blameOutput) print(line client.BlameLine) error {
	out := b.cmd.stdout
	if b.merged {
		mark := "  "
		if line.Merged {
			mark = "G "
			line.Revision, line.Author, line.Date = line.MergedRevision, line.MergedAuthor, line.MergedDate
		}
		fmt.Fprint(out, mark)
	}
	rev := "-"
	if line.Revision.IsValid() {
		rev = fmt.Sprint(line.Revision)
	}
	if line.Author == "" {
		line.Author = "-"
	}
	fmt.Fprintf(out, "%6s %10.10s ", rev, line.Author)
	if b.verbose {
		date := blameMissingDate
		if !line.Date.IsZero() {
			date = line.Date.Local().Format(cliLongDateLayout)
		}
		fmt.Fprint(out, date, " ")
		if line.Merged {
			fmt.Fprintf(out, "%-14s ", line.MergedPath)
		}
	}
	_, err := fmt.Fprintln(out, strings.TrimRight(line.Line, "\r\n"))
	return err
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

// diffRun holds the diff options that apply to every target.
type diffRun struct {
	cmd            *command
	options        client.DiffOptions
	old, newer     string
	explicitNew    bool
	left, right    svn.Revision
	summarize, xml bool
	result         diffSummaryXML
}

func (cmd *command) diff(ctx context.Context, args []string) error {
	d := &diffRun{cmd: cmd}
	flags := newFlagSet("diff", cmd.stderr)
	depth := depthFlag(flags, svn.DepthInfinity)
	flags.StringVar(&d.old, "old", "", "old source")
	flags.StringVar(&d.newer, "new", "", "new source")
	var changes, changelists stringListFlag
	flags.Var(&changes, "change", "change number")
	flags.BoolVar(&d.xml, "xml", false, "output summary in XML")
	flags.BoolVar(&d.summarize, "summarize", false, "show only changed paths")
	revision := flags.String("revision", "", "revision range")
	flags.StringVar(revision, "r", "", "revision range")
	flags.BoolVar(&d.options.Git, "git", false, "use git diff format")
	tool := diffToolFlags(flags)
	flags.Var(&changelists, "changelist", "restrict to changelist")
	flags.BoolVar(&d.options.Force, "force", false, "compare binary files as text")
	flags.BoolVar(&d.options.NoticeAncestry, "notice-ancestry", false, "respect ancestry")
	flags.BoolVar(&d.options.IgnoreProperties, "ignore-properties", false, "skip property differences")
	flags.BoolVar(&d.options.PropertiesOnly, "properties-only", false, "only compare properties")
	flags.BoolVar(&d.options.NoDiffAdded, "no-diff-added", false, "omit added text")
	flags.BoolVar(&d.options.NoDiffDeleted, "no-diff-deleted", false, "omit deleted text")
	flags.BoolVar(&d.options.PatchCompatible, "patch-compatible", false, "patch compatible")
	flags.BoolVar(&d.options.ShowCopiesAsAdds, "show-copies-as-adds", false, "show copies as additions")
	if err := flags.Parse(args); err != nil {
		return fmt.Errorf("parse diff flags: %w", err)
	}
	d.options.Depth, d.options.Changelists = *depth, changelists
	if err := d.checkSummarize(args); err != nil {
		return err
	}
	if err := d.setTool(tool); err != nil {
		return err
	}
	targets := defaultTargets(flags.Args())
	pair := []string{d.old, d.newer}
	if err := cmd.client.ResolveRelativeTargets(ctx, pair); err != nil {
		return err
	}
	d.old, d.newer = pair[0], pair[1]
	if len(targets) == 2 && d.old == "" && d.newer == "" && *revision == "" && len(changes) == 0 && (isURL(targets[0]) || isURL(targets[1])) {
		d.old, d.newer = targets[0], targets[1]
		targets = []string{"."}
	}
	if len(targets) == 2 && isURL(targets[0]) != isURL(targets[1]) {
		return svn.NewError(svn.ErrIllegalTarget, "Cannot mix repository and working copy targets")
	}
	if err := d.setRevisions(*revision, changes); err != nil {
		return err
	}
	for _, target := range targets {
		if err := d.target(ctx, target); err != nil {
			return err
		}
	}
	if d.xml {
		return writeXML(cmd.stdout, d.result)
	}
	return nil
}

func (d *diffRun) checkSummarize(args []string) error {
	if d.xml && !d.summarize {
		return svn.NewError(svn.ErrCLArgParsingError, "'--xml' option only valid with '--summarize' option")
	}
	if !d.summarize {
		return nil
	}
	for _, arg := range args {
		switch arg {
		case "--git", "--patch-compatible", "--show-copies-as-adds", "--internal-diff", "--no-diff-added", "--no-diff-deleted", "--force":
			return svn.NewError(svn.ErrCLArgParsingError, fmt.Sprintf("'%s' not valid with '--summarize' option", arg))
		}
	}
	return nil
}

func (d *diffRun) setTool(tool *diffTool) error {
	x, err := tool.options(d.cmd)
	if err != nil {
		return err
	}
	if d.summarize && len(x.ExternalDiff) > 0 {
		return svn.ErrCLArgParsingError
	}
	opts := &d.options
	opts.ExternalDiff, opts.ExternalStderr = x.ExternalDiff, x.ExternalStderr
	if !opts.Force {
		opts.Force, err = d.cmd.client.Callbacks.Config.GetBool("miscellany", "diff-ignore-content-type", false)
		if err != nil {
			return err
		}
	}
	opts.IgnoreEOL, opts.IgnoreSpaceChange, opts.IgnoreAllSpace = x.IgnoreEOL, x.IgnoreSpaceChange, x.IgnoreAllSpace
	opts.ContextLines, opts.ContextSet = x.ContextLines, x.ContextSet
	return nil
}

// setRevisions also completes the sources, which decide how a revision range is read.
func (d *diffRun) setRevisions(revision string, changes stringListFlag) error {
	parse := parseDiffRevisions
	if d.old != "" {
		parse = parseRevisionRange
	}
	var err error
	if d.left, d.right, err = parse(revision); err != nil {
		return err
	}
	if len(changes) > 0 {
		ranges, err := parseChangeRanges(changes)
		if err != nil {
			return svn.NewError(svn.ErrCLArgParsingError, fmt.Sprintf("Syntax error in change argument '%s'", changes[0]))
		}
		if revision != "" || len(ranges) != 1 || d.old != "" {
			return svn.ErrCLArgParsingError
		}
		d.left, d.right = ranges[0].Start, ranges[0].End
	}
	if d.newer != "" && d.old == "" {
		return svn.ErrCLArgParsingError
	}
	d.explicitNew = d.newer != ""
	if !d.explicitNew {
		d.newer = d.old
	}
	return nil
}

func (d *diffRun) target(ctx context.Context, target string) error {
	left, right, err := d.sources(target)
	if err != nil {
		return err
	}
	if !d.summarize {
		return d.cmd.client.Diff(ctx, left, right, d.cmd.stdout, d.options)
	}
	root := ""
	if isURL(left.Target) && isURL(right.Target) {
		root, _, err = client.SplitPegTarget(left.Target)
		if err != nil {
			return err
		}
	}
	return d.cmd.client.DiffSummarize(ctx, left, right, d.options, func(summary client.DiffSummary) error {
		name := summary.Path
		if root != "" {
			name = svnpath.URIJoin(root, name)
		}
		d.printSummary(name, summary)
		return nil
	})
}

func (d *diffRun) sources(target string) (client.DiffTarget, client.DiffTarget, error) {
	left := client.DiffTarget{Target: target, Revision: d.left}
	right := client.DiffTarget{Target: target, Revision: d.right}
	if isURL(target) && right.Revision.Kind == svn.RevisionWorking {
		right.Revision.Kind = svn.RevisionHead
	}
	if d.old == "" {
		return left, right, nil
	}
	if isURL(target) || filepath.IsAbs(target) {
		return left, right, svn.ErrCLArgParsingError
	}
	left, err := client.DiffSource(d.old, target, left.Revision, d.explicitNew)
	if err != nil {
		return left, right, err
	}
	right, err = client.DiffSource(d.newer, target, right.Revision, true)
	return left, right, err
}

func (d *diffRun) printSummary(name string, summary client.DiffSummary) {
	if d.xml {
		d.result.Paths = append(d.result.Paths, diffSummaryXMLPath{Kind: summary.Kind.String(), Item: diffItem(summary.NodeStatus, summary.TextModified), Props: propsItem(summary.PropertiesChanged), Path: name})
		return
	}
	prop := ' '
	if summary.PropertiesChanged {
		prop = 'M'
	}
	item := summary.NodeStatus
	if item == 'M' && !summary.TextModified {
		item = ' '
	}
	fmt.Fprintf(d.cmd.stdout, "%c%c      %s\n", item, prop, name)
}

func parseRevisionRanges(value string) ([]svn.RevisionRange, error) {
	if value == "" {
		return nil, nil
	}
	var ranges []svn.RevisionRange
	for item := range strings.SplitSeq(value, ",") {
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
		return svn.Revision{}, svn.Revision{}, err
	}
	if len(parts) == 1 {
		return start, svn.Revision{}, nil
	}
	end, err := svn.ParseRevision(parts[1])
	return start, end, err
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

type logProperties struct {
	Properties []propertyXML `xml:"property"`
}

type logXMLEntry struct {
	XMLName      xml.Name       `xml:"logentry"`
	ReverseMerge *bool          `xml:"reverse-merge,attr,omitempty"`
	Revision     svn.Revnum     `xml:"revision,attr"`
	Author       string         `xml:"author,omitempty"`
	Date         string         `xml:"date,omitempty"`
	Paths        *logXMLPaths   `xml:"paths,omitempty"`
	Message      *string        `xml:"msg,omitempty"`
	Revprops     *logProperties `xml:"revprops,omitempty"`
	Children     []logXMLEntry  `xml:"logentry"`
}

type logXMLPaths struct {
	Paths []logXMLPath `xml:"path"`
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
	if _, present := entry.RevProps[props.Log]; !quiet && (present || entry.Message != "") {
		message := escapeLogMessage(entry.Message)
		result.Message = &message
	}
	if changedPaths && len(entry.ChangedPaths) > 0 {
		result.Paths = new(logXMLPaths)
		for _, change := range entry.ChangedPaths {
			path := logXMLPath{Action: string(change.Action), Kind: change.NodeKind.String(), TextMods: tristateXML(change.TextModified), PropMods: tristateXML(change.PropsModified), CopyfromPath: change.CopyfromPath, Path: change.Path}
			if change.CopyfromPath != "" && change.CopyfromRev.IsValid() {
				revision := change.CopyfromRev
				path.CopyfromRev = &revision
			}
			result.Paths.Paths = append(result.Paths.Paths, path)
		}
	}
	return result
}

// Ported from libsvn_subr/xml_escape.c: preserve control bytes as decimal escapes.
func escapeLogMessage(message string) string {
	var escaped strings.Builder
	start := 0
	for i, c := range message {
		if (c < 32 || c == 127) && c != '\n' && c != '\r' && c != '\t' {
			escaped.WriteString(message[start:i])
			fmt.Fprintf(&escaped, "?\\%03d", c)
			start = i + 1
		}
	}
	escaped.WriteString(message[start:])
	return escaped.String()
}

func printLog(output interface{ Write([]byte) (int, error) }, entry *svn.LogEntry, verbose, quiet bool, parents ...svn.Revnum) {
	fmt.Fprintln(output, separatorLine)
	lines := strings.Count(entry.Message, "\n") + 1
	author, date := entry.Author, "(no date)"
	if author == "" {
		author = "(no author)"
	}
	if !entry.Date.IsZero() {
		date = entry.Date.Local().Format(cliLongDateLayout)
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
		printChangedPaths(output, entry.ChangedPaths)
	}
	if len(parents) > 0 {
		printMergeParents(output, entry.SubtractiveMerge, parents)
	}
	if !quiet {
		fmt.Fprintf(output, "\n%s\n", entry.Message)
	}
}

func printChangedPaths(output io.Writer, changes []svn.ChangedPath) {
	fmt.Fprintln(output, "Changed paths:")
	for _, change := range changes {
		fmt.Fprintf(output, "   %c %s", change.Action, change.Path)
		if change.CopyfromPath != "" && change.CopyfromRev.IsValid() {
			fmt.Fprintf(output, " (from %s:%d)", change.CopyfromPath, change.CopyfromRev)
		}
		fmt.Fprintln(output)
	}
}

func printMergeParents(output io.Writer, reverse bool, parents []svn.Revnum) {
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
	slices.Sort(names)
	return names
}
