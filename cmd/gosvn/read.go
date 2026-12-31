package main

import (
	"cmp"
	"context"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/otuschhoff/go-svn/client"
	"github.com/otuschhoff/go-svn/internal/svnutf"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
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
	cmd      *command
	options  client.LogOptions
	search   svnutf.LogSearch
	diff     client.DiffOptions
	revprops stringListFlag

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
	if err = l.setRevprops(); err != nil {
		return err
	}
	if err = l.checkTarget(targets); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	target := targets[0]
	err = cmd.client.Log(ctx, target, l.options, func(entry *svn.LogEntry) error {
		return l.entry(ctx, target, entry)
	})
	if err != nil {
		return errors.Join(err, l.writeXMLEntries())
	}
	for len(l.xmlFrames) > 1 {
		l.popXMLFrame()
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
	if len(l.xmlFrames) == 0 || len(l.xmlFrames[0].entries) == 0 {
		return nil
	}
	return writeXMLElements(l.cmd.stdout, l.xmlFrames[0].entries)
}

// svn checks conflicts before output modes and peg revisions. Only mode errors get a help hint.
func checkLogOptions(flags []string) error {
	set := make(map[string]bool)
	for _, f := range flags {
		name, _, _ := strings.Cut(strings.TrimPrefix(f, "--"), "=")
		set[name] = true
	}
	switch {
	case set["with-no-revprops"] && set["with-all-revprops"]:
		return svn.NewError(svn.ErrCLArgParsingError, "--with-all-revprops and --with-no-revprops are mutually exclusive")
	case set["with-no-revprops"] && set["with-revprop"]:
		return svn.NewError(svn.ErrCLArgParsingError, "--with-revprop and --with-no-revprops are mutually exclusive")
	case set["internal-diff"] && set["diff-cmd"]:
		return svn.NewError(svn.ErrCLArgParsingError, "--diff-cmd and --internal-diff are mutually exclusive")
	case set["xml"] && set["diff"]:
		return helpHint("log", svn.NewError(svn.ErrCLArgParsingError, "'diff' option is not supported in XML mode"))
	}
	for _, name := range []string{"with-all-revprops", "with-no-revprops", "with-revprop"} {
		if !set["xml"] && set[name] {
			return helpHint("log", svn.NewError(svn.ErrCLArgParsingError, "'"+name+"' option only valid in XML mode"))
		}
	}
	for _, name := range []string{"diff-cmd", "internal-diff", "extensions", "depth"} {
		if !set["diff"] && set[name] {
			return helpHint("log", svn.NewError(svn.ErrCLArgParsingError, "'"+name+"' option requires 'diff' option"))
		}
	}
	if set["revision"] && set["change"] {
		return svn.NewError(svn.ErrClientBadRevision, "-c and -r are mutually exclusive")
	}
	return nil
}

func parseOptionInt(value string) (int, error) {
	n, err := strconv.ParseInt(strings.TrimLeft(value, " \t\r\n\v\f"), 10, 32)
	if err != nil {
		message := fmt.Sprintf("Could not convert '%s' into a number", value)
		if errors.Is(err, strconv.ErrRange) {
			message = fmt.Sprintf("Number '%s' is out of range '[-2147483648, 2147483647]'", value)
		}
		return 0, svn.NewError(svn.ErrIncorrectParams, message)
	}
	return int(n), nil
}

func parseLogLimit(value string) (int, error) {
	n, err := parseOptionInt(value)
	if err != nil {
		return 0, svn.Wrap(svn.ErrCLArgParsingError, "Non-numeric limit argument given", err)
	}
	if n <= 0 {
		return 0, svn.NewError(svn.ErrIncorrectParams, "Argument to --limit must be positive")
	}
	return n, nil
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
	var changes, revisions stringListFlag
	flags.Var(&changes, "change", "changes")
	flags.Var(&l.revprops, "with-revprop", "revision property")
	flags.Func("search", "match log fields against a glob", func(s string) error { return l.search.Add(s, false) })
	flags.Func("search-and", "combine with the previous search pattern", func(s string) error { return l.search.Add(s, true) })
	flags.BoolVar(&l.xml, "xml", false, "output in XML")
	flags.BoolVar(&l.options.DiscoverChangedPaths, "verbose", false, "show changed paths")
	flags.BoolVar(&l.options.DiscoverChangedPaths, "v", false, "show changed paths")
	flags.BoolVar(&l.quiet, "quiet", false, "omit log messages")
	flags.BoolVar(&l.quiet, "q", false, "omit log messages")
	flags.BoolVar(&l.options.StopOnCopy, "stop-on-copy", false, "stop on copy")
	flags.Func("limit", "maximum entries", func(s string) error {
		var err error
		l.options.Limit, err = parseLogLimit(s)
		return err
	})
	flags.Var(&revisions, "revision", "revision ranges")
	flags.Var(&revisions, "r", "revision ranges")
	if err := flags.Parse(args); err != nil {
		return nil, nil, fmt.Errorf("parse log flags: %w", err)
	}
	var err error
	if l.options.Ranges, err = logRanges(revisions, changes); err != nil {
		return nil, nil, err
	}
	if l.diff, err = tool.options(cmd); err != nil {
		return nil, nil, err
	}
	l.diff.Depth, l.diff.NoDiffDeleted = *depth, true
	targets := defaultTargets(flags.Args())
	if isURL(targets[0]) {
		l.options.Paths = targets[1:]
		for i, p := range l.options.Paths {
			if filepath.IsAbs(p) || isURL(p) {
				return nil, nil, svn.NewError(svn.ErrCLArgParsingError, fmt.Sprintf("Only relative paths can be specified after a URL for 'svn log', but '%s' is not a relative path", p))
			}
			l.options.Paths[i] = svnpath.RelpathCanonicalize(filepath.ToSlash(p))
		}
	}
	return l, targets, nil
}

func logRanges(revisions, changes stringListFlag) ([]svn.RevisionRange, error) {
	if len(changes) == 0 {
		ranges := make([]svn.RevisionRange, len(revisions))
		for i, value := range revisions {
			r, err := svn.ParseRevisionRange(value)
			if err != nil {
				return nil, err
			}
			ranges[i] = r
		}
		return ranges, nil
	}
	ranges, err := parseChangeRanges(changes)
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

// Explicit XML property selection overrides -q, including for --search.
func (l *logRun) setRevprops() error {
	switch {
	case l.allProps:
		l.quiet = false
	case l.noProps:
		l.options.RevisionProperties = []string{}
		l.quiet = true
	case len(l.revprops) != 0:
		values := make(map[string]string, len(l.revprops))
		for _, pair := range l.revprops {
			name, value, _ := strings.Cut(pair, "=")
			values[name] = value
		}
		for _, value := range values {
			if value != "" {
				return svn.NewError(svn.ErrCLArgParsingError, "cannot assign with 'with-revprop' option (drop the '=')")
			}
		}
		l.options.RevisionProperties = slices.Sorted(maps.Keys(values))
		_, message := values[props.Log]
		l.quiet = !message
	}
	return nil
}

// Reject working-copy keywords in every URL range before a limit can hide one.
func (l *logRun) checkTarget(targets []string) error {
	if !isURL(targets[0]) {
		if len(targets) > 1 {
			return svn.NewError(svn.ErrUnsupportedFeature, "When specifying working copy paths, only one target may be given")
		}
		return nil
	}
	_, peg, err := client.SplitPegTarget(targets[0])
	if err != nil {
		return err
	}
	if isWCRevision(peg) || slices.ContainsFunc(l.options.Ranges, func(r svn.RevisionRange) bool {
		return isWCRevision(r.Start) || isWCRevision(r.End)
	}) {
		return svn.NewError(svn.ErrClientBadRevision, "PREV, BASE, or COMMITTED revision keywords are invalid for URL")
	}
	return nil
}

func isWCRevision(r svn.Revision) bool {
	return r.Kind == svn.RevisionBase || r.Kind == svn.RevisionPrevious || r.Kind == svn.RevisionCommitted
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
	if b.xml && b.verbose {
		return svn.NewError(svn.ErrCLArgParsingError, "'verbose' option invalid in XML mode")
	}
	if !b.xml && *incremental {
		return svn.NewError(svn.ErrCLArgParsingError, "'incremental' option only valid in XML mode")
	}
	opts := client.BlameOptions{Start: start, End: end, Force: *force, IncludeMerged: b.merged}
	opts.DiffOptions.IgnoreAllSpace, opts.DiffOptions.IgnoreEOL, opts.DiffOptions.IgnoreSpaceChange = x.IgnoreAllSpace, x.IgnoreEOL, x.IgnoreSpaceChange
	return b.run(ctx, flags.Args(), opts, b.xml && !*incremental)
}

func (b blameOutput) run(ctx context.Context, targets []string, opts client.BlameOptions, wrapped bool) error {
	if wrapped {
		if _, err := io.WriteString(b.cmd.stdout, xml.Header+"<blame>\n"); err != nil {
			return err
		}
	}
	missing := false
	for _, target := range targets {
		if err := ctx.Err(); err != nil {
			return err
		}
		found, err := b.target(ctx, target, opts)
		if err != nil {
			return err
		}
		missing = missing || !found
	}
	if wrapped {
		if _, err := io.WriteString(b.cmd.stdout, "</blame>\n"); err != nil {
			return err
		}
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
	if _, err := (targetRules{parsePeg: true, noWorking: true}).trimPeg(target); err != nil {
		return false, err
	}
	var result strings.Builder
	receive := b.print
	if b.xml {
		raw, _, err := client.SplitPegTarget(target)
		if err != nil {
			return false, err
		}
		result.WriteString("<target\n   path=\"")
		_, _ = xmlAttribute.WriteString(&result, xmlTargetPath(raw))
		result.WriteString("\">\n")
		receive = func(line client.BlameLine) error {
			b.writeXML(&result, line)
			return nil
		}
	}
	err := b.cmd.client.Blame(ctx, target, opts, receive)
	switch {
	case isURL(target) && errors.Is(err, svn.ErrClientBadRevision):
		return false, svn.NewError(svn.ErrClientBadRevision, invalidURLRevision)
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
	// svn's text formatter stops at the first NUL even with --force.
	text, _, _ := strings.Cut(line.Line, "\x00")
	_, err := fmt.Fprintln(out, strings.TrimRight(text, "\r\n"))
	return err
}

func diffExtensions(value string) (client.DiffOptions, error) {
	var o client.DiffOptions
	var pending string
	done := false
	for arg := range strings.FieldsSeq(value) {
		if pending != "" {
			pending = ""
			if err := setDiffContext(&o, arg); err != nil {
				return o, err
			}
			continue
		}
		if done || !strings.HasPrefix(arg, "-") {
			return o, svn.NewError(svn.ErrInvalidDiffOption, fmt.Sprintf("Invalid argument '%s' in diff options", arg))
		}
		if arg == "--" {
			done = true
			continue
		}
		var err error
		pending, err = parseDiffSwitch(&o, arg)
		if err != nil {
			return o, err
		}
	}
	if pending != "" {
		return o, diffOptionError("missing argument: " + pending)
	}
	return o, nil
}

// Return the option name if its argument must be read from the next word.
func parseDiffSwitch(o *client.DiffOptions, arg string) (string, error) {
	if strings.HasPrefix(arg, "--") {
		name, value, assigned := strings.Cut(arg, "=")
		switch name {
		case "--context":
			if !assigned {
				return name, nil
			}
			return "", setDiffContext(o, value)
		case "--ignore-all-space":
			o.IgnoreAllSpace = true
		case "--ignore-space-change":
			o.IgnoreSpaceChange = true
		case "--ignore-eol-style":
			o.IgnoreEOL = true
		case "--unified":
		default:
			return "", diffOptionError("invalid option: " + arg)
		}
		if assigned {
			return "", diffOptionError("erroneous argument: " + arg)
		}
		return "", nil
	}
	if arg == "-" {
		return "", diffOptionError("invalid option: ")
	}
	for i, opt := range arg[1:] {
		switch opt {
		case 'w':
			o.IgnoreAllSpace = true
		case 'b':
			o.IgnoreSpaceChange = true
		case 'u':
		case 'U':
			if i+2 == len(arg) {
				return "U", nil
			}
			return "", setDiffContext(o, arg[i+2:])
		default:
			return "", diffOptionError("invalid option character: " + string(opt))
		}
	}
	return "", nil
}

func setDiffContext(o *client.DiffOptions, value string) error {
	n, err := parseOptionInt(value)
	if err != nil {
		return err
	}
	o.ContextLines, o.ContextSet = max(0, n), n >= 0
	return nil
}

func diffOptionError(message string) error {
	return svn.Wrap(svn.ErrInvalidDiffOption, "Error in options to internal diff", svn.NewError(svn.ErrInvalidDiffOption, message+"\n"))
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
	if err := d.prepareOutput(flags, tool); err != nil {
		return err
	}
	return d.run(ctx, defaultTargets(flags.Args()), *revision, changes)
}

func (d *diffRun) run(ctx context.Context, targets []string, revision string, changes stringListFlag) error {
	pair := []string{d.old, d.newer}
	if err := d.cmd.client.ResolveRelativeTargets(ctx, pair); err != nil {
		return err
	}
	d.old, d.newer = pair[0], pair[1]
	if len(targets) == 2 && d.old == "" && d.newer == "" && revision == "" && len(changes) == 0 && (isURL(targets[0]) || isURL(targets[1])) {
		d.old, d.newer = targets[0], targets[1]
		targets = []string{"."}
	}
	if d.old == "" && !sameKind(targets) {
		cause := svn.NewError(svn.ErrIllegalTarget, "Cannot mix repository and working copy targets")
		message := fmt.Sprintf("'%s diff [-r N[:M]] [TARGET[@REV]...]' does not support mixed target types. Try using the --old and --new options or one of the shorthand invocations listed in '%[1]s help diff'.", programName())
		return svn.Wrap(svn.ErrCLArgParsingError, message, svn.Wrap(svn.ErrCLArgParsingError, "", cause))
	}
	if err := d.setRevisions(revision, changes); err != nil {
		return err
	}
	for _, target := range targets {
		if err := d.target(ctx, target); err != nil {
			return err
		}
	}
	if d.xml {
		_, err := io.WriteString(d.cmd.stdout, "</paths>\n</diff>\n")
		return err
	}
	return nil
}

func (d *diffRun) prepareOutput(flags *flag.FlagSet, tool *diffTool) error {
	if !d.summarize {
		if d.xml {
			return svn.NewError(svn.ErrCLArgParsingError, "'--xml' option only valid with '--summarize' option")
		}
		return d.setTool(tool)
	}
	// svn opens the XML document before checking summary options and targets.
	if d.xml {
		if _, err := io.WriteString(d.cmd.stdout, xml.Header+"<diff>\n<paths>\n"); err != nil {
			return err
		}
	}
	set := make(map[string]bool)
	flags.Visit(func(f *flag.Flag) { set[f.Name] = true })
	for _, name := range []string{"git", "patch-compatible", "show-copies-as-adds", "internal-diff", "diff-cmd", "no-diff-added", "no-diff-deleted", "force"} {
		if set[name] {
			return svn.NewError(svn.ErrCLArgParsingError, "'--"+name+"' not valid with '--summarize' option")
		}
	}
	return nil
}

func (d *diffRun) setTool(tool *diffTool) error {
	x, err := tool.options(d.cmd)
	if err != nil {
		return err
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
	var err error
	if d.left, d.right, err = parseRevisionRange(revision); err != nil {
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
		return svn.NewError(svn.ErrCLArgParsingError, "'--new' option only valid with '--old' option")
	}
	for _, source := range []string{d.old, d.newer} {
		if _, err := (targetRules{parsePeg: true, noWorking: true}).trimPeg(source); err != nil {
			return err
		}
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
	// Summary paths are anchored at the old target, even for URL-to-WC diffs.
	var root, local string
	leftURL, rightURL := isURL(left.Target), isURL(right.Target)
	if leftURL {
		root, _, err = client.SplitPegTarget(left.Target)
		if err != nil {
			return err
		}
		root = ra.SanitizeURL(svnpath.URICanonicalize(root))
	}
	options := d.options
	options.RequireSameRepository = leftURL != rightURL
	if leftURL && !rightURL {
		local, _, err = client.SplitPegTarget(right.Target)
		if err != nil {
			return err
		}
	}
	return d.cmd.client.DiffSummarize(ctx, left, right, options, func(summary client.DiffSummary) error {
		name := summary.Path
		if local != "" {
			rel, err := filepath.Rel(local, name)
			if err != nil {
				return fmt.Errorf("diff path: %w", err)
			}
			name = filepath.ToSlash(rel)
		}
		if root != "" {
			name = svnpath.URIJoin(root, name)
		}
		return d.printSummary(name, summary)
	})
}

func (d *diffRun) sources(target string) (client.DiffTarget, client.DiffTarget, error) {
	if d.old == "" {
		return d.singleSource(target)
	}
	if isURL(target) {
		return client.DiffTarget{}, client.DiffTarget{}, svn.NewError(svn.ErrCLArgParsingError, "Path '"+ra.SanitizeURL(target)+"' not relative to base URLs")
	}
	if filepath.IsAbs(target) {
		return client.DiffTarget{}, client.DiffTarget{}, svn.ErrCLArgParsingError
	}
	left, err := client.DiffSource(d.old, target, d.left, d.explicitNew)
	if err != nil {
		return left, client.DiffTarget{}, err
	}
	right, err := client.DiffSource(d.newer, target, d.right, true)
	return left, right, err
}

func (d *diffRun) singleSource(target string) (client.DiffTarget, client.DiffTarget, error) {
	left := client.DiffTarget{Target: target, Revision: d.left}
	right := client.DiffTarget{Target: target, Revision: d.right}
	remote := isURL(target)
	if !remote && left.Revision.Kind == svn.RevisionUnspecified {
		left.Revision.Kind = svn.RevisionBase
	}
	if !remote && right.Revision.Kind == svn.RevisionUnspecified {
		right.Revision.Kind = svn.RevisionWorking
	}
	if left.Revision.Kind == svn.RevisionBase && right.Revision.Kind == svn.RevisionWorking {
		// A local BASE-to-WORKING diff treats even a valid @REV as part of the filename.
		if strings.Contains(target, "@") {
			left.Target, right.Target = target+"@", target+"@"
		}
		return left, right, nil
	}
	if _, err := (targetRules{parsePeg: true, noWorking: true}).trimPeg(target); err != nil || !remote {
		return left, right, err
	}
	if d.left.Kind == svn.RevisionUnspecified {
		return left, right, svn.NewError(svn.ErrClientBadRevision, "Not all required revisions are specified")
	}
	_, peg, err := client.SplitPegTarget(target)
	if err != nil {
		return left, right, err
	}
	if isWCRevision(d.left) || isWCRevision(d.right) || isWCRevision(peg) {
		return left, right, svn.NewError(svn.ErrClientBadRevision, invalidURLRevision)
	}
	if right.Revision.Kind == svn.RevisionUnspecified {
		right.Revision.Kind = svn.RevisionHead
	}
	return left, right, nil
}

func (d *diffRun) printSummary(name string, summary client.DiffSummary) error {
	if d.xml {
		return writeXMLElements(d.cmd.stdout, diffSummaryXMLPath{Kind: summary.Kind.String(), Item: diffItem(summary.NodeStatus, summary.TextModified), Props: propsItem(summary.PropertiesChanged), Path: name})
	}
	prop := ' '
	if summary.PropertiesChanged {
		prop = 'M'
	}
	item := summary.NodeStatus
	if item == 'M' && !summary.TextModified {
		item = ' '
	}
	_, err := fmt.Fprintf(d.cmd.stdout, "%c%c      %s\n", item, prop, name)
	return err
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
		if end.Kind == svn.RevisionUnspecified {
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
	// A single revision leaves the other endpoint open, even when its date contains colons.
	if start, err := svn.ParseRevision(value); err == nil {
		return start, svn.Revision{}, nil
	}
	r, err := svn.ParseRevisionRange(value)
	return r.Start, r.End, err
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

type diffSummaryXMLPath struct {
	XMLName xml.Name `xml:"path"`
	Kind    string   `xml:"kind,attr"`
	Item    string   `xml:"item,attr"`
	Props   string   `xml:"props,attr"`
	Path    string   `xml:",chardata"`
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
	XMLName    xml.Name      `xml:"target"`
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
