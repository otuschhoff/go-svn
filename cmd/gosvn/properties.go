package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/otuschhoff/go-svn/client"
	"github.com/otuschhoff/go-svn/internal/cmdsplit"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

type revisionXML struct {
	Revision   svn.Revnum    `xml:"rev,attr"`
	Properties []propertyXML `xml:"property"`
}

func (cmd *command) revpropRevision(ctx context.Context, targets []string, r svn.Revision) (svn.Revision, error) {
	if len(targets) != 1 {
		return r, svn.NewError(svn.ErrCLArgParsingError, "Wrong number of targets specified")
	}
	switch r.Kind { //nolint:exhaustive // the other kinds need a working copy
	case svn.RevisionNumber:
		return r, nil
	case svn.RevisionHead, svn.RevisionDate:
		n, err := cmd.client.ResolveRevision(ctx, targets[0], r)
		return svn.Revision{Kind: svn.RevisionNumber, Number: n}, err
	default:
		return r, svn.NewError(svn.ErrCLArgParsingError, "Must specify the revision as a number, a date or 'HEAD' when operating on a revision property")
	}
}

func invalidPropertyName(name string) error {
	return svn.NewError(svn.ErrClientPropertyName, fmt.Sprintf("'%s' is not a valid Subversion property name", name))
}

func xmlProperty(key string, value []byte) propertyXML {
	if utf8.Valid(value) && bytes.IndexFunc(value, invalidXMLRune) < 0 {
		s := string(value)
		return propertyXML{Name: key, Value: &s}
	}
	// libsvn_subr/base64.c terminates every 76-column line, including a short last line.
	const encodedLineBytes = 76
	const rawLineBytes = encodedLineBytes / 4 * 3
	var encoded strings.Builder
	encoded.Grow(base64.StdEncoding.EncodedLen(len(value)) + (len(value)+rawLineBytes-1)/rawLineBytes)
	var line [encodedLineBytes]byte
	for chunk := range slices.Chunk(value, rawLineBytes) {
		encoded.Write(base64.StdEncoding.AppendEncode(line[:0], chunk))
		encoded.WriteByte('\n')
	}
	s := encoded.String()
	return propertyXML{Name: key, Encoding: "base64", Value: &s}
}

func (cmd *command) matchesChangelist(ctx context.Context, p string, filters []string) (bool, error) {
	if len(filters) == 0 {
		return true, nil
	}
	info, err := cmd.client.WorkingInfo(ctx, p)
	if err != nil {
		return false, err
	}
	return info.WorkingCopy != nil && slices.Contains(filters, info.WorkingCopy.Changelist), nil
}

// propReader implements proplist and, when get is set, propget.
type propReader struct {
	cmd *command

	get, revprop, xml, quiet, inherit, verbose, raw bool
	multi                                           bool // name the target of each value
	name, revision                                  string
	rev                                             svn.Revision
	depth                                           svn.Depth
	filters                                         stringListFlag
}

func (cmd *command) parseReadProps(args []string, get bool) (*propReader, []string, error) {
	command := "proplist"
	if get {
		command = "propget"
	}
	o := &propReader{cmd: cmd, get: get}
	f := newFlagSet(command, cmd.stderr)
	f.Var(&o.filters, "changelist", "restrict to changelist")
	f.BoolVar(&o.revprop, "revprop", false, "revision property")
	f.StringVar(&o.revision, "revision", "", "revision")
	depth := depthFlag(f, svn.DepthEmpty)
	f.BoolVar(&o.xml, "xml", false, "XML output")
	f.BoolVar(&o.quiet, "quiet", false, "omit headings")
	f.BoolVar(&o.inherit, "show-inherited-props", false, "show ancestor properties")
	f.BoolVar(&o.verbose, "verbose", false, "show values")
	f.BoolVar(&o.raw, "no-newline", false, "omit newline")
	f.BoolVar(&o.raw, "strict", false, "omit newline")
	if err := f.Parse(args); err != nil {
		return nil, nil, fmt.Errorf("parse %s flags: %w", command, err)
	}
	var err error
	o.rev, err = parseRevision(o.revision)
	if err != nil {
		return nil, nil, err
	}
	if get && o.verbose && (o.raw || o.revprop || o.xml) {
		return nil, nil, svn.NewError(svn.ErrCLMutuallyExclusiveArgs, "--verbose cannot be used with --revprop or --no-newline or --xml")
	}
	o.depth = *depth
	targets := f.Args()
	if get {
		if len(targets) == 0 {
			return nil, nil, svn.ErrCLInsufficientArgs
		}
		if !props.ValidPropertyName(targets[0]) {
			return nil, nil, invalidPropertyName(targets[0])
		}
		o.name, targets = targets[0], targets[1:]
	}
	targets = defaultTargets(targets)
	if o.inherit && o.revprop {
		return nil, nil, svn.NewError(svn.ErrCLArgParsingError, "--show-inherited-props can't be used with --revprop")
	}
	o.multi = !o.revprop && (len(targets) > 1 || o.depth > svn.DepthEmpty || o.inherit)
	return o, targets, nil
}

func (cmd *command) readProps(ctx context.Context, args []string, get bool) error {
	o, targets, err := cmd.parseReadProps(args, get)
	if err != nil {
		return err
	}
	if o.revprop {
		// Revprop reads take a literal repository locator, not a pegged node.
		targets[0] += "@"
		o.rev, err = cmd.revpropRevision(ctx, targets, o.rev)
		if err != nil {
			return err
		}
	} else if o.xml {
		// svn starts the node document before reading targets, even if a later read fails.
		if _, err = io.WriteString(cmd.stdout, xml.Header+"<properties>\n"); err != nil {
			return err
		}
	}
	if o.raw && o.multi {
		return svn.NewError(svn.ErrCLArgParsingError, "--no-newline is only available for single-target, non-recursive propget operations")
	}
	return o.readTargets(ctx, targets)
}

func (o *propReader) readTargets(ctx context.Context, targets []string) error {
	read := o.readTarget
	if o.revprop {
		read = o.readRevision
	}
	unversioned := false
	var missing error
	for _, target := range targets {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := read(ctx, target)
		switch {
		case err == nil:
			continue
		case err == svn.ErrBase: //nolint:errorlint // only the result of notFound, which printed a warning
			missing = err
			continue
		case o.get || !errors.Is(err, svn.ErrUnversionedResource):
			return err
		}
		if !o.cmd.global.quiet && !o.quiet {
			fmt.Fprintf(o.cmd.stderr, "%s: warning: W%06d: %s\n", diagnosticName(), errorCode(err), errorText(err))
		}
		unversioned = true
	}
	if o.xml && !o.revprop {
		if _, err := io.WriteString(o.cmd.stdout, "</properties>\n"); err != nil {
			return err
		}
	}
	if unversioned {
		// Wrap bare ErrIllegalTarget so reportRunError prints both the summary and E200009 cause line like svn proplist.
		return svn.Wrap(svn.ErrIllegalTarget, "Could not display properties of all targets because some targets are not versioned", svn.ErrIllegalTarget)
	}
	return missing
}

func (o *propReader) writeXML(value any) error {
	write := writeXMLElements
	if o.revprop {
		write = writeXML
	}
	if o.get || o.verbose {
		return write(o.cmd.stdout, value)
	}
	var output bytes.Buffer
	if err := write(&output, value); err != nil {
		return err
	}
	if _, err := xmlSelfCloseProp.WriteString(o.cmd.stdout, output.String()); err != nil {
		return fmt.Errorf("write property xml: %w", err)
	}
	return nil
}

func (o *propReader) readRevision(ctx context.Context, target string) error {
	p, err := o.cmd.client.RevisionProperties(ctx, target, o.rev)
	if err != nil {
		return err
	}
	return o.print(target, p, "")
}

func (o *propReader) readTarget(ctx context.Context, target string) error {
	plain, peg, err := client.SplitPegTarget(target)
	if err != nil {
		return err
	}
	operative := o.rev
	if operative.Kind == svn.RevisionUnspecified {
		operative = peg
	}
	if o.inherit && !isURL(plain) {
		var committed bool
		operative, committed, err = o.workingRevision(ctx, plain, operative)
		if err != nil || !committed {
			return err
		}
	}
	if !isURL(plain) && (operative.Kind == svn.RevisionUnspecified || operative.Kind == svn.RevisionWorking || operative.Kind == svn.RevisionBase) {
		target = plain
	}
	inherit := o.inherit
	err = o.cmd.client.WalkTargets(ctx, target, operative, o.depth, func(path string) error {
		inheritHere := inherit
		inherit = false // only for the root
		label := path
		if path == target {
			label = plain
		} else if isURL(path) {
			label = strings.TrimSuffix(path, "@")
		}
		if !filepath.IsAbs(plain) {
			label = o.cmd.displayPath(label)
		}
		return o.readPath(ctx, path, label, operative, inheritHere)
	})
	return targetError(plain, operative, err)
}

// workingRevision replaces BASE by its number. It reports false for a node without a revision.
func (o *propReader) workingRevision(ctx context.Context, path string, operative svn.Revision) (svn.Revision, bool, error) {
	if operative.Kind != svn.RevisionBase && operative.Kind != svn.RevisionCommitted {
		return operative, true, nil
	}
	info, err := o.cmd.client.WorkingInfo(ctx, path)
	if err != nil {
		return operative, false, err
	}
	if !info.Revision.IsValid() && !info.ChangedRevision.IsValid() {
		return operative, false, nil
	}
	if operative.Kind == svn.RevisionBase {
		operative = svn.Revision{Kind: svn.RevisionNumber, Number: info.Revision}
	}
	return operative, true, nil
}

func (o *propReader) readPath(ctx context.Context, path, label string, operative svn.Revision, inherit bool) error {
	if match, err := o.cmd.matchesChangelist(ctx, path, o.filters); !match {
		return err
	}
	p, err := o.properties(ctx, path, operative)
	if err != nil {
		return err
	}
	if inherit {
		items, err := o.cmd.client.InheritedProperties(ctx, path, operative)
		if err != nil {
			return err
		}
		for _, item := range items {
			if err = o.print(item.Path, item.Props, label); err != nil {
				return err
			}
		}
	}
	return o.print(label, p, "")
}

func (o *propReader) properties(ctx context.Context, path string, operative svn.Revision) (svn.Props, error) {
	opts := client.PropertyOptions{InfoOptions: client.InfoOptions{Revision: operative}}
	if !o.get {
		return o.cmd.client.PropList(ctx, path, opts)
	}
	v, ok, err := o.cmd.client.PropGet(ctx, path, o.name, opts)
	if err != nil || !ok {
		return nil, err
	}
	return svn.Props{o.name: v}, nil
}

// targetError names a working copy path without a node as unversioned.
func targetError(plain string, operative svn.Revision, err error) error {
	if !errors.Is(err, svn.ErrWCPathNotFound) || isURL(plain) || operative.Kind != svn.RevisionUnspecified {
		return err
	}
	if abs, absErr := filepath.Abs(plain); absErr == nil {
		plain = abs
	}
	return svn.NewError(svn.ErrUnversionedResource, fmt.Sprintf("'%s' is not under version control", plain))
}

func (o *propReader) print(target string, p svn.Props, inheritedBy string) error {
	if o.get {
		v, ok := p[o.name]
		if !ok {
			return o.notFound(target)
		}
		p = svn.Props{o.name: v}
	}
	if len(p) == 0 && !o.revprop {
		return nil
	}
	if o.xml {
		return o.printXML(target, p, inheritedBy)
	}
	o.printHeading(target, inheritedBy)
	for _, key := range sortedPropertyNames(p) {
		if !o.get || o.verbose {
			o.printProperty(key, p[key])
		} else if err := o.printValue(target, key, p[key]); err != nil {
			return err
		}
	}
	return nil
}

func (o *propReader) notFound(target string) error {
	if o.revprop {
		return svn.NewError(svn.ErrPropertyNotFound, fmt.Sprintf("Property '%s' not found on revision %s", o.name, o.revision))
	}
	if o.depth > svn.DepthEmpty || o.inherit {
		return nil
	}
	fmt.Fprintf(o.cmd.stderr, "%s: warning: W200017: Property '%s' not found on '%s'\n", diagnosticName(), o.name, target)
	return svn.ErrBase
}

func (o *propReader) printXML(target string, p svn.Props, inheritedBy string) error {
	names := sortedPropertyNames(p)
	entries := make([]propertyXML, 0, len(names))
	for _, key := range names {
		item := propertyXML{Name: key}
		if o.get || o.verbose {
			item = xmlProperty(key, p[key])
		}
		entries = append(entries, item)
	}
	if o.revprop {
		return o.writeXML(propertiesXML{Revision: &revisionXML{o.rev.Number, entries}})
	}
	if isURL(target) {
		target = svnpath.URICanonicalize(target)
	} else if o.get {
		// svn propget shows absolute paths here, unlike proplist.
		if abs, err := filepath.Abs(target); err == nil {
			target = abs
		}
	}
	item := propertiesXMLTarget{Path: target, Properties: entries}
	if inheritedBy != "" {
		item.Inherited, item.Properties = entries, nil
	}
	return o.writeXML(item)
}

func (o *propReader) printHeading(target, inheritedBy string) {
	if o.quiet || o.get && !o.verbose {
		return
	}
	switch {
	case o.revprop:
		fmt.Fprintf(o.cmd.stdout, "Unversioned properties on revision %d:\n", o.rev.Number)
	case inheritedBy != "":
		fmt.Fprintf(o.cmd.stdout, "Inherited properties on '%s',\nfrom '%s':\n", inheritedBy, target)
	default:
		fmt.Fprintf(o.cmd.stdout, "Properties on '%s':\n", target)
	}
}

func (o *propReader) printProperty(key string, value []byte) {
	fmt.Fprintf(o.cmd.stdout, "  %s\n", key)
	if o.verbose {
		fmt.Fprintf(o.cmd.stdout, "    %s\n", strings.ReplaceAll(string(value), "\n", "\n    "))
	}
}

func (o *propReader) printValue(target, key string, value []byte) error {
	out := o.cmd.stdout
	if o.multi {
		fmt.Fprintf(out, "%s - ", target)
	}
	if strings.HasPrefix(key, "svn:") && bytes.ContainsRune(value, '\r') {
		if err := props.Translate(bytes.NewReader(value), out, "native", nil, false, false); err != nil {
			return err
		}
	} else if _, err := out.Write(value); err != nil {
		return err
	}
	if !o.raw {
		fmt.Fprintln(out)
	}
	return nil
}

func (cmd *command) propset(ctx context.Context, args []string, remove bool) error {
	f := newFlagSet("propset", cmd.stderr)
	var filters stringListFlag
	f.Var(&filters, "changelist", "restrict to changelist")
	force := f.Bool("force", false, "force")
	file := f.String("file", "", "property value file")
	revprop := f.Bool("revprop", false, "revision property")
	r := f.String("revision", "", "revision")
	depth := depthFlag(f, svn.DepthEmpty)
	if err := f.Parse(args); err != nil {
		return fmt.Errorf("parse propset flags: %w", err)
	}
	name := f.Arg(0)
	if f.NArg() == 0 {
		return svn.ErrCLInsufficientArgs
	}
	targets := f.Args()[1:]
	var value []byte
	if !remove {
		var err error
		value, targets, err = cmd.propsetValue(name, *file, targets)
		if err != nil {
			return err
		}
	}
	if *revprop {
		return cmd.changeRevprop(ctx, defaultTargets(targets), *r, name, value, *force)
	}
	if !remove {
		if err := cmd.checkPropset(name, value, *force); err != nil {
			return err
		}
	}
	if *r != "" {
		return svn.ErrCLArgParsingError
	}
	if len(targets) == 0 && !remove {
		return svn.NewError(svn.ErrCLInsufficientArgs, fmt.Sprintf("Explicit target required ('%s' interpreted as prop value)", value))
	}
	targets = defaultTargets(targets)
	if err := trimUnpeggedTargets(targets); err != nil {
		return err
	}
	if err := checkLocalTargets(targets); err != nil {
		return err
	}
	for _, target := range targets {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := cmd.setProperties(ctx, target, *depth, filters, name, value, *force); err != nil {
			return err
		}
	}
	return nil
}

func checkLocalTargets(targets []string) error {
	if len(targets) == 0 {
		return nil
	}
	firstIsURL := isURL(targets[0])
	for _, target := range targets[1:] {
		if isURL(target) != firstIsURL {
			return svn.NewError(svn.ErrIllegalTarget, "Cannot mix repository and working copy targets")
		}
	}
	if firstIsURL {
		return svn.NewError(svn.ErrIllegalTarget, "Targets must be working copy paths")
	}
	return nil
}

func (cmd *command) setProperties(ctx context.Context, target string, depth svn.Depth, filters stringListFlag, name string, value []byte, force bool) error {
	err := cmd.client.EditProperties(ctx, target, depth, func(p string, set client.SetPropertyFunc) error {
		if match, err := cmd.matchesChangelist(ctx, p, filters); !match {
			return err
		}
		err := cmd.setProperty(set, p, name, value, force)
		if depth > svn.DepthEmpty && errors.Is(err, svn.ErrBadPropKind) {
			return nil
		}
		return err
	})
	if errors.Is(err, svn.ErrWCPathNotFound) {
		fmt.Fprintf(cmd.stdout, "'%s' is not under version control\n", cmd.displayPath(target))
	}
	return err
}

// propsetValue reads the value from file or, without one, from the first target. It returns the
// remaining targets.
func (cmd *command) propsetValue(name, file string, targets []string) ([]byte, []string, error) {
	if !props.ValidPropertyName(name) {
		return nil, nil, invalidPropertyName(name)
	}
	var value []byte
	if file != "" {
		var err error
		if value, err = readInput(cmd.stdin, file); err != nil {
			return nil, nil, err
		}
	} else {
		if len(targets) == 0 {
			return nil, nil, svn.ErrCLInsufficientArgs
		}
		value, targets = []byte(targets[0]), targets[1:]
	}
	if err := cmd.checkPropertyEncoding(name); err != nil {
		return nil, nil, err
	}
	if strings.HasPrefix(name, "svn:") {
		text, err := cmd.normalizedText(string(value), "property value")
		if err != nil {
			return nil, nil, err
		}
		value = []byte(text)
	}
	return value, targets, nil
}

func (cmd *command) changeRevprop(ctx context.Context, targets []string, r, name string, value []byte, force bool) error {
	rev, err := parseRevision(r)
	if err != nil {
		return err
	}
	// Validate only: the peg-aware client still needs any trailing escape.
	for _, target := range targets {
		if _, err = (targetRules{noPeg: true}).trimPeg(target); err != nil {
			return err
		}
	}
	rev, err = cmd.revpropRevision(ctx, targets, rev)
	if err != nil {
		return err
	}
	return cmd.client.ChangeRevisionProperty(ctx, targets[0], rev, name, value, nil, force)
}

// checkPropset warns about values that look like "off" and rejects misspelled svn: names.
func (cmd *command) checkPropset(name string, value []byte, force bool) error {
	if name == props.NeedsLock || name == props.Executable || name == props.Special {
		switch strings.ToLower(strings.TrimSpace(string(value))) {
		case "", "no", "off", "false", "0":
			fmt.Fprintf(cmd.stderr, "%s: warning: W125005: To turn off the %s property, use 'svn propdel';\nsetting the property to '%s' will not turn it off.\n", diagnosticName(), name, value)
		}
	}
	// svn/props.c: a near-miss prefix only matters for a known suffix.
	if force || len(name) <= 4 || name[3] != ':' || svn.IsSVNProp(name) {
		return nil
	}
	suggestion := "svn:" + name[4:]
	if !props.KnownNodeProperty(suggestion) {
		return nil
	}
	prefix := name[:3]
	for _, pair := range []string{prefix[:2], prefix[1:], prefix[:1] + prefix[2:]} {
		if pair == "sv" || pair == "sn" || pair == "vn" {
			return svn.NewError(svn.ErrClientPropertyName, fmt.Sprintf("'%s' is not a valid svn: property name; did you mean '%s'?", name, suggestion))
		}
	}
	return nil
}

func (cmd *command) setProperty(set client.SetPropertyFunc, path, name string, value []byte, force bool) error {
	if err := set(name, value, force); err != nil {
		return err
	}
	if name == props.MIMEType && props.IsBinaryMIMEType(string(value)) && looksLikeText(path) {
		fmt.Fprintf(cmd.stderr, "%s: warning: '%s' is a binary mime-type but file '%s' looks like text; diff, merge, blame, and other operations will stop working on this file\n", diagnosticName(), value, path)
	}
	return nil
}

func looksLikeText(path string) bool {
	if stat, err := os.Lstat(path); err != nil || !stat.Mode().IsRegular() {
		return false
	}
	file, err := os.Open(path) //nolint:gosec // the user names the working copy file
	if err != nil {
		return false
	}
	defer func() { _ = file.Close() }()
	const mimeSampleBytes = 1024
	sample, err := io.ReadAll(io.LimitReader(file, mimeSampleBytes))
	return err == nil && len(sample) > 0 && !props.IsBinaryMIMEType(props.DetectMIMEType("", sample))
}

// propertyEdit holds the propedit options that apply to every target.
type propertyEdit struct {
	name           string
	rev            svn.Revision
	revprop, force bool
	revprops       func(string) svn.Props
}

func (cmd *command) propedit(ctx context.Context, args []string) error {
	f := newFlagSet("propedit", cmd.stderr)
	e := propertyEdit{revprops: commitProperties(f)}
	f.BoolVar(&e.revprop, "revprop", false, "revision property")
	r := f.String("revision", "", "revision")
	f.BoolVar(&e.force, "force", false, "force")
	if err := f.Parse(args); err != nil {
		return fmt.Errorf("parse propedit flags: %w", err)
	}
	if f.NArg() == 0 {
		return svn.ErrCLInsufficientArgs
	}
	e.name = f.Arg(0)
	if !props.ValidPropertyName(e.name) {
		return invalidPropertyName(e.name)
	}
	if err := cmd.checkPropertyEncoding(e.name); err != nil {
		return err
	}
	targets := defaultTargets(f.Args()[1:])
	var err error
	if e.rev, err = parseRevision(*r); err != nil {
		return err
	}
	if e.revprop {
		// Like propget, propedit takes a literal repository locator.
		targets[0] += "@"
		e.rev, err = cmd.revpropRevision(ctx, targets, e.rev)
		if err != nil {
			return err
		}
	} else if *r != "" {
		return svn.ErrCLArgParsingError
	} else if err = trimUnpeggedTargets(targets); err != nil {
		return err
	}
	// svn's propedit has no notifications, only the lines printed here.
	if cmd.client.Callbacks != nil {
		notifier := cmd.client.Callbacks.Notify
		cmd.client.Callbacks.Notify = nil
		defer func() { cmd.client.Callbacks.Notify = notifier }()
	}
	for _, target := range targets {
		if err = ctx.Err(); err != nil {
			return err
		}
		if err = cmd.editProperty(ctx, target, e); err != nil {
			return err
		}
	}
	return nil
}

func (cmd *command) editProperty(ctx context.Context, target string, e propertyEdit) error {
	p, info, err := cmd.editedProperties(ctx, target, e)
	if err != nil {
		return err
	}
	where, filename := fmt.Sprintf("'%s'", target), "svn-prop.tmp"
	if e.revprop {
		where, filename = fmt.Sprintf("revision %d", e.rev.Number), fmt.Sprintf("svn-revprop-r%d.tmp", e.rev.Number)
	}
	old := p[e.name]
	value, err := cmd.editPropertyValue(ctx, filename, e.name, old)
	if err != nil {
		return err
	}
	if bytes.Equal(value, old) {
		fmt.Fprintf(cmd.stdout, "No changes to property '%s' on %s\n", e.name, where)
		return nil
	}
	switch {
	case e.revprop:
		err = cmd.client.ChangeRevisionProperty(ctx, target, e.rev, e.name, value, &old, e.force)
	case info != nil:
		var commit *ra.CommitInfo
		if commit, err = cmd.commitProperty(ctx, info, e, value); err == nil {
			defer cmd.printCommitted(commit)
		}
	default:
		err = cmd.client.SetProperty(ctx, target, e.name, value, e.force)
	}
	if err == nil {
		fmt.Fprintf(cmd.stdout, "Set new value for property '%s' on %s\n", e.name, where)
	}
	return err
}

// editedProperties also returns the node information of a URL target.
func (cmd *command) editedProperties(ctx context.Context, target string, e propertyEdit) (svn.Props, *client.Info, error) {
	if e.revprop {
		p, err := cmd.client.RevisionProperties(ctx, target, e.rev)
		return p, nil, err
	}
	opts := client.PropertyOptions{}
	var info *client.Info
	if isURL(target) {
		var err error
		// URL reads parse pegs, unlike working-copy property access.
		target += "@"
		info, err = cmd.client.Info(ctx, target, client.InfoOptions{})
		if err != nil {
			return nil, nil, err
		}
		opts.Revision = svn.Revision{Kind: svn.RevisionNumber, Number: info.Revision}
	}
	p, err := cmd.client.PropList(ctx, target, opts)
	return p, info, targetError(target, opts.Revision, err)
}

func (cmd *command) editPropertyValue(ctx context.Context, filename, name string, value []byte) ([]byte, error) {
	if cmd.global.encoding != "" {
		encoded, err := cmd.convertText(string(value), true)
		if err != nil {
			return nil, err
		}
		value = []byte(encoded)
	}
	value, err := cmd.editValue(ctx, cmd.global.editor, filename, value)
	if err != nil || !strings.HasPrefix(name, "svn:") {
		return value, err
	}
	text, err := cmd.normalizedText(string(value), "property value")
	return []byte(text), err
}

func (cmd *command) commitProperty(ctx context.Context, info *client.Info, e propertyEdit, value []byte) (*ra.CommitInfo, error) {
	if !e.force {
		var err error
		value, err = props.Canonicalize(e.name, value, info.Kind)
		if err != nil {
			return nil, err
		}
	}
	logText, err := cmd.logMessage(ctx)
	if err != nil {
		return nil, err
	}
	commit, err := cmd.client.Mucc(ctx, info.RepositoryRoot, []client.Action{{Kind: client.ActionSetProperty, Path: info.URL, PropertyName: e.name, PropertyValue: value, NodeKind: info.Kind}}, client.MuccOptions{BaseRevision: info.Revision, RevisionProperties: e.revprops(logText)})
	if err != nil {
		return nil, fmt.Errorf("commit property: %w", err)
	}
	return commit, nil
}

func (cmd *command) editValue(ctx context.Context, editor, filename string, old []byte) ([]byte, error) {
	parts, err := cmdsplit.Split(firstNonempty(editor, os.Getenv("SVN_EDITOR"), os.Getenv("VISUAL"), os.Getenv("EDITOR")))
	if err != nil {
		return nil, fmt.Errorf("parse editor command: %w", err)
	}
	if len(parts) == 0 {
		return nil, errors.New("no editor configured; use --editor-cmd or SVN_EDITOR")
	}
	dir, err := os.MkdirTemp("", "gosvn-edit-*")
	if err != nil {
		return nil, fmt.Errorf("create editor temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	name := filepath.Join(dir, filename)
	if err = os.WriteFile(name, old, 0o600); err != nil {
		return nil, fmt.Errorf("write editor temp file: %w", err)
	}
	process := exec.CommandContext(ctx, parts[0], append(parts[1:], name)...) //nolint:gosec // user-configured editor command
	process.Stdin, process.Stdout, process.Stderr = cmd.stdin, cmd.stdout, cmd.stderr
	if err = process.Run(); err != nil {
		return nil, fmt.Errorf("%s: %w", process.String(), err)
	}
	edited, err := os.ReadFile(name) //nolint:gosec // temp file created in dir above
	if err != nil {
		return nil, fmt.Errorf("read edited value: %w", err)
	}
	return edited, nil
}
