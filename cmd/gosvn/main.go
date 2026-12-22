// Command gosvn provides the Subversion command-line client.
package main

import (
	"context"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/otuschhoff/go-svn/client"
	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	"github.com/otuschhoff/go-svn/wc"
)

type command struct {
	stdin            io.Reader
	stdout           io.Writer
	stderr           io.Writer
	client           *client.Client
	global           globalOptions
	commitDeltas     int
	commitBase       string
	updateChanged    bool
	shallowCopyDepth svn.Depth
}

func programName() string {
	return strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe")
}

func diagnosticName() string {
	if programName() == "svn" {
		return "svn"
	}
	return "gosvn"
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	cancel()
	os.Exit(code)
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	options, remaining, err := parseOptions(args, stdin)
	var optErr *optionError
	if errors.As(err, &optErr) {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if err != nil {
		fmt.Fprintf(stderr, "%s: E%06d: %v\n", diagnosticName(), errorCode(err), err)
		return 1
	}
	if len(remaining) == 0 {
		fmt.Fprintf(stderr, "Type '%s help' for usage.\n", programName())
		return 1
	}
	callbacks, err := makeCallbacks(options, stdin, stdout, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "%s: E%06d: %v\n", diagnosticName(), errorCode(err), err)
		return 1
	}
	cmd := &command{stdin: stdin, stdout: stdout, stderr: stderr, global: options}
	if options.quiet && remaining[0] != "version" {
		cmd.stdout = io.Discard
	} else {
		callbacks.Notify = cmd.notify
	}
	cmd.client = client.New(callbacks)
	if err := cmd.execute(ctx, remaining); err != nil {
		if errors.Is(err, svn.ErrWCUpgradeRequired) {
			fmt.Fprintf(stderr, "%s: E155036: Please see the 'svn upgrade' command\n", diagnosticName())
		}
		fmt.Fprintf(stderr, "%s: E%06d: %v\n", diagnosticName(), errorCode(err), err)
		var e *svn.Error
		if errors.As(err, &e) && (e.Code == svn.ErrRACannotCreateSession || e.Code == svn.ErrMergeinfoParseError || e.Code == svn.ErrWCNotUpToDate || e.Code == svn.ErrWCCorruptTextBase || e.Code == svn.ErrReposPostLockHookFailed || e.Code == svn.ErrReposPostUnlockHookFailed) && e.Child != nil {
			fmt.Fprintf(stderr, "%s: E%06d: %v\n", diagnosticName(), errorCode(e.Child), e.Child)
		}
		return 1
	}
	return 0
}

func (cmd *command) execute(ctx context.Context, args []string) error {
	if canonicalCommand(args[0]) != "propset" && !cmd.global.forceLog {
		if err := cmd.checkLogSource(ctx, args[0] == "lock"); err != nil {
			return err
		}
	}
	switch args[0] {
	case "help":
		cmd.help(args[1:])
		return nil
	case "auth":
		return cmd.listAuth(ctx, args[1:])
	case "version":
		return cmd.printVersion()
	case "info":
		return cmd.info(ctx, args[1:])
	case "cat":
		return cmd.cat(ctx, args[1:])
	case "list", "ls":
		return cmd.list(ctx, args[1:])
	case "status", "stat", "st":
		return cmd.status(ctx, args[1:])
	case "log":
		return cmd.log(ctx, args[1:])
	case "blame", "praise", "annotate", "ann":
		return cmd.blame(ctx, args[1:])
	case "diff", "di":
		return cmd.diff(ctx, args[1:])
	case "proplist", "plist", "pl":
		return cmd.readProps(ctx, args[1:], false)
	case "propget", "pget", "pg":
		return cmd.readProps(ctx, args[1:], true)
	case "checkout", "co":
		return cmd.checkout(ctx, args[1:])
	case "update", "up":
		return cmd.update(ctx, args[1:])
	case "switch", "sw":
		return cmd.switchWorkingCopy(ctx, args[1:])
	case "commit", "ci":
		return cmd.commit(ctx, args[1:])
	case "add":
		return cmd.add(ctx, args[1:])
	case "delete", "del", "remove", "rm":
		return cmd.delete(ctx, args[1:])
	case "copy", "cp":
		return cmd.copy(ctx, args[1:])
	case "move", "mv", "rename", "ren":
		return cmd.move(ctx, args[1:])
	case "mkdir":
		return cmd.mkdir(ctx, args[1:])
	case "propset", "pset", "ps":
		return cmd.propset(ctx, args[1:], false)
	case "propdel", "pdel", "pd":
		return cmd.propset(ctx, args[1:], true)
	case "revert":
		return cmd.revert(ctx, args[1:])
	case "resolve", "resolved":
		return cmd.resolve(ctx, args[1:])
	case "cleanup":
		return cmd.cleanup(ctx, args[1:])
	case "upgrade":
		return cmd.upgrade(ctx, args[1:])
	case "lock":
		return cmd.lock(ctx, args[1:])
	case "unlock":
		return cmd.unlock(ctx, args[1:])
	case "export":
		return cmd.export(ctx, args[1:])
	case "import":
		return cmd.importPath(ctx, args[1:])
	case "mergeinfo":
		return cmd.mergeinfo(ctx, args[1:])
	case "relocate":
		return cmd.relocate(ctx, args[1:])
	case "propedit", "pedit", "pe":
		return cmd.propedit(ctx, args[1:])
	case "patch":
		return cmd.patch(ctx, args[1:])
	case "merge":
		return cmd.merge(ctx, args[1:])
	case "changelist", "cl":
		return cmd.changelist(ctx, args[1:])
	default:
		return fmt.Errorf("unknown subcommand %q", args[0])
	}
}

func canonicalCommand(name string) string {
	canonical := map[string]string{
		"?": "help", "h": "help", "ann": "blame",
		"co": "checkout", "up": "update", "sw": "switch", "ci": "commit",
		"del": "delete", "remove": "delete", "rm": "delete", "cp": "copy",
		"mv": "move", "rename": "move", "ren": "move", "pset": "propset", "ps": "propset",
		"pe": "propedit", "pedit": "propedit", "pdel": "propdel", "pd": "propdel", "cl": "changelist",
		"ls": "list", "stat": "status", "st": "status", "praise": "blame", "annotate": "blame",
		"di": "diff", "plist": "proplist", "pl": "proplist", "pget": "propget", "pg": "propget",
	}
	if resolved := canonical[name]; resolved != "" {
		name = resolved
	}
	return name
}

func (cmd *command) status(ctx context.Context, args []string) error {
	flags := newFlagSet("status", cmd.stderr)
	incremental := flags.Bool("incremental", false, "omit XML wrapper")
	var filters stringListFlag
	flags.Var(&filters, "changelist", "restrict to changelist")
	depth := depthFlag(flags, svn.DepthUnknown)
	xmlOutput := flags.Bool("xml", false, "output in XML")
	verbose := flags.Bool("verbose", false, "show revision information")
	flags.BoolVar(verbose, "v", false, "show revision information")
	updates := flags.Bool("show-updates", false, "contact the repository for updates")
	revision := flags.String("revision", "", "revision to compare against")
	ignoreExternals := flags.Bool("ignore-externals", false, "skip external working copies")
	noIgnore := flags.Bool("no-ignore", false, "include ignored items")
	quiet := flags.Bool("quiet", false, "show only locally modified items")
	flags.BoolVar(quiet, "q", false, "show only locally modified items")
	if err := flags.Parse(args); err != nil {
		return errctx.Wrap("parse status flags", err)
	}
	rev, err := parseRevision(*revision)
	if err != nil {
		return err
	}
	if !*updates && *revision != "" {
		return errors.New("--revision (-r) option valid only with --show-updates (-u) option")
	}
	if *incremental && !*xmlOutput {
		return &svn.Error{Code: svn.ErrCLArgParsingError, Message: "'incremental' option only valid in XML mode"}
	}
	count, summarize := cmd.conflictSummary()
	report := statusReport{
		out: cmd.stdout, quiet: *quiet, xmlOutput: *xmlOutput, count: count,
		filters: filters, groups: map[string][]*wc.Status{},
		options: wc.StatusOptions{Config: cmd.client.Callbacks.Config, Depth: *depth, Verbose: *verbose, ShowUpdates: *updates, NoIgnore: *noIgnore, IncludeExternals: !*ignoreExternals},
	}
	for _, target := range defaultTargets(flags.Args()) {
		if err := cmd.statusTarget(ctx, target, rev, &report); err != nil {
			return err
		}
	}
	report.writeGroups()
	if *incremental {
		encoder := xml.NewEncoder(cmd.stdout)
		if err := encoder.Encode(report.result.Targets); err != nil {
			return errctx.Wrap("encode status targets", err)
		}
		return errctx.Wrap("encode status changelists", encoder.Encode(report.result.Groups))
	}
	if *xmlOutput {
		return writeXML(cmd.stdout, report.result)
	}
	if !*quiet {
		summarize()
	}
	return nil
}

// Changelists are shared across targets and printed after all target entries.
type statusReport struct {
	out              io.Writer
	quiet, xmlOutput bool
	count            notify.Func
	filters          stringListFlag
	groups           map[string][]*wc.Status
	options          wc.StatusOptions
	result           statusXML
}

type targetStatus struct {
	path, absolute string
	entries        []*wc.Status
	externals      []externalStatus
}

type externalStatus struct {
	path    string
	against svn.Revnum
	entries []*wc.Status
}

func (cmd *command) statusTarget(ctx context.Context, target string, rev svn.Revision, report *statusReport) error {
	absolute, err := filepath.Abs(target)
	if err != nil {
		return errctx.Wrap("resolve status target", err)
	}
	t := targetStatus{path: target, absolute: absolute}
	options := report.options
	if !report.xmlOutput {
		options.ExternalStatus = t.finishExternal
	}
	against, err := cmd.client.Status(ctx, target, rev, options, func(status *wc.Status) error {
		return t.collect(report, status)
	})
	if errors.Is(err, svn.ErrWCPathNotFound) {
		fmt.Fprintf(cmd.stderr, "%s: warning: W155010: The node '%s' was not found.\n", diagnosticName(), absolute)
		return nil
	}
	if errors.Is(err, svn.ErrWCNotWorkingCopy) {
		fmt.Fprintf(cmd.stderr, "%s: warning: W155007: '%s' is not a working copy\n", diagnosticName(), absolute)
		return nil
	}
	if err != nil {
		return errctx.Wrap("read working copy status", err)
	}
	report.writeTarget(&t, against)
	return nil
}

func (t *targetStatus) collect(report *statusReport, status *wc.Status) error {
	if len(report.filters) > 0 && !slices.Contains(report.filters, status.Changelist) {
		return nil
	}
	entry := *status
	rel, err := filepath.Rel(t.absolute, status.Path)
	if err != nil {
		return errctx.Wrap("relativize status path", err)
	}
	entry.Path = filepath.Join(t.path, rel)
	entry.MovedFrom = t.movePath(entry.MovedFrom)
	entry.MovedTo = t.movePath(entry.MovedTo)
	if entry.Changelist != "" {
		report.groups[entry.Changelist] = append(report.groups[entry.Changelist], &entry)
	} else {
		t.entries = append(t.entries, &entry)
	}
	return nil
}

func (t *targetStatus) movePath(path string) string {
	if path == "" {
		return ""
	}
	rel, err := filepath.Rel(t.absolute, path)
	if err != nil {
		return path
	}
	if filepath.IsLocal(rel) {
		return filepath.Join(t.path, rel)
	}
	return rel
}

// The client signals each external after visiting its children. Peel those
// entries off the tail, leaving the external marker on the parent target.
func (t *targetStatus) finishExternal(path string, against svn.Revnum) {
	group := externalStatus{path: displayPath(path), against: against}
	for len(t.entries) > 0 {
		s := t.entries[len(t.entries)-1]
		if s.NodeStatus == wc.StatusExternal || s.Path != group.path && !strings.HasPrefix(s.Path, group.path+string(filepath.Separator)) {
			break
		}
		group.entries = append(group.entries, s)
		t.entries = t.entries[:len(t.entries)-1]
	}
	t.externals = append(t.externals, group)
}

func (r *statusReport) writeTarget(t *targetStatus, against svn.Revnum) {
	statuses, target := t.entries, t.path
	sort.SliceStable(statuses, func(i, j int) bool {
		if r.options.ShowUpdates && statuses[i].Path != statuses[j].Path && (statuses[i].Path == target || statuses[j].Path == target) {
			return statuses[j].Path == target
		}
		return statuses[i].Path < statuses[j].Path
	})
	targetXML := statusXMLTarget{Path: target}
	for _, status := range statuses {
		r.writeEntry(&targetXML, status)
	}
	if r.options.ShowUpdates {
		targetXML.Against = &commitXML{Revision: against}
		if !r.xmlOutput {
			fmt.Fprintf(r.out, "Status against revision: %6d\n", against)
		}
	}
	for _, ext := range t.externals {
		fmt.Fprintf(r.out, "\nPerforming status on external item at '%s':\n", ext.path)
		for i := len(ext.entries) - 1; i >= 0; i-- {
			r.writeEntry(&targetXML, ext.entries[i])
		}
		if r.options.ShowUpdates {
			fmt.Fprintf(r.out, "Status against revision: %6d\n", ext.against)
		}
	}
	r.result.Targets = append(r.result.Targets, targetXML)
}

func (r *statusReport) writeEntry(target *statusXMLTarget, status *wc.Status) {
	if r.quiet && !status.Conflicted && (status.NodeStatus == wc.StatusUnversioned || status.NodeStatus == wc.StatusNone || status.NodeStatus == wc.StatusExternal && !r.options.Verbose && status.RepositoryStatus == wc.StatusNone) {
		return
	}
	if r.xmlOutput {
		target.Entries = append(target.Entries, makeStatusXMLEntry(status))
		return
	}
	printStatus(r.out, status, r.options.Verbose, r.options.ShowUpdates)
	if c := status.Conflict; c != nil {
		if c.Tree {
			r.count(notify.Notify{Action: notify.ActionTreeConflict})
		}
		n := notify.Notify{Action: notify.ActionUpdateUpdate}
		if c.Text {
			n.ContentState = 'C'
		}
		if c.Property {
			n.PropertyState = 'C'
		}
		r.count(n)
	}
}

func (r *statusReport) writeGroups() {
	for _, name := range slices.Sorted(maps.Keys(r.groups)) {
		group := statusXMLGroup{Name: name}
		if !r.xmlOutput {
			fmt.Fprintf(r.out, "\n--- Changelist '%s':\n", name)
		}
		for _, status := range r.groups[name] {
			if r.xmlOutput {
				group.Entries = append(group.Entries, makeStatusXMLEntry(status))
			} else {
				printStatus(r.out, status, r.options.Verbose, r.options.ShowUpdates)
			}
		}
		r.result.Groups = append(r.result.Groups, group)
	}
}

func depthFlag(flags *flag.FlagSet, depth svn.Depth) *svn.Depth {
	flags.Func("depth", "operation depth", func(value string) error {
		d, err := svn.ParseDepth(value)
		if err != nil {
			return errctx.Wrap("parse depth option", err)
		}
		if d < svn.DepthEmpty {
			return fmt.Errorf("invalid depth %q", value)
		}
		depth = d
		return nil
	})
	return &depth
}

func newFlagSet(name string, output io.Writer) *flag.FlagSet {
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(output)
	return flags
}

func parseRevision(value string) (svn.Revision, error) {
	if value == "" {
		return svn.Revision{}, nil
	}
	rev, err := svn.ParseRevision(value)
	return rev, errctx.Wrap("parse revision option", err)
}

func errorCode(err error) int {
	if code, ok := svn.ErrorCode(err); ok {
		return int(code)
	}
	return int(svn.ErrBase)
}

type statusXML struct {
	XMLName xml.Name          `xml:"status"`
	Targets []statusXMLTarget `xml:"target"`
	Groups  []statusXMLGroup  `xml:"changelist"`
}

type statusXMLGroup struct {
	XMLName xml.Name         `xml:"changelist"`
	Name    string           `xml:"name,attr"`
	Entries []statusXMLEntry `xml:"entry"`
}
type statusXMLTarget struct {
	XMLName xml.Name         `xml:"target"`
	Path    string           `xml:"path,attr"`
	Entries []statusXMLEntry `xml:"entry"`
	Against *commitXML       `xml:"against,omitempty"`
}

type statusXMLEntry struct {
	Path        string       `xml:"path,attr"`
	WCStatus    wcStatusXML  `xml:"wc-status"`
	ReposStatus *wcStatusXML `xml:"repos-status,omitempty"`
}

type statusLockXML struct {
	Token   string `xml:"token"`
	Owner   string `xml:"owner"`
	Comment string `xml:"comment,omitempty"`
	Created string `xml:"created"`
	Expires string `xml:"expires,omitempty"`
}

func statusLock(lock *svn.Lock) *statusLockXML {
	if lock == nil {
		return nil
	}
	return &statusLockXML{Token: lock.Token, Owner: lock.Owner, Comment: lock.Comment, Created: formatXMLTime(lock.CreationDate), Expires: formatXMLTime(lock.ExpirationDate)}
}

type wcStatusXML struct {
	MovedFrom string         `xml:"moved-from,attr,omitempty"`
	MovedTo   string         `xml:"moved-to,attr,omitempty"`
	Item      string         `xml:"item,attr"`
	Props     string         `xml:"props,attr"`
	Revision  *svn.Revnum    `xml:"revision,attr,omitempty"`
	Copied    bool           `xml:"copied,attr,omitempty"`
	Switched  bool           `xml:"switched,attr,omitempty"`
	Tree      bool           `xml:"tree-conflicted,attr,omitempty"`
	Commit    *commitXML     `xml:"commit,omitempty"`
	Lock      *statusLockXML `xml:"lock,omitempty"`
}

func makeStatusXMLEntry(status *wc.Status) statusXMLEntry {
	entry := statusXMLEntry{Path: status.Path, WCStatus: wcStatusXML{Item: string(statusItem(status)), Props: string(status.PropertyStatus), Copied: status.Copied, Switched: status.Switched, Tree: status.TreeConflicted}}
	entry.WCStatus.MovedFrom, entry.WCStatus.MovedTo = status.MovedFrom, status.MovedTo
	entry.WCStatus.Lock = statusLock(status.Lock)
	if status.NodeStatus == wc.StatusDeleted || status.PropertyStatus == wc.StatusNormal && !status.HasProperties {
		entry.WCStatus.Props = "none"
	}
	if status.NodeStatus != wc.StatusNone && status.NodeStatus != wc.StatusUnversioned && !status.Copied {
		entry.WCStatus.Revision = &status.Revision
	}
	if status.RepositoryStatus != wc.StatusNone || status.RepositoryLock != nil {
		item, props := status.RepositoryStatus, status.RepositoryPropertyStatus
		if item == wc.StatusModified {
			item = status.RepositoryTextStatus
		}
		if item == "" {
			item = wc.StatusNone
		}
		if props == "" {
			props = wc.StatusNone
		}
		entry.ReposStatus = &wcStatusXML{Item: string(item), Props: string(props), Lock: statusLock(status.RepositoryLock)}
	}
	if status.ChangedRevision.IsValid() && status.NodeStatus != wc.StatusUnversioned {
		entry.WCStatus.Commit = &commitXML{Revision: status.ChangedRevision, Author: status.ChangedAuthor, Date: formatXMLTime(status.ChangedDate)}
	}
	return entry
}

func statusItem(s *wc.Status) wc.StatusKind {
	if s.NodeStatus == wc.StatusConflicted && s.Kind != svn.NodeNone {
		return s.TextStatus
	}
	return s.NodeStatus
}

func statusLine(status *wc.Status, updates bool) []byte {
	line := []byte("       ")
	line[0] = statusCode(statusItem(status))
	if status.NodeStatus != wc.StatusAdded {
		line[1] = statusCode(status.PropertyStatus)
	}
	line[5] = statusLockCode(status, updates)
	if status.WCInfoLocked {
		line[2] = 'L'
	}
	if status.Copied {
		line[3] = '+'
	}
	if status.FileExternal {
		line[4] = 'X'
	} else if status.Switched {
		line[4] = 'S'
	}
	if status.TreeConflicted {
		line[6] = 'C'
	}
	return line
}

func statusLockCode(status *wc.Status, updates bool) byte {
	switch {
	case updates && status.RepositoryLock != nil:
		switch {
		case status.Lock == nil:
			return 'O'
		case status.Lock.Token != status.RepositoryLock.Token:
			return 'T'
		default:
			return 'K'
		}
	case updates && status.Lock != nil:
		return 'B'
	case status.Lock != nil:
		return 'K'
	}
	return ' '
}

func printStatus(output io.Writer, status *wc.Status, verbose, updates bool) {
	line := statusLine(status, updates)
	if status.TreeConflicted && status.Conflict != nil {
		defer fmt.Fprintf(output, "      >   %s\n", treeDescription(status.Conflict, victimKind(status.Conflict, status.Path, status.Kind)))
	}
	if status.MovedTo != "" {
		defer fmt.Fprintf(output, "        > moved to %s\n", status.MovedTo)
	}
	if status.MovedFrom != "" {
		defer fmt.Fprintf(output, "        > moved from %s\n", status.MovedFrom)
	}
	if !verbose && !updates {
		fmt.Fprintf(output, "%s %s\n", line, status.Path)
		return
	}
	star := ' '
	if status.RepositoryStatus != wc.StatusNone {
		star = '*'
	}
	working, changed, author := statusRevisions(status)
	if verbose {
		fmt.Fprintf(output, "%s %c %8s %8s %-12s %s\n", line, star, working, changed, author, status.Path)
	} else {
		fmt.Fprintf(output, "%s %c %8s   %s\n", line, star, working, status.Path)
	}
}

func statusRevisions(status *wc.Status) (string, string, string) {
	if status.TreeConflicted && status.Kind == svn.NodeNone {
		return "", "", ""
	}
	if status.NodeStatus == wc.StatusUnversioned || status.NodeStatus == wc.StatusNone || status.NodeStatus == wc.StatusExternal || status.NodeStatus == wc.StatusIgnored {
		return "", "", ""
	}
	working, changed, author := fmt.Sprint(status.Revision), fmt.Sprint(status.ChangedRevision), status.ChangedAuthor
	if status.Copied || !status.Revision.IsValid() {
		working = "-"
	}
	if !status.ChangedRevision.IsValid() {
		changed = " ? "
	}
	if author == "" {
		author = " ? "
	}
	return working, changed, author
}

func statusCode(status wc.StatusKind) byte {
	switch status {
	case wc.StatusModified:
		return 'M'
	case wc.StatusAdded:
		return 'A'
	case wc.StatusDeleted:
		return 'D'
	case wc.StatusReplaced:
		return 'R'
	case wc.StatusMissing, wc.StatusIncomplete:
		return '!'
	case wc.StatusObstructed:
		return '~'
	case wc.StatusConflicted:
		return 'C'
	case wc.StatusIgnored:
		return 'I'
	case wc.StatusUnversioned:
		return '?'
	case wc.StatusExternal:
		return 'X'
	case wc.StatusNone, wc.StatusNormal:
		return ' '
	}
	return ' '
}

func formatXMLTime(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return value.UTC().Format("2006-01-02T15:04:05.000000Z")
}

func formatHumanTime(value time.Time) string {
	if value.IsZero() {
		return "                   "
	}
	if time.Since(value).Abs() >= 365*12*time.Hour {
		return value.Local().Format("Jan 02  2006")
	}
	return value.Local().Format("Jan 02 15:04")
}
