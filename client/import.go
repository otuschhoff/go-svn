package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/wc"
)

// ImportOptions controls Client.Import.
type ImportOptions struct {
	RevisionProperties svn.Props
	Depth              svn.Depth
	Force              bool
	NoIgnore           bool
	Parents            bool
	GlobalIgnores      []string
	AutoProps          map[string]svn.Props
	ConfigAutoProps    map[string]string
	NoAutoProps        bool
}

// importer collects the actions that import a local tree.
type importer struct {
	client              *Client
	source, destination string
	options             ImportOptions
	dir                 bool     // the source is a directory
	autoProps           [][]byte // svn:auto-props values, outermost first
	localIgnores        []string // svn:ignore of the destination
	actions             []Action
	seen                map[string]bool
}

// Import commits the unversioned tree at source to destination, a path below repositoryURL.
func (client *Client) Import(ctx context.Context, source, repositoryURL, destination string, options ImportOptions) (*ra.CommitInfo, error) {
	stat, err := os.Lstat(source)
	if errors.Is(err, os.ErrNotExist) {
		return nil, svn.NewError(svn.ErrIllegalTarget, fmt.Sprintf("Can't stat '%s': %v", source, err))
	}
	if err != nil {
		return nil, fmt.Errorf("inspect import source: %w", err)
	}
	i := &importer{client: client, source: source, destination: destination, options: options, dir: stat.IsDir(), seen: map[string]bool{}}
	if !options.NoAutoProps || !options.NoIgnore {
		if err = i.readRules(ctx, repositoryURL); err != nil {
			return nil, err
		}
	}
	i.addDestination()
	err = filepath.WalkDir(source, func(filename string, entry os.DirEntry, walkErr error) error {
		return i.visit(ctx, filename, entry, walkErr)
	})
	if err != nil {
		return nil, err //nolint:wrapcheck // the callback reports the failed operation
	}
	if !i.dir {
		if err = i.addSourceFile(); err != nil {
			return nil, err
		}
	}
	if len(i.actions) == 0 {
		return &ra.CommitInfo{Revision: svn.InvalidRevnum}, nil
	}
	return client.Mucc(ctx, repositoryURL, i.actions, MuccOptions{RevisionProperties: options.RevisionProperties, BaseRevision: svn.InvalidRevnum})
}

// import.c:966: read rules once at the nearest existing directory.
func (i *importer) readRules(ctx context.Context, repositoryURL string) error {
	session, _, err := ra.Open(ctx, repositoryURL, i.client.Callbacks)
	if err != nil {
		return err
	}
	defer func() { _ = session.Close() }()
	rev, err := session.LatestRevision(ctx)
	if err != nil {
		return err
	}
	requested := strings.Trim(i.destination, "/")
	if !i.dir {
		requested = path.Dir(requested)
	}
	if requested == "." {
		requested = ""
	}
	dir, err := existingDirectory(ctx, session, requested, rev)
	if err != nil {
		return err
	}
	ancestors, err := session.GetInheritedProps(ctx, dir, rev)
	if err != nil {
		return err
	}
	_, _, p, err := session.GetDir(ctx, dir, rev, 0)
	if err != nil {
		return err
	}
	if dir == requested {
		i.localIgnores = strings.Fields(string(p[props.Ignore]))
	}
	i.options.GlobalIgnores = append([]string(nil), i.options.GlobalIgnores...)
	for _, item := range append(ancestors, ra.InheritedProps{Props: p}) {
		i.autoProps = append(i.autoProps, item.Props[props.AutoProps])
		i.options.GlobalIgnores = append(i.options.GlobalIgnores, strings.Fields(string(item.Props[props.GlobalIgnores]))...)
	}
	return nil
}

// existingDirectory returns dir or its nearest ancestor that is a directory.
func existingDirectory(ctx context.Context, session ra.Session, dir string, rev svn.Revnum) (string, error) {
	for dir != "." && dir != "" {
		kind, err := session.CheckPath(ctx, dir, rev)
		if err != nil {
			return "", err
		}
		if kind == svn.NodeDir {
			return dir, nil
		}
		parent := path.Dir(dir)
		if parent == dir {
			return "", svn.ErrRAIllegalURL
		}
		dir = parent
	}
	return "", nil
}

func (i *importer) addDirectory(name string) {
	name = strings.TrimPrefix(path.Clean("/"+name), "/")
	if name != "" && name != "." && !i.seen[name] {
		i.actions = append(i.actions, Action{Kind: ActionMkdir, Path: name, AllowExisting: true})
		i.seen[name] = true
	}
}

func (i *importer) addDestination() {
	if !i.options.Parents {
		if i.dir {
			i.addDirectory(i.destination)
		}
		return
	}
	parent := i.destination
	if !i.dir {
		parent = path.Dir(parent)
	}
	parts := strings.Split(strings.Trim(parent, "/"), "/")
	for index := range parts {
		i.addDirectory(strings.Join(parts[:index+1], "/"))
	}
}

func (i *importer) visit(ctx context.Context, filename string, entry os.DirEntry, walkErr error) error {
	if walkErr != nil {
		return walkErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	relative, err := filepath.Rel(i.source, filename)
	if err != nil {
		return fmt.Errorf("make import path relative: %w", err)
	}
	if relative == "." {
		return nil
	}
	if i.skipped(entry, relative) {
		if entry.IsDir() {
			return filepath.SkipDir
		}
		return nil
	}
	name := path.Join(i.destination, filepath.ToSlash(relative))
	if entry.IsDir() {
		i.addDirectory(name)
		return nil
	}
	return i.addFile(filename, name, entry.Name())
}

func (i *importer) skipped(entry os.DirEntry, relative string) bool {
	if entry.Name() == ".svn" && entry.IsDir() {
		return true
	}
	if !i.options.NoIgnore && (importIgnored(entry.Name(), i.options.GlobalIgnores) || filepath.Dir(relative) == "." && importIgnored(entry.Name(), i.localIgnores)) {
		return true
	}
	nested := filepath.Dir(relative) != "."
	switch i.options.Depth { //nolint:exhaustive // the other depths import everything
	case svn.DepthEmpty:
		return true
	case svn.DepthFiles:
		return nested || entry.IsDir()
	case svn.DepthImmediates:
		return nested
	default:
		return false
	}
}

func (i *importer) addFile(filename, destination, basename string) error {
	actions, err := importFileActions(filename, destination, basename, i.options, i.autoProps)
	i.actions = append(i.actions, actions...)
	return err
}

// addSourceFile adds a source that is a file. An ignored source leaves nothing to import.
func (i *importer) addSourceFile() error {
	name := filepath.Base(i.source)
	if !i.options.NoIgnore && (importIgnored(name, i.options.GlobalIgnores) || importIgnored(name, i.localIgnores)) {
		i.actions = nil
		return nil
	}
	return i.addFile(i.source, i.destination, name)
}

func importFileActions(filename, destination, basename string, options ImportOptions, sources [][]byte) ([]Action, error) {
	info, err := os.Lstat(filename)
	if err != nil {
		return nil, fmt.Errorf("inspect import file: %w", err)
	}
	if info.Mode()&os.ModeSymlink == 0 && !info.Mode().IsRegular() {
		if options.Force {
			return nil, nil
		}
		return nil, svn.NewError(svn.ErrNodeUnexpectedKind, fmt.Sprintf("unsupported filesystem node %s", filename))
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, linkErr := os.Readlink(filename)
		if linkErr != nil {
			return nil, fmt.Errorf("read import link: %w", linkErr)
		}
		properties := svn.Props{props.Special: []byte("*")}
		content := props.EncodeSpecial(target)
		return buildImportActions(destination, properties, Action{Kind: ActionPut, Path: destination, Content: content, RequireNew: true}), nil
	}
	properties, err := importProperties(filename, basename, info.Mode(), options, sources)
	if err != nil {
		return nil, err
	}
	style := string(properties[props.EOLStyle])
	if style == "native" {
		style = "LF"
	}
	keywordSpec := string(properties[props.Keywords])
	if style != "" {
		// Validate inconsistent EOLs up front before opening a repository commit editor.
		if err := validateImportEOL(filename, basename, style, keywordSpec); err != nil {
			return nil, err
		}
	}
	openFn := func() (io.ReadCloser, error) {
		return openImportStream(filename, basename, style, keywordSpec)
	}
	return buildImportActions(destination, properties, Action{Kind: ActionPut, Path: destination, OpenContent: openFn, RequireNew: true}), nil
}

// importProperties detects the properties of a file and applies the auto-props rules.
func importProperties(filename, basename string, mode os.FileMode, options ImportOptions, sources [][]byte) (svn.Props, error) {
	sample, err := readImportSample(filename)
	if err != nil {
		return nil, err
	}
	properties := make(svn.Props)
	const importOwnerExecBit os.FileMode = 0o100
	if mode&importOwnerExecBit != 0 {
		properties[props.Executable] = []byte{}
	}
	if detected := props.DetectMIMEType("", sample); props.IsBinaryMIMEType(detected) {
		properties[props.MIMEType] = []byte(detected)
	}
	if options.NoAutoProps {
		return properties, nil
	}
	if err = wc.ApplyAutoProps(basename, properties, options.ConfigAutoProps, sources); err != nil {
		return nil, err
	}
	for pattern, values := range options.AutoProps {
		if matched, _ := path.Match(pattern, basename); matched {
			for name, value := range values {
				properties[name] = append([]byte(nil), value...)
			}
		}
	}
	return properties, nil
}

func buildImportActions(destination string, properties svn.Props, put Action) []Action {
	actions := make([]Action, 0, 1+len(properties))
	actions = append(actions, put)
	for propertyName, value := range properties {
		actions = append(actions, Action{Kind: ActionSetProperty, Path: destination, PropertyName: propertyName, PropertyValue: value})
	}
	return actions
}

func readImportSample(filename string) ([]byte, error) {
	const binarySniffBytes = 8192
	f, err := os.Open(filename) //nolint:gosec // user-selected import source file
	if err != nil {
		return nil, fmt.Errorf("open import sample %s: %w", filename, err)
	}
	defer func() { _ = f.Close() }()
	var buf [binarySniffBytes]byte
	n, readErr := io.ReadFull(f, buf[:])
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		return nil, fmt.Errorf("read import sample %s: %w", filename, readErr)
	}
	return append([]byte(nil), buf[:n]...), nil
}

func validateImportEOL(filename, basename, style, keywordSpec string) error {
	f, err := os.Open(filename) //nolint:gosec // user-selected import source file
	if err != nil {
		return fmt.Errorf("open import file %s: %w", filename, err)
	}
	defer func() { _ = f.Close() }()
	keywords := props.ParseKeywords(keywordSpec, props.KeywordContext{Basename: basename})
	if err := props.DetranslateFile(f, io.Discard, style, keywords, true); err != nil {
		return fmt.Errorf("detranslate import file %s: %w", filename, err)
	}
	return nil
}

func openImportStream(filename, basename, style, keywordSpec string) (io.ReadCloser, error) {
	f, err := os.Open(filename) //nolint:gosec // user-selected import source file
	if err != nil {
		return nil, fmt.Errorf("open import stream %s: %w", filename, err)
	}
	if style == "" && keywordSpec == "" {
		return f, nil
	}
	pr, pw := io.Pipe()
	go func() {
		var detranslateErr error
		defer func() {
			_ = f.Close()
			if recover() != nil {
				detranslateErr = errors.New("client: import detranslate panic")
			}
			_ = pw.CloseWithError(detranslateErr)
		}()
		keywords := props.ParseKeywords(keywordSpec, props.KeywordContext{Basename: basename})
		detranslateErr = props.DetranslateFile(f, pw, style, keywords, true)
	}()
	return pr, nil
}

func importIgnored(name string, patterns []string) bool {
	for _, pattern := range patterns {
		if matched, _ := path.Match(pattern, name); matched {
			return true
		}
	}
	return false
}
