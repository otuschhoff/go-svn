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

	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/wc"
)

// ImportOptions controls which local paths and properties are committed by Import.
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

// Import commits a local file or directory tree without creating a working copy.
func (client *Client) Import(ctx context.Context, source, repositoryURL, destination string, options ImportOptions) (*ra.CommitInfo, error) {
	stat, err := os.Lstat(source)
	if errors.Is(err, os.ErrNotExist) {
		return nil, &svn.Error{Code: svn.ErrIllegalTarget, Message: fmt.Sprintf("Can't stat '%s': %v", source, err)}
	}
	if err != nil {
		return nil, errctx.Wrap("stat import source", err)
	}
	plan := importPlan{options: options, seenDirectories: make(map[string]bool)}
	if !options.NoAutoProps || !options.NoIgnore {
		session, _, openErr := ra.Open(ctx, repositoryURL, client.Callbacks)
		if openErr != nil {
			return nil, errctx.Wrap("open import repository", openErr)
		}
		defer func() { _ = session.Close() }()
		if rulesErr := plan.readRules(ctx, session, destination, stat.IsDir()); rulesErr != nil {
			return nil, rulesErr
		}
	}
	plan.addParents(destination, stat.IsDir())
	if err := plan.walk(source, destination); err != nil {
		return nil, err
	}
	if !stat.IsDir() {
		name := filepath.Base(source)
		if plan.ignored(name, true) {
			return &ra.CommitInfo{Revision: svn.InvalidRevnum}, nil
		}
		if err := plan.addFile(source, destination, name); err != nil {
			return nil, err
		}
	}
	if len(plan.actions) == 0 {
		return &ra.CommitInfo{Revision: svn.InvalidRevnum}, nil
	}
	return client.Mucc(ctx, repositoryURL, plan.actions, MuccOptions{RevisionProperties: options.RevisionProperties, BaseRevision: svn.InvalidRevnum})
}

type importPlan struct {
	options         ImportOptions
	sources         [][]byte
	localIgnores    []string
	seenDirectories map[string]bool
	actions         []Action
}

// import.c:966: read rules once at the nearest existing directory.
func (plan *importPlan) readRules(ctx context.Context, session ra.Session, destination string, isDir bool) error {
	rev, err := session.LatestRevision(ctx)
	if err != nil {
		return errctx.Wrap("get import rules revision", err)
	}
	requested := strings.Trim(destination, "/")
	if !isDir {
		requested = path.Dir(requested)
	}
	if requested == "." {
		requested = ""
	}
	dir, err := existingImportDirectory(ctx, session, requested, rev)
	if err != nil {
		return err
	}
	ancestors, err := session.GetInheritedProps(ctx, dir, rev)
	if err != nil {
		return errctx.Wrap("get inherited import properties", err)
	}
	_, _, p, err := session.GetDir(ctx, dir, rev, 0)
	if err != nil {
		return errctx.Wrap("get import directory properties", err)
	}
	if dir == requested {
		plan.localIgnores = strings.Fields(string(p[props.Ignore]))
	}
	ignores := append([]string(nil), plan.options.GlobalIgnores...)
	for _, item := range append(ancestors, ra.InheritedProps{Props: p}) {
		plan.sources = append(plan.sources, item.Props[props.AutoProps])
		ignores = append(ignores, strings.Fields(string(item.Props[props.GlobalIgnores]))...)
	}
	plan.options.GlobalIgnores = ignores
	return nil
}

func existingImportDirectory(ctx context.Context, session ra.Session, dir string, rev svn.Revnum) (string, error) {
	for dir != "." && dir != "" {
		kind, checkErr := session.CheckPath(ctx, dir, rev)
		if checkErr != nil {
			return "", errctx.Wrap("check import ancestor", checkErr)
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

func (plan *importPlan) addDirectory(name string) {
	name = strings.TrimPrefix(path.Clean("/"+name), "/")
	if name != "" && name != "." && !plan.seenDirectories[name] {
		plan.actions = append(plan.actions, Action{Kind: ActionMkdir, Path: name, AllowExisting: true})
		plan.seenDirectories[name] = true
	}
}

func (plan *importPlan) addParents(destination string, isDir bool) {
	if plan.options.Parents {
		if !isDir {
			destination = path.Dir(destination)
		}
		parts := strings.Split(strings.Trim(destination, "/"), "/")
		for index := range parts {
			plan.addDirectory(strings.Join(parts[:index+1], "/"))
		}
	} else if isDir {
		plan.addDirectory(destination)
	}
}

func (plan *importPlan) ignored(name string, immediate bool) bool {
	return !plan.options.NoIgnore && (importIgnored(name, plan.options.GlobalIgnores) || immediate && importIgnored(name, plan.localIgnores))
}

func (plan *importPlan) walk(source, destination string) error {
	err := filepath.WalkDir(source, func(filename string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relative, err := filepath.Rel(source, filename)
		if err != nil || relative == "." {
			return errctx.Wrap("relativize import path", err)
		}
		rel := filepath.ToSlash(relative)
		if plan.skipEntry(entry, rel) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		name := path.Join(destination, rel)
		if entry.IsDir() {
			plan.addDirectory(name)
			return nil
		}
		return plan.addFile(filename, name, entry.Name())
	})
	return errctx.Wrap("walk import source", err)
}

func (plan *importPlan) skipEntry(entry os.DirEntry, relative string) bool {
	if entry.Name() == ".svn" && entry.IsDir() {
		return true
	}
	nested := strings.Contains(relative, "/")
	if plan.ignored(entry.Name(), !nested) {
		return true
	}
	depth := plan.options.Depth
	return depth == svn.DepthEmpty || depth == svn.DepthFiles && (entry.IsDir() || nested) || depth == svn.DepthImmediates && nested
}

func (plan *importPlan) addFile(filename, destination, basename string) error {
	actions, err := plan.importFileActions(filename, destination, basename)
	if err != nil {
		return err
	}
	plan.actions = append(plan.actions, actions...)
	return nil
}

func (plan *importPlan) importFileActions(filename, destination, basename string) ([]Action, error) {
	info, err := os.Lstat(filename)
	if err != nil {
		return nil, errctx.Wrap("stat import file", err)
	}
	if info.Mode()&os.ModeSymlink == 0 && !info.Mode().IsRegular() {
		if plan.options.Force {
			return nil, nil
		}
		return nil, fmt.Errorf("%w: unsupported filesystem node %s", svn.ErrNodeUnexpectedKind, filename)
	}
	properties := make(svn.Props)
	if info.Mode()&os.ModeSymlink != 0 {
		target, linkErr := os.Readlink(filename)
		if linkErr != nil {
			return nil, errctx.Wrap("read import symlink", linkErr)
		}
		properties[props.Special] = []byte("*")
		content := []byte("link " + target)
		return buildImportActions(destination, properties, Action{Kind: ActionPut, Path: destination, Content: content, RequireNew: true}), nil
	}
	if err := plan.setImportProperties(filename, basename, info, properties); err != nil {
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

func (plan *importPlan) setImportProperties(filename, basename string, info os.FileInfo, properties svn.Props) error {
	sample, err := readImportSample(filename)
	if err != nil {
		return err
	}
	if info.Mode()&0o100 != 0 {
		properties[props.Executable] = []byte{}
	}
	if detected := props.DetectMIMEType("", sample); props.IsBinaryMIMEType(detected) {
		properties[props.MIMEType] = []byte(detected)
	}
	if plan.options.NoAutoProps {
		return nil
	}
	if err := wc.ApplyAutoProps(basename, properties, plan.options.ConfigAutoProps, plan.sources); err != nil {
		return errctx.Wrap("apply import auto-props", err)
	}
	for pattern, values := range plan.options.AutoProps {
		if matched, _ := path.Match(pattern, basename); !matched {
			continue
		}
		for propertyName, value := range values {
			properties[propertyName] = append([]byte(nil), value...)
		}
	}
	return nil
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
