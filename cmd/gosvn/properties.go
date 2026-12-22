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
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
)

type revisionXML struct {
	Revision   svn.Revnum    `xml:"rev,attr"`
	Properties []propertyXML `xml:"property"`
}

func (cmd *command) revpropRevision(ctx context.Context, targets []string, r svn.Revision) (svn.Revision, error) {
	if len(targets) != 1 {
		return r, svn.NewError(svn.ErrCLArgParsingError, "Wrong number of targets specified")
	}
	switch r.Kind {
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
		return false, err
	}
	return info.WorkingCopy != nil && slices.Contains(filters, info.WorkingCopy.Changelist), nil
}

func (cmd *command) readProps(ctx context.Context, args []string, get bool) error {
	command := "proplist"
	if get {
		command = "propget"
	}
	f := newFlagSet(command, cmd.stderr)
	var filters stringListFlag
	f.Var(&filters, "changelist", "restrict to changelist")
	revprop := f.Bool("revprop", false, "revision property")
	r := f.String("revision", "", "revision")
	depth := depthFlag(f, svn.DepthEmpty)
	xmlOut := f.Bool("xml", false, "XML output")
	quiet := f.Bool("quiet", false, "omit headings")
	inherit := f.Bool("show-inherited-props", false, "show ancestor properties")
	verbose := f.Bool("verbose", false, "show values")
	raw := f.Bool("no-newline", false, "omit newline")
	f.BoolVar(raw, "strict", false, "omit newline")
	if err := f.Parse(args); err != nil {
		return err
	}
	targets := f.Args()
	name := ""
	if get {
		if len(targets) == 0 {
			return svn.ErrCLArgParsingError
		}
		if !props.ValidPropertyName(targets[0]) {
			return invalidPropertyName(targets[0])
		}
		name, targets = targets[0], targets[1:]
	}
	targets = defaultTargets(targets)
	if *inherit && *revprop {
		return svn.ErrCLMutuallyExclusiveArgs
	}
	multi := len(targets) > 1 || *depth > svn.DepthEmpty || *inherit
	if *raw && (multi || *xmlOut) || get && *verbose && (*raw || *revprop || *xmlOut) {
		return svn.ErrCLArgParsingError
	}
	rev, err := parseRevision(*r)
	if err != nil {
		return err
	}
	if *revprop {
		rev, err = cmd.revpropRevision(ctx, targets, rev)
		if err != nil {
			return err
		}
	}
	result := propertiesXML{}
	printProps := func(target string, p svn.Props, inheritedBy string) error {
		if get {
			v, ok := p[name]
			if !ok {
				if *revprop {
					return svn.NewError(svn.ErrPropertyNotFound, fmt.Sprintf("Property '%s' not found on revision %s", name, *r))
				}
				if *depth > svn.DepthEmpty || *inherit {
					return nil
				}
				fmt.Fprintf(cmd.stderr, "%s: warning: W200017: Property '%s' not found on '%s'\n", diagnosticName(), name, target)
				return svn.ErrBase
			}
			p = svn.Props{name: v}
		}
		if len(p) == 0 && !*revprop {
			return nil
		}
		if !*xmlOut && !*quiet && (!get || *verbose) {
			switch {
			case *revprop:
				fmt.Fprintf(cmd.stdout, "Unversioned properties on revision %d:\n", rev.Number)
			case inheritedBy != "":
				fmt.Fprintf(cmd.stdout, "Inherited properties on '%s',\nfrom '%s':\n", inheritedBy, target)
			default:
				fmt.Fprintf(cmd.stdout, "Properties on '%s':\n", target)
			}
		}
		var entries []propertyXML
		for _, key := range sortedPropertyNames(p) {
			v := p[key]
			if *xmlOut {
				item := propertyXML{Name: key}
				if get || *verbose {
					item = xmlProperty(key, v)
				}
				entries = append(entries, item)
				continue
			}
			if get && !*verbose {
				if multi && !*revprop {
					fmt.Fprintf(cmd.stdout, "%s - ", target)
				}
				if strings.HasPrefix(key, "svn:") && bytes.ContainsRune(v, '\r') {
					if err := props.Translate(bytes.NewReader(v), cmd.stdout, "native", nil, false, false); err != nil {
						return err
					}
				} else if _, err := cmd.stdout.Write(v); err != nil {
					return err
				}
				if !*raw {
					fmt.Fprintln(cmd.stdout)
				}
			} else {
				fmt.Fprintf(cmd.stdout, "  %s\n", key)
				if *verbose {
					fmt.Fprintf(cmd.stdout, "    %s\n", strings.ReplaceAll(string(v), "\n", "\n    "))
				}
			}
		}
		if *xmlOut {
			if *revprop {
				result.Revision = &revisionXML{rev.Number, entries}
			} else {
				item := propertiesXMLTarget{Path: target, Properties: entries}
				if inheritedBy != "" {
					item.Inherited, item.Properties = entries, nil
				}
				result.Targets = append(result.Targets, item)
			}
		}
		return nil
	}
	for _, target := range targets {
		if *revprop {
			p, err := cmd.client.RevisionProperties(ctx, target, rev)
			if err != nil {
				return err
			}
			if err = printProps(target, p, ""); err != nil {
				return err
			}
			continue
		}
		plain, peg, err := client.SplitPegTarget(target)
		if err != nil {
			return err
		}
		operative := rev
		if operative.Kind == svn.RevisionUnspecified {
			operative = peg
		}
		if (operative.Kind == svn.RevisionBase || operative.Kind == svn.RevisionCommitted) && *inherit && !isURL(plain) {
			info, err := cmd.client.WorkingInfo(ctx, plain)
			if err != nil {
				return err
			}
			if !info.Revision.IsValid() && !info.ChangedRevision.IsValid() {
				continue
			}
			if operative.Kind == svn.RevisionBase {
				operative = svn.Revision{Kind: svn.RevisionNumber, Number: info.Revision}
			}
		}
		if operative.Kind == svn.RevisionUnspecified || operative.Kind == svn.RevisionWorking || operative.Kind == svn.RevisionBase {
			target = plain
		}
		root := true
		err = cmd.client.WalkTargets(ctx, target, operative, *depth, func(path string) error {
			inheritHere := root && *inherit
			root = false
			if match, matchesChangelistErr := cmd.matchesChangelist(ctx, path, filters); !match {
				return matchesChangelistErr
			}
			label := path
			if path == target {
				label = plain
			}
			opts := client.PropertyOptions{InfoOptions: client.InfoOptions{Revision: operative}}
			var p svn.Props
			var err error
			if get {
				var v []byte
				var ok bool
				v, ok, err = cmd.client.PropGet(ctx, path, name, opts)
				if ok {
					p = svn.Props{name: v}
				}
			} else {
				p, err = cmd.client.PropList(ctx, path, opts)
			}
			if err != nil {
				return err
			}
			if !filepath.IsAbs(plain) {
				label = displayPath(label)
			}
			if inheritHere {
				items, err := cmd.client.InheritedProperties(ctx, path, operative)
				if err != nil {
					return err
				}
				for _, item := range items {
					if err := printProps(item.Path, item.Props, label); err != nil {
						return err
					}
				}
			}
			return printProps(label, p, "")
		})
		if !get && errors.Is(err, svn.ErrUnversionedResource) {
			if multi {
				continue
			}
			return svn.NewError(svn.ErrIllegalTarget, "Could not display properties of all targets because some targets are not versioned")
		}
		if errors.Is(err, svn.ErrWCPathNotFound) {
			if !get && multi {
				continue
			}
			if !isURL(plain) && operative.Kind == svn.RevisionUnspecified {
				return svn.NewError(svn.ErrUnversionedResource, fmt.Sprintf("'%s' is not under version control", plain))
			}
		}
		if err != nil {
			return err
		}
	}
	if *xmlOut {
		return writeXML(cmd.stdout, result)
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
		return err
	}
	name := f.Arg(0)
	if f.NArg() == 0 {
		return svn.ErrCLArgParsingError
	}
	if !remove && !props.ValidPropertyName(name) {
		return invalidPropertyName(name)
	}
	targets := f.Args()[1:]
	var value []byte
	if !remove {
		if *file != "" {
			data, err := readInput(cmd.stdin, *file)
			if err != nil {
				return err
			}
			value = data
		} else {
			if len(targets) == 0 {
				return svn.ErrCLArgParsingError
			}
			value, targets = []byte(targets[0]), targets[1:]
		}
		if err := cmd.checkPropertyEncoding(name); err != nil {
			return err
		}
		if strings.HasPrefix(name, "svn:") {
			text, err := cmd.normalizedText(string(value), "property value")
			if err != nil {
				return err
			}
			value = []byte(text)
		}
	}
	if *revprop {
		targets = defaultTargets(targets)
		rev, err := parseRevision(*r)
		if err != nil {
			return err
		}
		rev, err = cmd.revpropRevision(ctx, targets, rev)
		if err != nil {
			return err
		}
		return cmd.client.ChangeRevisionProperty(ctx, targets[0], rev, name, value, nil, *force)
	}
	if !remove && (name == props.NeedsLock || name == props.Executable || name == props.Special) {
		switch strings.ToLower(strings.TrimSpace(string(value))) {
		case "", "no", "off", "false", "0":
			fmt.Fprintf(cmd.stderr, "%s: warning: W125005: To turn off the %s property, use 'svn propdel';\nsetting the property to '%s' will not turn it off.\n", diagnosticName(), name, value)
		}
	}
	// svn/props.c: a near-miss prefix only matters for a known suffix.
	if !remove && !*force && len(name) > 4 && name[3] == ':' && !svn.IsSVNProp(name) {
		suggestion := "svn:" + name[4:]
		prefix := name[:3]
		if props.KnownNodeProperty(suggestion) {
			for _, pair := range []string{prefix[:2], prefix[1:], prefix[:1] + prefix[2:]} {
				if pair == "sv" || pair == "sn" || pair == "vn" {
					return svn.NewError(svn.ErrClientPropertyName, fmt.Sprintf("'%s' is not a valid svn: property name; did you mean '%s'?", name, suggestion))
				}
			}
		}
	}
	if *r != "" || len(targets) == 0 && !remove {
		return svn.ErrCLArgParsingError
	}
	for _, target := range defaultTargets(targets) {
		if isURL(target) {
			return svn.ErrCLArgParsingError
		}
		err := cmd.client.WalkTargets(ctx, target, svn.Revision{}, *depth, func(p string) error {
			if match, err := cmd.matchesChangelist(ctx, p, filters); !match {
				return err
			}
			err := cmd.client.SetProperty(ctx, p, name, value, *force)
			if err == nil && name == props.MIMEType && props.IsBinaryMIMEType(string(value)) {
				if stat, lstatErr := os.Lstat(p); lstatErr == nil && stat.Mode().IsRegular() {
					if file, err := os.Open(p); err == nil {
						sample, err := io.ReadAll(io.LimitReader(file, 1024))
						file.Close()
						if err == nil && len(sample) > 0 && !props.IsBinaryMIMEType(props.DetectMIMEType("", sample)) {
							fmt.Fprintf(cmd.stderr, "%s: warning: '%s' is a binary mime-type but file '%s' looks like text; diff, merge, blame, and other operations will stop working on this file\n", diagnosticName(), value, p)
						}
					}
				}
			}
			if *depth > svn.DepthEmpty && errors.Is(err, svn.ErrBadPropKind) {
				return nil
			}
			return err
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (cmd *command) propedit(ctx context.Context, args []string) error {
	f := newFlagSet("propedit", cmd.stderr)
	revprops := commitProperties(f)
	revprop := f.Bool("revprop", false, "revision property")
	r := f.String("revision", "", "revision")
	force := f.Bool("force", false, "force")
	if err := f.Parse(args); err != nil {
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
	rev, err := parseRevision(*r)
	if err != nil {
		return err
	}
	if *revprop {
		rev, err = cmd.revpropRevision(ctx, targets, rev)
		if err != nil {
			return err
		}
	} else if *r != "" {
		return svn.ErrCLArgParsingError
	}
	for _, target := range targets {
		var p svn.Props
		var info *client.Info
		where := fmt.Sprintf("'%s'", target)
		if *revprop {
			p, err = cmd.client.RevisionProperties(ctx, target, rev)
			where = fmt.Sprintf("revision %d", rev.Number)
		} else {
			opts := client.PropertyOptions{}
			if isURL(target) {
				info, err = cmd.client.Info(ctx, target, client.InfoOptions{})
				if err != nil {
					return err
				}
				opts.Revision = svn.Revision{Kind: svn.RevisionNumber, Number: info.Revision}
			}
			p, err = cmd.client.PropList(ctx, target, opts)
		}
		if err != nil {
			return err
		}
		old := p[name]
		filename := "svn-prop.tmp"
		if *revprop {
			filename = fmt.Sprintf("svn-revprop-r%d.tmp", rev.Number)
		}
		input := old
		if cmd.global.encoding != "" {
			encoded, err := cmd.convertText(string(old), true)
			if err != nil {
				return err
			}
			input = []byte(encoded)
		}
		value, err := cmd.editValue(ctx, cmd.global.editor, filename, input)
		if err == nil && strings.HasPrefix(name, "svn:") {
			var text string
			text, err = cmd.normalizedText(string(value), "property value")
			value = []byte(text)
		}
		if err != nil {
			return err
		}
		if bytes.Equal(value, old) {
			fmt.Fprintf(cmd.stdout, "No changes to property '%s' on %s\n", name, where)
			continue
		}
		switch {
		case *revprop:
			err = cmd.client.ChangeRevisionProperty(ctx, target, rev, name, value, &old, *force)
			if err == nil {
				fmt.Fprintf(cmd.stdout, "Set new value for property '%s' on %s\n", name, where)
			}
		case info != nil:
			if !*force {
				value, err = props.Canonicalize(name, value, info.Kind)
				if err != nil {
					return err
				}
			}
			logText, logErr := cmd.logMessage(ctx)
			if logErr != nil {
				return logErr
			}
			commit, commitErr := cmd.client.Mucc(ctx, info.RepositoryRoot, []client.Action{{Kind: client.ActionSetProperty, Path: info.URL, PropertyName: name, PropertyValue: value, NodeKind: info.Kind}}, client.MuccOptions{BaseRevision: info.Revision, RevisionProperties: revprops(logText)})
			if commitErr != nil {
				return fmt.Errorf("commit property: %w", commitErr)
			}
			fmt.Fprintf(cmd.stdout, "Committing transaction...\nCommitted revision %d.\n", commit.Revision)
		default:
			err = cmd.client.SetProperty(ctx, target, name, value, *force)
		}
		if err != nil {
			return err
		}
	}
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
