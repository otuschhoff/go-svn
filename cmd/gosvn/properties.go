package main

import (
	"bytes"
	"context"
	"encoding/base64"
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
	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
)

type revisionXML struct {
	Revision   svn.Revnum    `xml:"rev,attr"`
	Properties []propertyXML `xml:"property"`
}

func (cmd *command) propertyRevision(ctx context.Context, targets []string, value string, revprop bool) (svn.Revision, error) {
	r, err := parseRevision(value)
	if err != nil || !revprop {
		return r, err
	}
	if len(targets) != 1 {
		return r, &svn.Error{Code: svn.ErrCLArgParsingError, Message: "Wrong number of targets specified"}
	}
	if r.Kind == svn.RevisionNumber {
		return r, nil
	}
	if r.Kind == svn.RevisionHead || r.Kind == svn.RevisionDate {
		n, err := cmd.client.ResolveRevision(ctx, targets[0], r)
		return svn.Revision{Kind: svn.RevisionNumber, Number: n}, errctx.Wrap("resolve property revision", err)
	}
	return r, &svn.Error{Code: svn.ErrCLArgParsingError, Message: "Must specify the revision as a number, a date or 'HEAD' when operating on a revision property"}
}

func invalidPropertyName(name string) error {
	return &svn.Error{Code: svn.ErrClientPropertyName, Message: fmt.Sprintf("'%s' is not a valid Subversion property name", name)}
}

func xmlProperty(key string, value []byte) propertyXML {
	s := string(value)
	item := propertyXML{Name: key, Value: &s}
	if !utf8.Valid(value) || strings.IndexFunc(s, func(r rune) bool { return r < 32 && r != '\r' && r != '\n' && r != '\t' || r == 0xfffe || r == 0xffff }) >= 0 {
		item.Encoding = "base64"
		s = base64.StdEncoding.EncodeToString(value)
	}
	return item
}

func (cmd *command) matchesChangelist(ctx context.Context, p string, filters []string) (bool, error) {
	if len(filters) == 0 {
		return true, nil
	}
	info, err := cmd.client.WorkingInfo(ctx, p)
	if err != nil {
		return false, errctx.Wrap("read target changelist", err)
	}
	return info.WorkingCopy != nil && slices.Contains(filters, info.WorkingCopy.Changelist), nil
}

type propertyReader struct {
	cmd                      *command
	name                     string // Empty for proplist.
	filters                  stringListFlag
	revprop, inherit, multi  bool
	xml, quiet, verbose, raw bool
	depth                    svn.Depth
	revision                 string
	rev                      svn.Revision
	result                   propertiesXML
}

func (cmd *command) readProps(ctx context.Context, args []string, get bool) error {
	command := "proplist"
	if get {
		command = "propget"
	}
	f := newFlagSet(command, cmd.stderr)
	r := propertyReader{cmd: cmd}
	f.Var(&r.filters, "changelist", "restrict to changelist")
	f.BoolVar(&r.revprop, "revprop", false, "revision property")
	f.StringVar(&r.revision, "revision", "", "revision")
	depth := depthFlag(f, svn.DepthEmpty)
	f.BoolVar(&r.xml, "xml", false, "XML output")
	f.BoolVar(&r.quiet, "quiet", false, "omit headings")
	f.BoolVar(&r.inherit, "show-inherited-props", false, "show ancestor properties")
	f.BoolVar(&r.verbose, "verbose", false, "show values")
	f.BoolVar(&r.raw, "no-newline", false, "omit newline")
	f.BoolVar(&r.raw, "strict", false, "omit newline")
	if err := parseCommandFlags(f, args); err != nil {
		return err
	}
	r.depth = *depth
	targets := f.Args()
	if get {
		if len(targets) == 0 {
			return svn.ErrCLArgParsingError
		}
		if !props.ValidPropertyName(targets[0]) {
			return invalidPropertyName(targets[0])
		}
		r.name, targets = targets[0], targets[1:]
	}
	targets = defaultTargets(targets)
	if err := r.configure(ctx, targets); err != nil {
		return err
	}
	for _, target := range targets {
		if err := r.readTarget(ctx, target); err != nil {
			return err
		}
	}
	if r.xml {
		return writeXML(cmd.stdout, r.result)
	}
	return nil
}

func (r *propertyReader) configure(ctx context.Context, targets []string) error {
	if r.inherit && r.revprop {
		return svn.ErrCLMutuallyExclusiveArgs
	}
	r.multi = len(targets) > 1 || r.depth > svn.DepthEmpty || r.inherit
	if r.raw && (r.multi || r.xml) || r.name != "" && r.verbose && (r.raw || r.revprop || r.xml) {
		return svn.ErrCLArgParsingError
	}
	rev, err := r.cmd.propertyRevision(ctx, targets, r.revision, r.revprop)
	r.rev = rev
	return err
}

func (r *propertyReader) readTarget(ctx context.Context, target string) error {
	if r.revprop {
		p, err := r.cmd.client.RevisionProperties(ctx, target, r.rev)
		if err != nil {
			return errctx.Wrap("read revision properties", err)
		}
		return r.print(target, p, "")
	}
	plain, peg, err := client.SplitPegTarget(target)
	if err != nil {
		return errctx.Wrap("parse property target", err)
	}
	operative := r.rev
	if operative.Kind == svn.RevisionUnspecified {
		operative = peg
	}
	if (operative.Kind == svn.RevisionBase || operative.Kind == svn.RevisionCommitted) && r.inherit && !isURL(plain) {
		info, infoErr := r.cmd.client.WorkingInfo(ctx, plain)
		if infoErr != nil {
			return errctx.Wrap("read inherited property target", infoErr)
		}
		if !info.Revision.IsValid() && !info.ChangedRevision.IsValid() {
			return nil
		}
		if operative.Kind == svn.RevisionBase {
			operative = svn.Revision{Kind: svn.RevisionNumber, Number: info.Revision}
		}
	}
	return r.walk(ctx, target, plain, operative)
}

func (r *propertyReader) walk(ctx context.Context, target, plain string, operative svn.Revision) error {
	if operative.Kind == svn.RevisionUnspecified || operative.Kind == svn.RevisionWorking || operative.Kind == svn.RevisionBase {
		target = plain
	}
	inherit := r.inherit
	err := r.cmd.client.WalkTargets(ctx, target, operative, r.depth, func(path string) error {
		// Only the root inherits, even if the changelist filter excludes it.
		inheritHere := inherit
		inherit = false
		if match, matchErr := r.cmd.matchesChangelist(ctx, path, r.filters); !match {
			return matchErr
		}
		label := path
		if path == target {
			label = plain
		}
		return r.readNode(ctx, path, label, operative, filepath.IsAbs(plain), inheritHere)
	})
	if err != nil {
		return r.walkError(plain, operative, err)
	}
	return nil
}

// Proplist tolerates unversioned paths in multi-target output; propget does not.
func (r *propertyReader) walkError(plain string, operative svn.Revision, err error) error {
	if r.name == "" && errors.Is(err, svn.ErrUnversionedResource) {
		if r.multi {
			return nil
		}
		return &svn.Error{Code: svn.ErrIllegalTarget, Message: "Could not display properties of all targets because some targets are not versioned"}
	}
	if errors.Is(err, svn.ErrWCPathNotFound) {
		if r.name == "" && r.multi {
			return nil
		}
		if !isURL(plain) && operative.Kind == svn.RevisionUnspecified {
			return &svn.Error{Code: svn.ErrUnversionedResource, Message: fmt.Sprintf("'%s' is not under version control", plain)}
		}
	}
	return err
}

func (r *propertyReader) readNode(ctx context.Context, path, label string, operative svn.Revision, absolute, inherit bool) error {
	opts := client.PropertyOptions{InfoOptions: client.InfoOptions{Revision: operative}}
	var p svn.Props
	var err error
	if r.name == "" {
		p, err = r.cmd.client.PropList(ctx, path, opts)
	} else {
		var v []byte
		var ok bool
		v, ok, err = r.cmd.client.PropGet(ctx, path, r.name, opts)
		if ok {
			p = svn.Props{r.name: v}
		}
	}
	if err != nil {
		return errctx.Wrap("read node properties", err)
	}
	if !absolute {
		label = displayPath(label)
	}
	if inherit {
		if err = r.printInherited(ctx, path, label, operative); err != nil {
			return err
		}
	}
	return r.print(label, p, "")
}

func (r *propertyReader) printInherited(ctx context.Context, path, label string, operative svn.Revision) error {
	items, err := r.cmd.client.InheritedProperties(ctx, path, operative)
	if err != nil {
		return errctx.Wrap("read inherited properties", err)
	}
	for _, item := range items {
		if err = r.print(item.Path, item.Props, label); err != nil {
			return err
		}
	}
	return nil
}

func (r *propertyReader) print(target string, p svn.Props, inheritedBy string) error {
	if r.name != "" {
		v, ok := p[r.name]
		if !ok {
			return r.missing(target)
		}
		if !r.xml && !r.verbose {
			return r.printValue(target, v)
		}
		p = svn.Props{r.name: v}
	}
	if len(p) == 0 && !r.revprop {
		return nil
	}
	if r.xml {
		r.appendXML(target, p, inheritedBy)
		return nil
	}
	if !r.quiet {
		switch {
		case r.revprop:
			fmt.Fprintf(r.cmd.stdout, "Unversioned properties on revision %d:\n", r.rev.Number)
		case inheritedBy != "":
			fmt.Fprintf(r.cmd.stdout, "Inherited properties on '%s',\nfrom '%s':\n", inheritedBy, target)
		default:
			fmt.Fprintf(r.cmd.stdout, "Properties on '%s':\n", target)
		}
	}
	for _, key := range sortedPropertyNames(p) {
		fmt.Fprintf(r.cmd.stdout, "  %s\n", key)
		if r.verbose {
			fmt.Fprintf(r.cmd.stdout, "    %s\n", strings.ReplaceAll(string(p[key]), "\n", "\n    "))
		}
	}
	return nil
}

func (r *propertyReader) missing(target string) error {
	if r.revprop {
		return &svn.Error{Code: svn.ErrPropertyNotFound, Message: fmt.Sprintf("Property '%s' not found on revision %s", r.name, r.revision)}
	}
	if r.depth > svn.DepthEmpty || r.inherit {
		return nil
	}
	fmt.Fprintf(r.cmd.stderr, "%s: warning: W200017: Property '%s' not found on '%s'\n", diagnosticName(), r.name, target)
	return svn.ErrBase
}

func (r *propertyReader) printValue(target string, v []byte) error {
	if r.multi && !r.revprop {
		fmt.Fprintf(r.cmd.stdout, "%s - ", target)
	}
	if strings.HasPrefix(r.name, "svn:") && bytes.ContainsRune(v, '\r') {
		if err := props.Translate(bytes.NewReader(v), r.cmd.stdout, "native", nil, false, false); err != nil {
			return err //nolint:wrapcheck // Propagate translation and output failures through the target callback unchanged.
		}
	} else if _, err := r.cmd.stdout.Write(v); err != nil {
		return err //nolint:wrapcheck // The caller's writer error is the target callback result.
	}
	if !r.raw {
		fmt.Fprintln(r.cmd.stdout)
	}
	return nil
}

func (r *propertyReader) appendXML(target string, p svn.Props, inheritedBy string) {
	var entries []propertyXML
	for _, key := range sortedPropertyNames(p) {
		item := propertyXML{Name: key}
		if r.name != "" || r.verbose {
			item = xmlProperty(key, p[key])
		}
		entries = append(entries, item)
	}
	if r.revprop {
		r.result.Revision = &revisionXML{r.rev.Number, entries}
		return
	}
	item := propertiesXMLTarget{Path: target, Properties: entries}
	if inheritedBy != "" {
		item.Inherited, item.Properties = entries, nil
	}
	r.result.Targets = append(r.result.Targets, item)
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
	if err := parseCommandFlags(f, args); err != nil {
		return err
	}
	if f.NArg() == 0 {
		return svn.ErrCLArgParsingError
	}
	name := f.Arg(0)
	targets := f.Args()[1:]
	var value []byte
	if !remove {
		var err error
		value, targets, err = cmd.propertyValue(name, *file, targets)
		if err != nil {
			return err
		}
	}
	if *revprop {
		targets = defaultTargets(targets)
		rev, err := cmd.propertyRevision(ctx, targets, *r, true)
		if err != nil {
			return err
		}
		return errctx.Wrap("change revision property", cmd.client.ChangeRevisionProperty(ctx, targets[0], rev, name, value, nil, *force))
	}
	if !remove {
		if err := cmd.checkNodeProperty(name, value, *force); err != nil {
			return err
		}
	}
	if *r != "" || len(targets) == 0 && !remove {
		return svn.ErrCLArgParsingError
	}
	return cmd.setNodeProperties(ctx, defaultTargets(targets), filters, *depth, name, value, *force)
}

func (cmd *command) propertyValue(name, file string, args []string) ([]byte, []string, error) {
	if !props.ValidPropertyName(name) {
		return nil, nil, invalidPropertyName(name)
	}
	var value []byte
	if file != "" {
		data, err := readInput(cmd.stdin, file)
		if err != nil {
			return nil, nil, err
		}
		value = data
	} else {
		if len(args) == 0 {
			return nil, nil, svn.ErrCLArgParsingError
		}
		value, args = []byte(args[0]), args[1:]
	}
	if err := cmd.checkPropertyEncoding(name); err != nil {
		return nil, nil, err
	}
	value, err := cmd.normalizePropertyValue(name, value)
	return value, args, err
}

func (cmd *command) normalizePropertyValue(name string, value []byte) ([]byte, error) {
	if !strings.HasPrefix(name, "svn:") {
		return value, nil
	}
	text, err := cmd.normalizedText(string(value), "property value")
	if err != nil {
		return nil, err
	}
	return []byte(text), nil
}

func (cmd *command) checkNodeProperty(name string, value []byte, force bool) error {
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
			return &svn.Error{Code: svn.ErrClientPropertyName, Message: fmt.Sprintf("'%s' is not a valid svn: property name; did you mean '%s'?", name, suggestion)}
		}
	}
	return nil
}

func (cmd *command) setNodeProperties(ctx context.Context, targets, filters []string, depth svn.Depth, name string, value []byte, force bool) error {
	set := func(p string) error {
		if match, err := cmd.matchesChangelist(ctx, p, filters); !match {
			return err
		}
		err := cmd.client.SetProperty(ctx, p, name, value, force)
		if err == nil && name == props.MIMEType && props.IsBinaryMIMEType(string(value)) {
			cmd.warnBinaryMIME(p, value)
		}
		if depth > svn.DepthEmpty && errors.Is(err, svn.ErrBadPropKind) {
			return nil
		}
		return errctx.Wrap("set working copy property", err)
	}
	for _, target := range targets {
		if isURL(target) {
			return svn.ErrCLArgParsingError
		}
		if err := cmd.client.WalkTargets(ctx, target, svn.Revision{}, depth, set); err != nil {
			return errctx.Wrap("walk property targets", err)
		}
	}
	return nil
}

// Sampling is advisory: failure to read a file must not fail a successful propset.
func (cmd *command) warnBinaryMIME(p string, value []byte) {
	stat, err := os.Lstat(p)
	if err != nil || !stat.Mode().IsRegular() {
		return
	}
	file, err := os.Open(p) //nolint:gosec // Inspect the user-selected working copy file whose MIME type just changed.
	if err != nil {
		return
	}
	sample, err := io.ReadAll(io.LimitReader(file, 1024))
	_ = file.Close()
	if err == nil && len(sample) > 0 && !props.IsBinaryMIMEType(props.DetectMIMEType("", sample)) {
		fmt.Fprintf(cmd.stderr, "%s: warning: '%s' is a binary mime-type but file '%s' looks like text; diff, merge, blame, and other operations will stop working on this file\n", diagnosticName(), value, p)
	}
}

func (cmd *command) propedit(ctx context.Context, args []string) error {
	f := newFlagSet("propedit", cmd.stderr)
	revprops := commitProperties(f)
	revprop := f.Bool("revprop", false, "revision property")
	r := f.String("revision", "", "revision")
	force := f.Bool("force", false, "force")
	if err := parseCommandFlags(f, args); err != nil {
		return err
	}
	name := f.Arg(0)
	if !props.ValidPropertyName(name) {
		return invalidPropertyName(name)
	}
	if err := cmd.checkPropertyEncoding(name); err != nil {
		return err
	}
	targets := defaultTargets(f.Args()[1:])
	rev, err := cmd.propertyRevision(ctx, targets, *r, *revprop)
	if err != nil {
		return err
	}
	if *revprop {
		return cmd.editRevisionProperty(ctx, targets[0], rev, name, *force)
	}
	if *r != "" {
		return svn.ErrCLArgParsingError
	}
	for _, target := range targets {
		if err = cmd.editNodeProperty(ctx, target, name, *force, revprops); err != nil {
			return err
		}
	}
	return nil
}

func (cmd *command) editPropertyValue(ctx context.Context, name, filename string, old []byte) ([]byte, error) {
	input := old
	if cmd.global.encoding != "" {
		encoded, err := cmd.convertText(string(old), true)
		if err != nil {
			return nil, err
		}
		input = []byte(encoded)
	}
	value, err := cmd.editValue(ctx, cmd.global.editor, filename, input)
	if err != nil {
		return nil, err
	}
	return cmd.normalizePropertyValue(name, value)
}

func (cmd *command) editRevisionProperty(ctx context.Context, target string, rev svn.Revision, name string, force bool) error {
	p, err := cmd.client.RevisionProperties(ctx, target, rev)
	if err != nil {
		return errctx.Wrap("read revision properties for editing", err)
	}
	old := p[name]
	value, err := cmd.editPropertyValue(ctx, name, fmt.Sprintf("svn-revprop-r%d.tmp", rev.Number), old)
	if err != nil {
		return err
	}
	if bytes.Equal(value, old) {
		fmt.Fprintf(cmd.stdout, "No changes to property '%s' on revision %d\n", name, rev.Number)
		return nil
	}
	if err = cmd.client.ChangeRevisionProperty(ctx, target, rev, name, value, &old, force); err != nil {
		return errctx.Wrap("save edited revision property", err)
	}
	fmt.Fprintf(cmd.stdout, "Set new value for property '%s' on revision %d\n", name, rev.Number)
	return nil
}

func (cmd *command) editNodeProperty(ctx context.Context, target, name string, force bool, revprops func(string) svn.Props) error {
	var info *client.Info
	var opts client.PropertyOptions
	if isURL(target) {
		var err error
		info, err = cmd.client.Info(ctx, target, client.InfoOptions{})
		if err != nil {
			return errctx.Wrap("resolve property edit target", err)
		}
		opts.Revision = svn.Revision{Kind: svn.RevisionNumber, Number: info.Revision}
	}
	p, err := cmd.client.PropList(ctx, target, opts)
	if err != nil {
		return errctx.Wrap("read node properties for editing", err)
	}
	value, err := cmd.editPropertyValue(ctx, name, "svn-prop.tmp", p[name])
	if err != nil {
		return err
	}
	if bytes.Equal(value, p[name]) {
		fmt.Fprintf(cmd.stdout, "No changes to property '%s' on '%s'\n", name, target)
		return nil
	}
	if info == nil {
		return errctx.Wrap("save edited working copy property", cmd.client.SetProperty(ctx, target, name, value, force))
	}
	if !force {
		value, err = props.Canonicalize(name, value, info.Kind)
		if err != nil {
			return errctx.Wrap("canonicalize edited property", err)
		}
	}
	logText, err := cmd.logMessage(ctx)
	if err != nil {
		return err
	}
	commit, err := cmd.client.Mucc(ctx, info.RepositoryRoot, []client.Action{{Kind: client.ActionSetProperty, Path: info.URL, PropertyName: name, PropertyValue: value, NodeKind: info.Kind}}, client.MuccOptions{BaseRevision: info.Revision, RevisionProperties: revprops(logText)})
	if err != nil {
		return fmt.Errorf("commit property: %w", err)
	}
	fmt.Fprintf(cmd.stdout, "Committing transaction...\nCommitted revision %d.\n", commit.Revision)
	return nil
}

func (cmd *command) editValue(ctx context.Context, editor, filename string, old []byte) ([]byte, error) {
	parts, err := cmdsplit.Split(firstNonempty(editor, os.Getenv("SVN_EDITOR"), os.Getenv("VISUAL"), os.Getenv("EDITOR")))
	if err != nil {
		return nil, fmt.Errorf("parse editor command: %w", err)
	}
	if len(parts) == 0 {
		return nil, fmt.Errorf("no editor configured; use --editor-cmd or SVN_EDITOR")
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
