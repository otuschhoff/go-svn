package main

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/otuschhoff/go-svn/client"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/wc"
)

type infoFlags struct {
	viewspec         string
	human            bool
	incremental      bool
	depth            svn.Depth
	includeExternals bool
	changelists      stringListFlag
	item             string
	raw              bool
	xmlOutput        bool
	revision         string
	targets          []string
}

func (cmd *command) info(ctx context.Context, args []string) error {
	opts, err := cmd.parseInfoFlags(args)
	if err != nil {
		return err
	}
	if err = cmd.client.ResolveRelativeTargets(ctx, opts.targets); err != nil {
		return fmt.Errorf("resolve targets: %w", err)
	}
	if opts.viewspec != "" {
		return cmd.viewspec(ctx, opts.targets, opts.viewspec)
	}
	multiple := len(opts.targets) > 1 || opts.depth > svn.DepthEmpty
	if err = validateInfoFlags(opts, multiple); err != nil {
		return err
	}
	parsedRevision, err := parseRevision(opts.revision)
	if err != nil {
		return err
	}
	missing := false
	entries := make([]infoXMLEntry, 0, len(opts.targets))
	for _, target := range opts.targets {
		notFound, targetErr := cmd.runInfoTarget(ctx, target, parsedRevision, opts, multiple, &entries)
		if targetErr != nil {
			return targetErr
		}
		missing = missing || notFound
	}
	if err = cmd.flushInfoXML(opts, entries); err != nil {
		return err
	}
	if missing {
		return fmt.Errorf("%w", svn.NewError(svn.ErrIllegalTarget, "Could not display info for all targets because some targets don't exist"))
	}
	return nil
}

func (cmd *command) parseInfoFlags(args []string) (infoFlags, error) {
	flags := newFlagSet("info", cmd.stderr)
	var opts infoFlags
	flags.StringVar(&opts.viewspec, "x-viewspec", "", "working copy layout")
	flags.BoolVar(&opts.human, "human-readable", false, "show human-readable sizes")
	flags.BoolVar(&opts.incremental, "incremental", false, "omit XML wrapper")
	depth := depthFlag(flags, svn.DepthEmpty)
	flags.BoolVar(&opts.includeExternals, "include-externals", false, "visit external working copies")
	flags.Var(&opts.changelists, "changelist", "restrict to changelist")
	flags.StringVar(&opts.item, "show-item", "", "information field")
	flags.BoolVar(&opts.raw, "no-newline", false, "omit newline")
	flags.BoolVar(&opts.xmlOutput, "xml", false, "output in XML")
	flags.StringVar(&opts.revision, "revision", "", "operative revision")
	flags.StringVar(&opts.revision, "r", "", "operative revision")
	if err := flags.Parse(args); err != nil {
		return opts, fmt.Errorf("parse info flags: %w", err)
	}
	opts.depth = *depth
	opts.targets = flags.Args()
	if len(opts.targets) == 0 {
		opts.targets = []string{"."}
	}
	return opts, nil
}

func validateInfoFlags(opts infoFlags, multiple bool) error {
	if opts.xmlOutput && opts.item != "" {
		return fmt.Errorf("%w", svn.NewError(svn.ErrCLArgParsingError, "--show-item is not valid in --xml mode"))
	}
	if opts.incremental && !opts.xmlOutput {
		return fmt.Errorf("%w", svn.NewError(svn.ErrCLArgParsingError, "--incremental is only valid in --xml mode"))
	}
	if opts.raw && (opts.item == "" || multiple) {
		return fmt.Errorf("%w", svn.NewError(svn.ErrCLArgParsingError, "--no-newline is only available for single-target, non-recursive info operations"))
	}
	return nil
}

func (cmd *command) runInfoTarget(ctx context.Context, target string, rev svn.Revision, opts infoFlags, multiple bool, entries *[]infoXMLEntry) (bool, error) {
	err := cmd.client.WalkInfo(ctx, target, rev, opts.depth, opts.includeExternals, func(info *client.Info) error {
		return cmd.emitInfoEntry(info, opts, multiple, entries)
	})
	if errors.Is(err, svn.ErrWCPathNotFound) {
		abs, absErr := filepath.Abs(target)
		if absErr != nil {
			return false, fmt.Errorf("abs %s: %w", target, absErr)
		}
		fmt.Fprintf(cmd.stderr, "%s: warning: W155010: The node '%s' was not found.\n\n", diagnosticName(), abs)
		return true, nil
	}
	if errors.Is(err, svn.ErrFSNotFound) && isURL(target) {
		fmt.Fprintf(cmd.stderr, "%s: warning: W170000: %v\n\n", diagnosticName(), err)
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("info %s: %w", target, err)
	}
	return false, nil
}

func (cmd *command) emitInfoEntry(info *client.Info, opts infoFlags, multiple bool, entries *[]infoXMLEntry) error {
	if len(opts.changelists) != 0 && (info.WorkingCopy == nil || !slices.Contains(opts.changelists, info.WorkingCopy.Changelist)) {
		return nil
	}
	switch {
	case opts.item != "":
		return cmd.printInfoItem(info, opts, multiple)
	case opts.xmlOutput:
		*entries = append(*entries, makeInfoXMLEntry(info))
	default:
		printInfo(cmd.stdout, info, opts.human)
	}
	return nil
}

func (cmd *command) printInfoItem(info *client.Info, opts infoFlags, multiple bool) error {
	if opts.item == "repos-size" && (info.Kind != svn.NodeFile || info.Size < 0 && multiple) {
		return nil
	}
	value, err := infoItem(info, opts.item, opts.human)
	if err != nil {
		return err
	}
	if multiple {
		fmt.Fprintf(cmd.stdout, "%-10s %s\n", value, displayPath(info.Path))
		return nil
	}
	fmt.Fprint(cmd.stdout, value)
	if !opts.raw {
		fmt.Fprintln(cmd.stdout)
	}
	return nil
}

func (cmd *command) flushInfoXML(opts infoFlags, entries []infoXMLEntry) error {
	if opts.incremental {
		enc := xml.NewEncoder(cmd.stdout)
		for _, entry := range entries {
			if err := enc.EncodeElement(entry, xml.StartElement{Name: xml.Name{Local: "entry"}}); err != nil {
				return fmt.Errorf("encode info entry: %w", err)
			}
		}
		return nil
	}
	if opts.xmlOutput {
		return writeXML(cmd.stdout, infoXML{Entries: entries})
	}
	return nil
}

func infoSize(size int64, human bool) string {
	if !human {
		return fmt.Sprint(size)
	}
	value := float64(size)
	units := []string{"B", "KiB", "MiB", "GiB", "TiB", "PiB", "EiB"}
	for value >= 1000 && len(units) > 1 {
		value /= 1024
		units = units[1:]
	}
	if units[0] != "B" && value < 9.95 {
		return fmt.Sprintf("%.1f %s", value, units[0])
	}
	return fmt.Sprintf("%.0f %s", value, units[0])
}

func infoItem(i *client.Info, item string, human bool) (string, error) {
	switch item {
	case "kind":
		return i.Kind.String(), nil
	case "url":
		return i.URL, nil
	case "relative-url":
		return "^/" + strings.TrimPrefix(strings.TrimPrefix(i.URL, i.RepositoryRoot), "/"), nil
	case "repos-root-url":
		return i.RepositoryRoot, nil
	case "repos-uuid":
		return i.RepositoryUUID, nil
	case "repos-size":
		return infoReposSize(i, human)
	case "revision":
		return formatRevnumOrEmpty(i.Revision), nil
	case "last-changed-revision":
		return formatRevnumOrEmpty(i.ChangedRevision), nil
	case "last-changed-date":
		return formatXMLTime(i.ChangedDate), nil
	case "last-changed-author":
		return i.ChangedAuthor, nil
	case "schedule", "depth", "changelist", "wc-root", "wc-format", "wc-compatible-version", "store-pristine":
		return infoWCItem(i, item), nil
	default:
		return "", unknownInfoItemError(item)
	}
}

func infoReposSize(i *client.Info, human bool) (string, error) {
	if i.Size < 0 {
		return "", fmt.Errorf("%w", svn.NewError(svn.ErrUnsupportedFeature, fmt.Sprintf("can't show in-repository size of working copy file '%s'", displayPath(i.Path))))
	}
	if i.Kind == svn.NodeFile {
		return infoSize(i.Size, human), nil
	}
	return "", nil
}

func formatRevnumOrEmpty(rev svn.Revnum) string {
	if !rev.IsValid() {
		return ""
	}
	return fmt.Sprint(rev)
}

func infoWCItem(i *client.Info, item string) string {
	w := i.WorkingCopy
	if w == nil {
		return ""
	}
	switch item {
	case "store-pristine":
		return makeInfoXMLEntry(i).WC.Store
	case "schedule":
		return string(w.Schedule)
	case "depth":
		return w.Depth.String()
	case "changelist":
		return w.Changelist
	case "wc-root":
		return i.WorkingCopyRoot
	case "wc-compatible-version":
		return makeInfoXMLEntry(i).WC.Compatible
	default:
		return fmt.Sprint(i.WorkingCopyFormat)
	}
}

func unknownInfoItemError(item string) error {
	message := fmt.Sprintf("'%s' is not a valid value for --show-item", item)
	for _, candidate := range []string{"wc-root", "wc-format", "repos-size", "repos-uuid", "repos-root-url", "last-changed-author", "last-changed-date", "last-changed-revision"} {
		if strings.HasSuffix(candidate, "-"+item) {
			message += fmt.Sprintf("; did you mean '%s'?", candidate)
			break
		}
	}
	return fmt.Errorf("%w", svn.NewError(svn.ErrCLArgParsingError, message))
}

func (cmd *command) cat(ctx context.Context, args []string) error {
	flags := newFlagSet("cat", cmd.stderr)
	ignoreKeywords := flags.Bool("ignore-keywords", false, "do not expand keywords")
	revision := flags.String("revision", "", "operative revision")
	flags.StringVar(revision, "r", "", "operative revision")
	if err := flags.Parse(args); err != nil {
		return fmt.Errorf("parse cat flags: %w", err)
	}
	if flags.NArg() == 0 {
		return errors.New("cat requires at least one target")
	}
	parsedRevision, err := parseRevision(*revision)
	if err != nil {
		return err
	}
	var failure error
	for _, target := range flags.Args() {
		catErr := cmd.client.Cat(ctx, target, cmd.stdout, client.CatOptions{
			InfoOptions:    client.InfoOptions{Revision: parsedRevision},
			IgnoreKeywords: *ignoreKeywords,
		})
		reason, handled := catWarningReason(catErr)
		if catErr == nil {
			continue
		}
		if !handled {
			return fmt.Errorf("cat %s: %w", target, catErr)
		}
		if !cmd.global.quiet {
			fmt.Fprintf(cmd.stderr, "%s: warning: W%06d: %v\n", diagnosticName(), errorCode(catErr), catErr)
		}
		failure = fmt.Errorf("%w", svn.NewError(svn.ErrIllegalTarget, "Could not cat all targets because some targets "+reason))
	}
	return failure
}

func catWarningReason(err error) (string, bool) {
	switch {
	case errors.Is(err, svn.ErrClientIsDirectory):
		return "are directories", true
	case errors.Is(err, svn.ErrUnversionedResource):
		return "are not versioned", true
	case errors.Is(err, svn.ErrFSNotFound), errors.Is(err, svn.ErrEntryNotFound):
		return "don't exist", true
	default:
		return "", false
	}
}

type listFlags struct {
	human       bool
	incremental bool
	include     bool
	patterns    []string
	xmlOutput   bool
	verbose     bool
	revision    string
	depth       svn.Depth
	targets     []string
}

func (cmd *command) list(ctx context.Context, args []string) error {
	opts, err := cmd.parseListFlags(args)
	if err != nil {
		return err
	}
	parsedRevision, err := parseRevision(opts.revision)
	if err != nil {
		return err
	}
	if err = cmd.client.ResolveRelativeTargets(ctx, opts.targets); err != nil {
		return fmt.Errorf("resolve targets: %w", err)
	}
	if err = validateListFlags(opts); err != nil {
		return err
	}
	result := listXML{}
	missing := false
	for _, target := range opts.targets {
		list, notFound, targetErr := cmd.runListTarget(ctx, target, parsedRevision, opts)
		if targetErr != nil {
			return targetErr
		}
		if notFound {
			missing = true
			continue
		}
		result.Lists = append(result.Lists, list)
	}
	if opts.xmlOutput {
		if err = writeListXML(cmd.stdout, result, opts.incremental); err != nil {
			return err
		}
	}
	if missing {
		return fmt.Errorf("%w", svn.NewError(svn.ErrIllegalTarget, "Could not list all targets because some targets don't exist"))
	}
	return nil
}

func (cmd *command) parseListFlags(args []string) (listFlags, error) {
	flags := newFlagSet("list", cmd.stderr)
	var opts listFlags
	flags.BoolVar(&opts.human, "human-readable", false, "show human-readable sizes")
	flags.BoolVar(&opts.incremental, "incremental", false, "omit XML wrapper")
	flags.BoolVar(&opts.include, "include-externals", false, "list externals")
	flags.Func("search", "match entry names against a glob", func(pattern string) error {
		// svn/list-cmd.c:452-457 uses substring matching on Windows.
		if runtime.GOOS == "windows" {
			pattern = "*" + pattern + "*"
		}
		opts.patterns = append(opts.patterns, pattern)
		return nil
	})
	flags.BoolVar(&opts.xmlOutput, "xml", false, "output in XML")
	flags.BoolVar(&opts.verbose, "verbose", false, "show detailed information")
	flags.BoolVar(&opts.verbose, "v", false, "show detailed information")
	flags.StringVar(&opts.revision, "revision", "", "operative revision")
	depth := depthFlag(flags, svn.DepthImmediates)
	if err := flags.Parse(args); err != nil {
		return opts, fmt.Errorf("parse list flags: %w", err)
	}
	opts.depth = *depth
	opts.targets = flags.Args()
	if len(opts.targets) == 0 {
		opts.targets = []string{"."}
	}
	return opts, nil
}

func validateListFlags(opts listFlags) error {
	if opts.incremental && !opts.xmlOutput {
		return fmt.Errorf("%w", svn.NewError(svn.ErrCLArgParsingError, "--incremental is only valid in --xml mode"))
	}
	if opts.xmlOutput && opts.verbose {
		return fmt.Errorf("%w", svn.NewError(svn.ErrCLArgParsingError, "--verbose is not valid in --xml mode"))
	}
	if opts.xmlOutput && opts.human {
		return fmt.Errorf("%w", svn.NewError(svn.ErrCLArgParsingError, "--human-readable is not valid in --xml mode"))
	}
	return nil
}

func (cmd *command) runListTarget(ctx context.Context, target string, rev svn.Revision, opts listFlags) (listXMLList, bool, error) {
	authorWidth, maxAuthorWidth, sizeWidth := 8, 16, 10
	if opts.human {
		authorWidth, maxAuthorWidth, sizeWidth = 14, 22, 4
	}
	list := listXMLList{Path: target}
	var parent, external string
	listOpts := client.ListOptions{
		IncludeExternals: opts.include,
		FetchLocks:       opts.verbose,
		Patterns:         opts.patterns,
		InfoOptions:      client.InfoOptions{Revision: rev},
		Depth:            opts.depth,
	}
	err := cmd.client.List(ctx, target, listOpts, func(entry client.ListEntry) error {
		cmd.handleListExternalHeader(entry, opts.xmlOutput, &parent, &external, &list)
		cmd.emitListEntry(entry, opts, &list, &authorWidth, maxAuthorWidth, sizeWidth)
		return nil
	})
	if errors.Is(err, svn.ErrWCPathNotFound) || errors.Is(err, svn.ErrFSNotFound) {
		fmt.Fprintf(cmd.stderr, "%s: warning: W%06d: %v\n", diagnosticName(), errorCode(err), err)
		return list, true, nil
	}
	if err != nil {
		return list, false, fmt.Errorf("list %s: %w", target, err)
	}
	return list, false, nil
}

func (cmd *command) handleListExternalHeader(entry client.ListEntry, xmlOutput bool, parent, external *string, list *listXMLList) {
	if entry.ExternalTarget == "" || (*parent == entry.ExternalParentURL && *external == entry.ExternalTarget) {
		return
	}
	*parent, *external = entry.ExternalParentURL, entry.ExternalTarget
	if xmlOutput {
		list.Externals = append(list.Externals, listXMLExternal{Parent: *parent, Target: *external})
		return
	}
	fmt.Fprintf(cmd.stdout, "Listing external '%s' defined on '%s':\n", *external, *parent)
}

func (cmd *command) emitListEntry(entry client.ListEntry, opts listFlags, list *listXMLList, authorWidth *int, maxAuthorWidth, sizeWidth int) {
	switch {
	case opts.xmlOutput && entry.ExternalTarget != "":
		group := &list.Externals[len(list.Externals)-1]
		group.Entries = append(group.Entries, makeListXMLEntry(entry))
	case opts.xmlOutput:
		list.Entries = append(list.Entries, makeListXMLEntry(entry))
	case opts.verbose:
		cmd.printVerboseListEntry(entry, opts.human, authorWidth, maxAuthorWidth, sizeWidth)
	default:
		fmt.Fprintln(cmd.stdout, displayListPath(entry))
	}
}

func (cmd *command) printVerboseListEntry(entry client.ListEntry, human bool, authorWidth *int, maxAuthorWidth, sizeWidth int) {
	lock, size := " ", ""
	if entry.Lock != nil {
		lock = "O"
	}
	if entry.Entry.Kind == svn.NodeFile {
		size = infoSize(entry.Entry.Size, human)
		if human {
			n, unit, _ := strings.Cut(size, " ")
			size = n + unit[:1]
		}
	}
	author := firstNonempty(entry.Entry.LastAuthor, " ? ")
	*authorWidth = min(max(*authorWidth, len(author)), maxAuthorWidth)
	fmt.Fprintf(cmd.stdout, "%7d %-*.*s %s %*s %12s %s\n", entry.Entry.CreatedRev, *authorWidth, *authorWidth, author, lock, sizeWidth, size, formatHumanTime(entry.Entry.Time), displayListPath(entry))
}

func writeXML(output io.Writer, value any) error {
	if _, err := io.WriteString(output, "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n"); err != nil {
		return fmt.Errorf("write xml header: %w", err)
	}
	encoder := xml.NewEncoder(output)
	encoder.Indent("", "  ")
	if err := encoder.Encode(value); err != nil {
		return fmt.Errorf("encode xml: %w", err)
	}
	if err := encoder.Flush(); err != nil {
		return fmt.Errorf("flush xml: %w", err)
	}
	return nil
}

type infoXML struct {
	XMLName xml.Name       `xml:"info"`
	Entries []infoXMLEntry `xml:"entry"`
}

type infoXMLEntry struct {
	Path       string            `xml:"path,attr"`
	Kind       string            `xml:"kind,attr"`
	Revision   string            `xml:"revision,attr"`
	Size       *int64            `xml:"size,attr,omitempty"`
	URL        string            `xml:"url,omitempty"`
	Relative   string            `xml:"relative-url,omitempty"`
	Repository repositoryXML     `xml:"repository"`
	WC         *infoWCXML        `xml:"wc-info,omitempty"`
	Commit     *commitXML        `xml:"commit,omitempty"`
	Lock       *statusLockXML    `xml:"lock,omitempty"`
	Tree       *infoConflictXML  `xml:"tree-conflict,omitempty"`
	Conflicts  []infoConflictXML `xml:"conflict,omitempty"`
}

type infoConflictXML struct {
	Type      string           `xml:"type,attr,omitempty"`
	Victim    string           `xml:"victim,attr,omitempty"`
	Kind      string           `xml:"kind,attr,omitempty"`
	Operation string           `xml:"operation,attr"`
	Action    string           `xml:"action,attr,omitempty"`
	Reason    string           `xml:"reason,attr,omitempty"`
	Versions  []infoVersionXML `xml:"version"`
	Old       string           `xml:"prev-base-file,omitempty"`
	Working   string           `xml:"prev-wc-file,omitempty"`
	New       string           `xml:"cur-base-file,omitempty"`
	Prop      string           `xml:"prop-file,omitempty"`
}

type infoVersionXML struct {
	Side     string     `xml:"side,attr"`
	Kind     string     `xml:"kind,attr"`
	Revision svn.Revnum `xml:"revision,attr"`
	Path     string     `xml:"path-in-repos,attr"`
	URL      string     `xml:"repos-url,attr"`
}

type infoWCXML struct {
	Root       string      `xml:"wcroot-abspath"`
	Compatible string      `xml:"wc-compatible-version"`
	Format     int         `xml:"wc-format"`
	Store      string      `xml:"store-pristine"`
	Schedule   wc.Schedule `xml:"schedule"`
	Depth      string      `xml:"depth"`
	CopyURL    string      `xml:"copy-from-url,omitempty"`
	CopyRev    string      `xml:"copy-from-rev,omitempty"`
	Updated    string      `xml:"text-updated,omitempty"`
	Checksum   string      `xml:"checksum,omitempty"`
	Changelist string      `xml:"changelist,omitempty"`
	MovedFrom  string      `xml:"moved-from,omitempty"`
	MovedTo    string      `xml:"moved-to,omitempty"`
}

type repositoryXML struct {
	Root string `xml:"root"`
	UUID string `xml:"uuid"`
}

type commitXML struct {
	Revision svn.Revnum `xml:"revision,attr"`
	Author   string     `xml:"author,omitempty"`
	Date     string     `xml:"date,omitempty"`
}

func makeInfoXMLEntry(info *client.Info) infoXMLEntry {
	entryPath := displayPath(info.Path)
	if isURL(info.Path) {
		if u, err := url.Parse(info.URL); err == nil {
			entryPath = path.Base(path.Clean(u.Path))
		}
	}
	entry := infoXMLEntry{
		Path:       entryPath,
		Kind:       info.Kind.String(),
		Revision:   fmt.Sprint(info.Revision),
		URL:        info.URL,
		Repository: repositoryXML{Root: info.RepositoryRoot, UUID: info.RepositoryUUID},
		Lock:       statusLock(info.Lock),
	}
	if info.URL != "" {
		entry.Relative = "^/" + strings.TrimPrefix(strings.TrimPrefix(info.URL, info.RepositoryRoot), "/")
	}
	if !info.Revision.IsValid() {
		entry.Revision = "Resource is not under version control."
	}
	if info.ChangedRevision.IsValid() {
		entry.Commit = &commitXML{Revision: info.ChangedRevision, Author: info.ChangedAuthor, Date: formatXMLTime(info.ChangedDate)}
	}
	if info.WorkingCopy != nil {
		entry.WC = makeInfoWCXML(info)
		populateInfoConflicts(&entry, info)
	}
	if info.Kind == svn.NodeFile && info.Size >= 0 {
		entry.Size = &info.Size
	}
	return entry
}

func makeInfoWCXML(info *client.Info) *infoWCXML {
	w := info.WorkingCopy
	x := &infoWCXML{
		Root:       info.WorkingCopyRoot,
		Compatible: "1.8",
		Format:     info.WorkingCopyFormat,
		Store:      "yes",
		Schedule:   w.Schedule,
		Depth:      w.Depth.String(),
		CopyURL:    info.CopyFromURL,
		Updated:    formatXMLTime(w.LastModified),
		Changelist: w.Changelist,
	}
	if info.WorkingCopyFormat == wc.MaxFormat {
		x.Compatible = "1.15"
	}
	if info.OptionalPristines {
		x.Store = "no"
	}
	if x.CopyURL != "" {
		x.CopyRev = fmt.Sprint(w.CopyFromRevision)
	}
	if w.Checksum != nil {
		x.Checksum = w.Checksum.Hex()
	}
	if w.MovedFrom != "" {
		x.MovedFrom = displayPath(w.MovedFrom)
	}
	if w.MovedTo != "" {
		x.MovedTo = displayPath(w.MovedTo)
	}
	return x
}

func populateInfoConflicts(entry *infoXMLEntry, info *client.Info) {
	c := info.WorkingCopy.Conflict
	if c == nil {
		return
	}
	versions := infoConflictVersions(c)
	if c.Tree {
		kind := victimKind(c, info.Path, info.Kind)
		entry.Tree = &infoConflictXML{
			Victim: filepath.Base(info.Path), Kind: kind.String(), Operation: c.Operation,
			Action: conflictWord(c.TreeAction), Reason: conflictWord(c.TreeReason), Versions: versions,
		}
		return
	}
	if c.Text {
		entry.Conflicts = append(entry.Conflicts, infoConflictXML{
			Type: "text", Operation: c.Operation, Versions: versions,
			Old: c.OldPath, Working: c.WorkingPath, New: c.NewPath,
		})
	}
	if c.Property {
		entry.Conflicts = append(entry.Conflicts, infoConflictXML{
			Type: "property", Operation: c.Operation, Versions: versions, Prop: c.PropertyPath,
		})
	}
}

func infoConflictVersions(c *wc.Conflict) []infoVersionXML {
	sides := [2]string{"source-left", "source-right"}
	var versions []infoVersionXML
	for i, v := range [2]wc.ConflictVersion{c.Left, c.Right} {
		if v.Root != "" {
			versions = append(versions, infoVersionXML{
				Side: sides[i], Kind: v.Kind.String(), Revision: v.Revision, Path: v.Path, URL: v.Root,
			})
		}
	}
	return versions
}

func conflictWord(s string) string {
	switch s {
	case "edited":
		return "edit"
	case "deleted":
		return "delete"
	case "added":
		return "add"
	case "replaced":
		return "replace"
	case "obstructed":
		return "obstruction"
	default:
		return s
	}
}

func victimKind(c *wc.Conflict, name string, kind svn.NodeKind) svn.NodeKind {
	if c.TreeReason == "unversioned" {
		if st, err := os.Lstat(name); err == nil {
			if st.IsDir() {
				return svn.NodeDir
			}
			return svn.NodeFile
		}
	}
	if kind == svn.NodeNone {
		return c.Left.Kind
	}
	return kind
}

func treeDescription(c *wc.Conflict, kind svn.NodeKind) string {
	local := kind.String() + " " + strings.ReplaceAll(conflictWord(c.TreeReason), "-", " ")
	switch c.TreeReason {
	case "missing":
		local = "missing or deleted or moved away"
	case "unversioned":
		if kind == svn.NodeNone || kind == svn.NodeUnknown {
			local = "unversioned"
		}
	}
	incoming := c.Right.Kind.String() + " edit"
	switch c.TreeAction {
	case "added":
		incoming = c.Right.Kind.String() + " add"
	case "deleted":
		incoming = c.Left.Kind.String() + " delete or move"
	case "replaced":
		incoming = "replace with " + c.Right.Kind.String()
	}
	return fmt.Sprintf("local %s, incoming %s upon %s", local, incoming, c.Operation)
}

func printInfo(output io.Writer, info *client.Info, human bool) {
	e := makeInfoXMLEntry(info)
	printInfoHeader(output, info, &e, human)
	printInfoWorkingCopy(output, info, e.WC)
	printInfoLock(output, info.Lock)
	if e.WC != nil {
		printInfoField(output, "Changelist", e.WC.Changelist)
	}
	fmt.Fprintln(output)
}

func printInfoField(output io.Writer, label, value string) {
	if value != "" {
		fmt.Fprintf(output, "%s: %s\n", label, value)
	}
}

func printInfoDate(output io.Writer, label string, t time.Time) {
	if !t.IsZero() {
		printInfoField(output, label, t.Local().Format("2006-01-02 15:04:05 -0700 (Mon, 02 Jan 2006)"))
	}
}

func printInfoHeader(output io.Writer, info *client.Info, e *infoXMLEntry, human bool) {
	printInfoField(output, "Path", e.Path)
	if info.Kind != svn.NodeDir {
		printInfoField(output, "Name", filepath.Base(e.Path))
	} else {
		e.Kind = "directory"
	}
	if w := e.WC; w != nil {
		printInfoField(output, "Working Copy Root Path", w.Root)
		printInfoField(output, "Working Copy Compatible With Version", w.Compatible)
		printInfoField(output, "Working Copy Format", fmt.Sprint(w.Format))
		printInfoField(output, "Working Copy Store Pristine", w.Store)
	}
	printInfoField(output, "URL", e.URL)
	printInfoField(output, "Relative URL", e.Relative)
	printInfoField(output, "Repository Root", info.RepositoryRoot)
	printInfoField(output, "Repository UUID", info.RepositoryUUID)
	if info.Revision.IsValid() {
		printInfoField(output, "Revision", e.Revision)
	}
	printInfoField(output, "Node Kind", e.Kind)
	if e.Size != nil {
		printInfoField(output, "Size in Repository", infoSize(*e.Size, human))
	}
}

func printInfoWorkingCopy(output io.Writer, info *client.Info, w *infoWCXML) {
	if w != nil {
		printInfoField(output, "Schedule", string(w.Schedule))
		if w.Depth != "infinity" && w.Depth != "unknown" {
			printInfoField(output, "Depth", w.Depth)
		}
		printInfoField(output, "Copied From URL", w.CopyURL)
		printInfoField(output, "Copied From Rev", w.CopyRev)
		printInfoField(output, "Moved From", w.MovedFrom)
		printInfoField(output, "Moved To", w.MovedTo)
	}
	printInfoField(output, "Last Changed Author", info.ChangedAuthor)
	if info.ChangedRevision.IsValid() {
		printInfoField(output, "Last Changed Rev", fmt.Sprint(info.ChangedRevision))
	}
	printInfoDate(output, "Last Changed Date", info.ChangedDate)
	if info.WorkingCopy == nil {
		return
	}
	printInfoDate(output, "Text Last Updated", info.WorkingCopy.LastModified)
	printInfoField(output, "Checksum", w.Checksum)
	printInfoConflict(output, info, info.WorkingCopy.Conflict)
}

func printInfoConflict(output io.Writer, info *client.Info, c *wc.Conflict) {
	if c == nil {
		return
	}
	if c.Text {
		if c.OldPath != "" {
			printInfoField(output, "Conflict Previous Base File", displayPath(c.OldPath))
		}
		if c.WorkingPath != "" {
			printInfoField(output, "Conflict Previous Working File", displayPath(c.WorkingPath))
		}
		if c.NewPath != "" {
			printInfoField(output, "Conflict Current Base File", displayPath(c.NewPath))
		}
	}
	if c.Tree {
		printInfoField(output, "Tree conflict", treeDescription(c, victimKind(c, info.Path, info.Kind)))
	}
	printInfoField(output, "Conflicted Properties", strings.Join(c.PropertyNames, ", "))
	if !c.Tree {
		printInfoField(output, "Conflict Details", fmt.Sprintf("incoming %s edit upon %s", info.Kind, c.Operation))
	}
	if c.Left.Root == "" {
		fmt.Fprintln(output, "  Source  left: (none)")
	} else {
		fmt.Fprintf(output, "  Source  left: (%s) ^/%s@%d\n", c.Left.Kind, c.Left.Path, c.Left.Revision)
	}
	fmt.Fprintf(output, "  Source right: (%s) ^/%s@%d\n", c.Right.Kind, c.Right.Path, c.Right.Revision)
}

func printInfoLock(output io.Writer, l *svn.Lock) {
	if l == nil {
		return
	}
	printInfoField(output, "Lock Token", l.Token)
	printInfoField(output, "Lock Owner", l.Owner)
	printInfoDate(output, "Lock Created", l.CreationDate)
	printInfoDate(output, "Lock Expires", l.ExpirationDate)
	if l.Comment == "" {
		return
	}
	lines := 1 + strings.Count(l.Comment, "\n")
	unit := "line"
	if lines > 1 {
		unit += "s"
	}
	fmt.Fprintf(output, "Lock Comment (%d %s):\n%s\n", lines, unit, l.Comment)
}

func writeListXML(output io.Writer, result listXML, incremental bool) error {
	var value any = result
	if incremental {
		value = result.Lists
	} else if _, err := io.WriteString(output, xml.Header); err != nil {
		return fmt.Errorf("write list xml header: %w", err)
	}
	data, err := xml.Marshal(value)
	if err != nil {
		return fmt.Errorf("marshal list xml: %w", err)
	}
	if len(data) == 0 {
		return nil
	}
	lines := strings.ReplaceAll(string(data), "><", ">\n<")
	tags := strings.NewReplacer("<list path=", "<list\n   path=", "<entry kind=", "<entry\n   kind=", "<commit revision=", "<commit\n   revision=", "<external parent_url=", "<external\n   parent_url=", `" target="`, "\"\n   target=\"")
	_, err = fmt.Fprintln(output, tags.Replace(lines))
	if err != nil {
		return fmt.Errorf("write list xml: %w", err)
	}
	return nil
}

type listXML struct {
	XMLName xml.Name      `xml:"lists"`
	Lists   []listXMLList `xml:"list"`
}

type listXMLExternal struct {
	Parent  string         `xml:"parent_url,attr"`
	Target  string         `xml:"target,attr"`
	Entries []listXMLEntry `xml:"entry"`
}

type listXMLList struct {
	XMLName   xml.Name          `xml:"list"`
	Path      string            `xml:"path,attr"`
	Entries   []listXMLEntry    `xml:"entry"`
	Externals []listXMLExternal `xml:"external"`
}

type listXMLEntry struct {
	Kind   string    `xml:"kind,attr"`
	Name   string    `xml:"name"`
	Size   int64     `xml:"size,omitempty"`
	Commit commitXML `xml:"commit"`
}

func makeListXMLEntry(entry client.ListEntry) listXMLEntry {
	return listXMLEntry{
		Kind:   entry.Entry.Kind.String(),
		Name:   entry.Path,
		Size:   entry.Entry.Size,
		Commit: commitXML{Revision: entry.Entry.CreatedRev, Author: entry.Entry.LastAuthor, Date: formatXMLTime(entry.Entry.Time)},
	}
}

func displayListPath(entry client.ListEntry) string {
	if entry.Entry.Kind == svn.NodeDir {
		return entry.Path + "/"
	}
	return entry.Path
}
