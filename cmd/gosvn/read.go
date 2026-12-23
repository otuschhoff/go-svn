package main

import (
	"cmp"
	"context"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/otuschhoff/go-svn/client"
	"github.com/otuschhoff/go-svn/internal/svnutf"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

func (cmd *command) log(ctx context.Context, args []string) error {
	flags := newFlagSet("log", cmd.stderr)
	depth := depthFlag(flags, svn.DepthUnknown)
	showDiff := flags.Bool("diff", false, "include differences")
	tool := diffToolFlags(flags)
	merged := flags.Bool("use-merge-history", false, "include merged revisions")
	incremental := flags.Bool("incremental", false, "omit framing")
	allProps := flags.Bool("with-all-revprops", false, "include all revision properties")
	noProps := flags.Bool("with-no-revprops", false, "omit revision properties")
	var changes, revprops stringListFlag
	flags.Var(&changes, "change", "changes")
	flags.Var(&revprops, "with-revprop", "revision property")
	var search svnutf.LogSearch
	flags.Func("search", "match log fields against a glob", func(s string) error { return search.Add(s, false) })
	flags.Func("search-and", "combine with the previous search pattern", func(s string) error { return search.Add(s, true) })
	xmlOutput := flags.Bool("xml", false, "output in XML")
	verbose := flags.Bool("verbose", false, "show changed paths")
	flags.BoolVar(verbose, "v", false, "show changed paths")
	quiet := flags.Bool("quiet", false, "omit log messages")
	flags.BoolVar(quiet, "q", false, "omit log messages")
	stopOnCopy := flags.Bool("stop-on-copy", false, "stop on copy")
	limit := flags.Int("limit", 0, "maximum entries")
	flags.IntVar(limit, "l", 0, "maximum entries")
	var revisions stringListFlag
	flags.Var(&revisions, "revision", "revision ranges")
	flags.Var(&revisions, "r", "revision ranges")
	if err := flags.Parse(args); err != nil {
		return err
	}
	targets := flags.Args()
	if len(targets) == 0 {
		targets = []string{"."}
	}
	limitSet := false
	flags.Visit(func(fl *flag.Flag) {
		if fl.Name == "limit" || fl.Name == "l" {
			limitSet = true
		}
	})
	if limitSet && *limit <= 0 {
		return svn.NewError(svn.ErrIncorrectParams, "Argument to --limit must be positive")
	}
	ranges, err := parseRevisionRanges(strings.Join(revisions, ","))
	if err != nil {
		return err
	}
	if len(changes) > 0 {
		if len(revisions) > 0 {
			return svn.ErrCLArgParsingError
		}
		ranges, err = parseChangeRanges(changes)
		if err != nil {
			return err
		}
		for i, r := range ranges {
			if r.Start.Number < r.End.Number {
				ranges[i].Start.Number++
			} else {
				ranges[i].End.Number++
			}
		}
	}
	for _, name := range revprops {
		if strings.Contains(name, "=") {
			return svn.NewError(svn.ErrCLArgParsingError, "cannot assign with 'with-revprop' option (drop the '=')")
		}
		if !*xmlOutput {
			return svn.ErrCLArgParsingError
		}
	}
	if !*showDiff && *depth != svn.DepthUnknown {
		return svn.NewError(svn.ErrCLArgParsingError, "'depth' option requires 'diff' option")
	}
	if !*showDiff && (tool.external != "" || tool.internal || tool.extensions != "") {
		return svn.ErrCLArgParsingError
	}
	logDiff, err := tool.options(cmd)
	if err != nil {
		return err
	}
	logDiff.Depth, logDiff.NoDiffDeleted = *depth, true
	if *showDiff && *xmlOutput {
		return svn.ErrCLMutuallyExclusiveArgs
	}
	if (*allProps || *noProps) && (!*xmlOutput || len(revprops) > 0 || *allProps && *noProps) {
		return svn.ErrCLArgParsingError
	}
	if *noProps {
		revprops = stringListFlag{}
	}
	var paths []string
	if len(targets) > 1 {
		if !isURL(targets[0]) {
			return svn.NewError(svn.ErrCLArgParsingError, "When specifying working copy paths, only one target may be given")
		}
		paths = targets[1:]
		for _, p := range paths {
			if filepath.IsAbs(p) || isURL(p) {
				return svn.NewError(svn.ErrCLArgParsingError, fmt.Sprintf("Only relative paths can be specified after a URL for 'svn log', but '%s' is not a relative path", p))
			}
		}
		targets = targets[:1]
	}
	result := logXML{}
	printed := false
	var parents []svn.Revnum
	groups := []*[]logXMLEntry{&result.Entries}
	for _, target := range targets {
		err := cmd.client.Log(ctx, target, client.LogOptions{Paths: paths, IncludeMerged: *merged, Ranges: ranges, RevisionProperties: revprops, Limit: *limit, DiscoverChangedPaths: *verbose, StopOnCopy: *stopOnCopy}, func(entry *svn.LogEntry) error {
			if !entry.Revision.IsValid() {
				if len(parents) > 0 {
					parents = parents[:len(parents)-1]
					groups = groups[:len(groups)-1]
				}
				return nil
			}
			if entry.Revision == 0 && entry.Message == "" {
				return nil
			}
			slices.SortFunc(entry.ChangedPaths, func(i, j svn.ChangedPath) int { return cmp.Compare(i.Path, j.Path) })
			group := groups[len(groups)-1]
			if entry.HasChildren {
				defer func() { parents = append(parents, entry.Revision); groups = append(groups, group) }()
			}
			if !search.Match(entry, !*xmlOutput, *quiet) {
				return nil
			}
			if *xmlOutput {
				item := makeLogXMLEntry(entry, *verbose, *quiet)
				names := []string(revprops)
				if *allProps {
					names = sortedPropertyNames(entry.RevProps)
				}
				if len(names) > 0 || *noProps {
					if !*allProps && !slices.Contains(names, "svn:author") {
						item.Author = ""
					}
					if !*allProps && !slices.Contains(names, "svn:date") {
						item.Date = ""
					}
					if !*allProps && !slices.Contains(names, "svn:log") {
						item.Message = nil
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
				}
				if len(parents) > 0 {
					item.ReverseMerge = &entry.SubtractiveMerge
				}
				*group = append(*group, item)
				group = &(*group)[len(*group)-1].Children
			} else {
				printed = true
				printLog(cmd.stdout, entry, *verbose, *quiet, parents...)
				if *showDiff && entry.Revision > 0 {
					left := client.DiffTarget{Target: target, Revision: svn.Revision{Kind: svn.RevisionNumber, Number: entry.Revision - 1}}
					right := left
					right.Revision.Number++
					fmt.Fprintln(cmd.stdout)
					if err := cmd.client.Diff(ctx, left, right, cmd.stdout, logDiff); err != nil {
						return err
					}
					fmt.Fprintln(cmd.stdout)
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	if *xmlOutput {
		if *incremental {
			encoder := xml.NewEncoder(cmd.stdout)
			for _, entry := range result.Entries {
				if err := encoder.Encode(entry); err != nil {
					return err
				}
			}
			return encoder.Flush()
		}
		data, err := xml.MarshalIndent(result, "", "\t")
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(cmd.stdout, xml.Header+strings.ReplaceAll(string(data), "\t", ""))
		return err
	}
	if (printed || len(search) == 0) && !*incremental {
		fmt.Fprintln(cmd.stdout, strings.Repeat("-", 72))
	}
	return nil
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
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() == 0 {
		return errors.New("blame requires at least one target")
	}
	start, end, err := parseRevisionRange(*revision)
	if err != nil {
		return err
	}
	if err := cmd.client.ResolveRelativeTargets(ctx, flags.Args()); err != nil {
		return err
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
	if *xmlOutput && !*incremental {
		fmt.Fprint(cmd.stdout, xml.Header, "<blame>\n")
	}
	var missing bool
	for _, target := range flags.Args() {
		var result strings.Builder
		escape := func(s string) { _ = xml.EscapeText(&result, []byte(s)) }
		if *xmlOutput {
			raw, _, err := client.SplitPegTarget(target)
			if err != nil {
				return err
			}
			result.WriteString("<target\n   path=\"")
			escape(raw)
			result.WriteString("\">\n")
		}
		err := cmd.client.Blame(ctx, target, opts, func(line client.BlameLine) error {
			if *xmlOutput {
				fmt.Fprintf(&result, "<entry\n   line-number=\"%d\">\n", line.LineNumber)
				commit := func(r svn.Revnum, author, date string) {
					if !r.IsValid() {
						return
					}
					fmt.Fprintf(&result, "<commit\n   revision=\"%d\">\n", r)
					if author != "" {
						result.WriteString("<author>")
						escape(author)
						result.WriteString("</author>\n")
					}
					if date != "" {
						fmt.Fprintf(&result, "<date>%s</date>\n", date)
					}
					result.WriteString("</commit>\n")
				}
				commit(line.Revision, line.Author, formatXMLTime(line.Date))
				if *merged && line.MergedRevision.IsValid() {
					result.WriteString("<merged\n   path=\"")
					escape(line.MergedPath)
					result.WriteString("\">\n")
					commit(line.MergedRevision, line.MergedAuthor, formatXMLTime(line.MergedDate))
					result.WriteString("</merged>\n")
				}
				result.WriteString("</entry>\n")
				return nil
			}
			if *merged {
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
			if *verbose {
				date := "-"
				if !line.Date.IsZero() {
					date = line.Date.Local().Format("2006-01-02 15:04:05 -0700 (Mon, 02 Jan 2006)")
				}
				fmt.Fprint(cmd.stdout, date, " ")
				if *merged {
					fmt.Fprintf(cmd.stdout, "%-14s ", line.MergedPath)
				}
			}
			_, err := fmt.Fprintln(cmd.stdout, strings.TrimRight(line.Line, "\r\n"))
			return err
		})
		switch {
		case errors.Is(err, svn.ErrClientIsBinaryFile):
			fmt.Fprintf(cmd.stderr, "Skipping binary file (use --force to treat as text): '%s'\n", target)
		case errors.Is(err, svn.ErrWCPathNotFound), errors.Is(err, svn.ErrFSNotFile), errors.Is(err, svn.ErrFSNotFound):
			missing = true
			if errors.Is(err, svn.ErrWCPathNotFound) {
				fmt.Fprintf(cmd.stderr, "%s: warning: W155010: The node '%s' was not found.\n", diagnosticName(), target)
			} else {
				fmt.Fprintf(cmd.stderr, "%s: warning: W%06d: %v\n", diagnosticName(), errorCode(err), err)
			}
		case err != nil:
			return err
		case *xmlOutput:
			if _, err := fmt.Fprint(cmd.stdout, result.String(), "</target>\n"); err != nil {
				return err
			}
		}
	}
	if *xmlOutput && !*incremental {
		fmt.Fprintln(cmd.stdout, "</blame>")
	}
	if missing {
		return svn.NewError(svn.ErrIllegalTarget, "Could not perform blame on all targets because some targets don't exist")
	}
	return nil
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
	if err := cmd.client.ResolveRelativeTargets(ctx, targets); err != nil {
		return err
	}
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
		// libsvn_subr/xml_escape.c: preserve control bytes as decimal escapes.
		message := entry.Message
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

func printLog(output interface{ Write([]byte) (int, error) }, entry *svn.LogEntry, verbose, quiet bool, parents ...svn.Revnum) {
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
		if entry.SubtractiveMerge {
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
	if !quiet {
		fmt.Fprintf(output, "\n%s\n", entry.Message)
	}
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
