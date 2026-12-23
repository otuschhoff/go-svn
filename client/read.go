package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/otuschhoff/go-svn/internal/svnutf"
	"github.com/otuschhoff/go-svn/mergeinfo"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
	"github.com/otuschhoff/go-svn/wc"
)

// Status returns the revision compared against, or InvalidRevnum for local status.
func (client *Client) Status(ctx context.Context, target string, revision svn.Revision, options wc.StatusOptions, receive func(*wc.Status) error) (against svn.Revnum, err error) {
	against = svn.InvalidRevnum
	db, err := wc.Open(ctx, target, wc.Options{})
	if err != nil {
		return against, err
	}
	defer func() {
		if closeErr := db.Close(); err == nil {
			err = closeErr
		}
	}()
	if options.ShowUpdates {
		info, err := db.Info(ctx, target)
		// A repository-only status target has no WC row. Anchor at its parent.
		if errors.Is(err, svn.ErrWCPathNotFound) {
			info, err = db.Info(ctx, filepath.Dir(target))
		}
		if err != nil {
			return against, err
		}
		if options.Session == nil {
			anchor := info
			if info.Kind != svn.NodeDir {
				anchor, err = db.Info(ctx, filepath.Dir(info.Path))
				if err != nil {
					return against, err
				}
			}
			if anchor.URL == "" && anchor.OperationDepth > 0 {
				if _, err := workingInfo(ctx, db, anchor); err != nil {
					return against, err
				}
			}
			options.Session, _, err = ra.Open(ctx, anchor.URL, client.Callbacks)
			if err != nil {
				return against, err
			}
			defer func() { _ = options.Session.Close() }()
		}
		if revision.Kind == svn.RevisionUnspecified {
			revision.Kind = svn.RevisionHead
		}
		if options.Revision != nil {
			against = *options.Revision
		} else {
			against, err = resolveWCRevision(ctx, options.Session, info, revision)
			if err != nil {
				return against, err
			}
			options.Revision = &against
		}
	}
	if !options.IncludeExternals || options.Depth != svn.DepthInfinity && options.Depth != svn.DepthUnknown {
		return against, db.Status(ctx, target, options, receive)
	}
	// Only follow registered directory externals, not arbitrary nested WCs.
	externals, err := db.Externals(ctx)
	if err != nil {
		return against, err
	}
	dirs := map[string]bool{}
	parents := map[string]bool{}
	for _, ext := range externals {
		if ext.Kind == svn.NodeDir || ext.Kind == svn.NodeUnknown {
			dirs[ext.LocalPath] = true
			for p := path.Dir(ext.LocalPath); p != "." && p != "/" && p != ext.DefinitionPath; p = path.Dir(p) {
				parents[p] = true
			}
		}
	}
	err = db.Status(ctx, target, options, func(s *wc.Status) error {
		// A repository addition can overlap a versioned node in an external.
		if s.NodeStatus == wc.StatusNone && s.RepositoryStatus == wc.StatusAdded {
			for parent := path.Dir(s.RelativePath); parent != "."; parent = path.Dir(parent) {
				if !dirs[parent] {
					continue
				}
				external, err := wc.Open(ctx, filepath.Join(db.RootPath(), filepath.FromSlash(parent)), wc.Options{})
				if err != nil {
					break
				}
				defer func() { _ = external.Close() }()
				if external.RootPath() == db.RootPath() {
					break
				}
				return external.Status(ctx, s.Path, wc.StatusOptions{Depth: svn.DepthEmpty, Verbose: true}, func(local *wc.Status) error {
					local.RepositoryStatus = s.RepositoryStatus
					local.RelativePath = s.RelativePath
					return receive(local)
				})
			}
		}
		if s.Kind == svn.NodeDir && parents[s.RelativePath] && (s.NodeStatus == wc.StatusUnversioned || s.NodeStatus == wc.StatusIgnored) {
			s.NodeStatus, s.TextStatus = wc.StatusExternal, wc.StatusExternal
		} else if s.NodeStatus == wc.StatusExternal && !dirs[s.RelativePath] {
			s.NodeStatus, s.TextStatus = wc.StatusUnversioned, wc.StatusUnversioned
		}
		return receive(s)
	})
	if err != nil {
		return against, err
	}
	// Nested definitions can belong to an outer WC, not to the parent external.
	abs, err := filepath.Abs(target)
	if err != nil {
		return against, err
	}
	child := options
	child.Session = nil
	child.Revision = nil
	for _, ext := range externals {
		if ext.Kind != svn.NodeDir {
			continue
		}
		rel, err := filepath.Rel(abs, filepath.Join(db.RootPath(), filepath.FromSlash(ext.LocalPath)))
		if err != nil {
			return against, err
		}
		if !filepath.IsLocal(rel) || rel == "." {
			continue
		}
		p, err := db.ExternalPath(ext.LocalPath)
		if err != nil {
			return against, err
		}
		if stat, statErr := os.Lstat(p); errors.Is(statErr, os.ErrNotExist) || statErr == nil && !stat.IsDir() {
			continue
		} else if statErr != nil {
			return against, fmt.Errorf("stat external %s: %w", p, statErr)
		}
		if _, statErr := os.Stat(filepath.Join(p, ".svn", "wc.db")); errors.Is(statErr, os.ErrNotExist) {
			continue
		} else if statErr != nil {
			return against, fmt.Errorf("stat external wc.db %s: %w", p, statErr)
		}
		externalRev := revision
		if ext.Operative.Kind != svn.RevisionUnspecified {
			externalRev = ext.Operative
		} else if ext.Peg.Kind != svn.RevisionUnspecified {
			externalRev = ext.Peg
		}
		rev, err := client.Status(ctx, p, externalRev, child, receive)
		if err != nil {
			return against, err
		}
		if options.ExternalStatus != nil {
			options.ExternalStatus(p, rev)
		}
	}
	return against, nil
}

func (client *Client) catBase(ctx context.Context, name string, destination io.Writer, options CatOptions) error {
	db, err := wc.Open(ctx, name, wc.Options{Callbacks: client.Callbacks})
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	info, err := db.Info(ctx, name)
	if err != nil {
		return err
	}
	if info.Presence == wc.PresenceNotPresent {
		return svn.ErrWCPathNotFound
	}
	if info.Kind == svn.NodeDir {
		return svn.NewError(svn.ErrClientIsDirectory, fmt.Sprintf("'%s' refers to a directory", info.Path))
	}
	base, err := db.OpenTextBase(ctx, name)
	if err != nil {
		return err
	}
	defer base.Close()
	eol := options.EOL
	if eol == "" {
		eol = string(info.BaseProperties[props.EOLStyle])
	}
	var keywords props.KeywordValues
	if !options.IgnoreKeywords {
		keywords = props.ParseKeywords(string(info.BaseProperties[props.Keywords]), props.KeywordContext{Author: info.ChangedAuthor, Basename: filepath.Base(name), Date: info.ChangedDate, Path: info.RepositoryPath, Revision: info.ChangedRevision, RootURL: info.RepositoryRoot, URL: info.URL})
	}
	return props.Translate(base, destination, eol, keywords, true, true)
}

// CatOptions controls Client.Cat.
type CatOptions struct {
	InfoOptions
	IgnoreKeywords bool
	EOL            string
}

func (client *Client) Cat(ctx context.Context, targetValue string, destination io.Writer, options CatOptions) error {
	if destination == nil {
		return svn.NewError(svn.ErrIncorrectParams, "nil cat destination")
	}
	name, peg, err := SplitPegTarget(targetValue)
	if err != nil {
		return err
	}
	rev := options.Revision.Kind
	if rev == svn.RevisionUnspecified {
		rev = peg.Kind
	}
	if !svnpath.IsURL(name) && (peg.Kind == svn.RevisionUnspecified || peg.Kind == svn.RevisionBase || peg.Kind == svn.RevisionWorking) && (rev == svn.RevisionUnspecified || rev == svn.RevisionBase) {
		err := client.catBase(ctx, name, destination, options)
		if errors.Is(err, svn.ErrWCPathNotFound) || errors.Is(err, svn.ErrWCNotWorkingCopy) {
			abs, _ := filepath.Abs(name)
			return svn.NewError(svn.ErrUnversionedResource, fmt.Sprintf("'%s' is not under version control", abs))
		}
		return err
	}
	target, err := client.resolveTarget(ctx, targetValue, options.InfoOptions)
	if err != nil {
		return err
	}
	defer target.close()
	if target.workingInfo != nil && target.workingInfo.Kind == svn.NodeDir {
		return svn.NewError(svn.ErrClientIsDirectory, fmt.Sprintf("'%s' refers to a directory", target.workingInfo.Path))
	}
	if target.workingInfo != nil && rev == svn.RevisionWorking {
		if len(target.workingInfo.WorkingProperties[props.Special]) != 0 {
			link, err := os.Readlink(target.workingInfo.Path)
			if err != nil {
				return err
			}
			_, err = destination.Write(props.EncodeSpecial(link))
			return err
		}
		input, err := os.Open(target.workingInfo.Path)
		if err != nil {
			return err
		}
		defer input.Close()
		_, err = io.Copy(destination, input)
		return err
	}
	var contents bytes.Buffer
	_, properties, err := target.session.GetFile(ctx, target.path, target.revision, &contents, true)
	if errors.Is(err, svn.ErrFSNotFile) {
		return svn.NewError(svn.ErrClientIsDirectory, fmt.Sprintf("URL '%s' refers to a directory", svnpath.URICanonicalize(target.url)))
	}
	if err != nil {
		return err
	}
	if options.IgnoreKeywords && options.EOL == "" {
		_, err = io.Copy(destination, &contents)
		return err
	}
	keywords := props.KeywordValues(nil)
	if !options.IgnoreKeywords {
		entry, err := target.session.Stat(ctx, target.path, target.revision)
		if err != nil {
			return err
		}
		if entry == nil {
			return svn.NewError(svn.ErrFSNotFound, targetValue)
		}
		keywords = props.ParseKeywords(string(properties[props.Keywords]), props.KeywordContext{
			Author: entry.LastAuthor, Basename: path.Base(target.url), Date: entry.Time, Revision: entry.CreatedRev,
			Path:    strings.TrimPrefix(strings.TrimPrefix(target.url, target.repositoryRoot), "/"),
			RootURL: target.repositoryRoot, URL: target.url,
		})
	}
	eol := options.EOL
	if eol == "" {
		eol = string(properties[props.EOLStyle])
	}
	return props.Translate(&contents, destination, eol, keywords, true, true)
}

// ListOptions controls Client.List.
type ListOptions struct {
	InfoOptions
	Depth            svn.Depth
	Patterns         []string
	Fields           svn.DirentFields
	FetchLocks       bool
	IncludeExternals bool
}

// ListEntry is one node that Client.List reports.
type ListEntry struct {
	Path                              string
	URL                               string
	Entry                             svn.Dirent
	Lock                              *svn.Lock
	ExternalParentURL, ExternalTarget string
}

// List reports the directory entries of a target.
func (client *Client) List(ctx context.Context, targetValue string, options ListOptions, callback func(ListEntry) error) error {
	return client.list(ctx, targetValue, options, callback, make(map[string]bool))
}

func (client *Client) list(ctx context.Context, targetValue string, options ListOptions, callback func(ListEntry) error, visiting map[string]bool) error {
	if callback == nil {
		return svn.NewError(svn.ErrIncorrectParams, "nil list callback")
	}
	if options.Revision.Kind == svn.RevisionUnspecified {
		_, peg, err := SplitPegTarget(targetValue)
		if err != nil {
			return err
		}
		options.Revision = peg
	}
	target, err := client.resolveTarget(ctx, targetValue, options.InfoOptions)
	if err != nil {
		return err
	}
	defer target.close()
	depth := options.Depth
	if depth == svn.DepthUnknown {
		depth = svn.DepthImmediates
	}
	fields := options.Fields
	if fields == 0 {
		fields = svn.DirentAll
	}
	// svn/svn.c:2713-2725 prepares patterns before sending them to RA.
	var patterns []string
	if options.Patterns != nil {
		patterns = make([]string, len(options.Patterns))
		for i, pattern := range options.Patterns {
			key, ok := svnutf.SearchKey(pattern)
			if !ok {
				return svn.NewError(svn.ErrUtf8procError, "invalid UTF-8 in search pattern")
			}
			patterns[i] = key
		}
	}
	locks := map[string]*svn.Lock{}
	if options.FetchLocks {
		all, err := target.session.GetLocks(ctx, target.path, depth)
		if err != nil {
			return err
		}
		for _, lock := range all {
			if lock != nil {
				locks[strings.TrimPrefix(lock.Path, "/")] = lock
			}
		}
		if svnutf.Matches(patterns, svnpath.URIBasename(target.url)) {
			item, err := target.session.Stat(ctx, target.path, target.revision)
			if err != nil {
				return err
			}
			if item != nil && item.Kind == svn.NodeDir {
				if err := callback(ListEntry{Path: ".", URL: target.url, Entry: *item}); err != nil {
					return err
				}
			}
		}
	}
	var dirs []string
	filter := patterns
	if options.IncludeExternals {
		if visiting[target.url] {
			return svn.ErrClientCycleDetected
		}
		visiting[target.url] = true
		defer delete(visiting, target.url)
		kind, err := target.session.CheckPath(ctx, target.path, target.revision)
		if err != nil {
			return err
		}
		if kind == svn.NodeDir {
			dirs = append(dirs, "")
		}
		if depth == svn.DepthInfinity {
			// A non-matching directory may still define matching externals.
			filter = nil
		}
	}
	err = target.listChildren(ctx, filter, depth, fields, func(name string, entry *svn.Dirent) error {
		url := target.url
		if name == "" {
			name = svnpath.URIBasename(target.url)
		} else {
			url = joinRepositoryURL(target.url, name)
		}
		if options.IncludeExternals && depth == svn.DepthInfinity && entry.Kind == svn.NodeDir {
			dirs = append(dirs, name)
		}
		if !svnutf.Matches(patterns, name) {
			return nil
		}
		item := *entry
		item.Path = name
		rel, _ := svnpath.URISkipAncestor(target.repositoryRoot, url)
		return callback(ListEntry{Path: name, URL: url, Entry: item, Lock: locks[rel]})
	})
	if err != nil {
		return err
	}
	for _, dir := range dirs {
		parent := target.url
		p := target.path
		if dir != "" {
			parent = joinRepositoryURL(parent, dir)
			p = path.Join(p, dir)
		}
		_, _, properties, err := target.session.GetDir(ctx, p, target.revision, 0)
		if err != nil {
			return err
		}
		defs, err := wc.ParseExternals(string(properties[props.Externals]))
		if err != nil {
			return err
		}
		for _, def := range defs {
			url, err := resolveExportExternalURL(target.repositoryRoot, parent, def.URL)
			if err != nil {
				return err
			}
			child := options
			child.InfoOptions = InfoOptions{Revision: def.OperativeRevision, PegRevision: def.PegRevision}
			if child.Revision.Kind == svn.RevisionUnspecified {
				child.Revision = def.PegRevision
			}
			err = client.list(ctx, url+"@", child, func(entry ListEntry) error {
				if entry.ExternalTarget == "" {
					entry.ExternalParentURL, entry.ExternalTarget = parent, def.LocalPath
				}
				return callback(entry)
			}, visiting)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// Ported from subversion/libsvn_client/list.c (1.15.0): list_receiver.
func (target *resolvedTarget) listChildren(ctx context.Context, patterns []string, depth svn.Depth, fields svn.DirentFields, receive func(string, *svn.Dirent) error) error {
	base, ok := svnpath.URISkipAncestor(target.repositoryRoot, target.url)
	if !ok {
		return svn.ErrRAReposRootURLMismatch
	}
	return target.session.List(ctx, target.path, target.revision, patterns, depth, fields, func(name string, entry *svn.Dirent) error {
		relative, ok := svnpath.FspathSkipAncestor(base, name)
		if !ok {
			return svn.ErrRASessionURLMismatch
		}
		if entry == nil || relative == "" && entry.Kind != svn.NodeFile {
			return nil
		}
		return receive(relative, entry)
	})
}

// LogOptions controls Client.Log.
type LogOptions struct {
	InfoOptions
	Ranges               []svn.RevisionRange
	Paths                []string // Repository-relative paths below the log anchor.
	Limit                int
	DiscoverChangedPaths bool
	StopOnCopy           bool
	// IncludeMerged delivers HasChildren groups terminated by svn.InvalidRevnum.
	IncludeMerged      bool
	RevisionProperties []string
	Search             []string
	DiffOutput         io.Writer
	DiffOptions        DiffOptions
}

func (client *Client) Log(ctx context.Context, targetValue string, options LogOptions, callback func(*svn.LogEntry) error) error {
	if callback == nil {
		return svn.NewError(svn.ErrIncorrectParams, "nil log callback")
	}
	if options.Revision.Kind == svn.RevisionUnspecified {
		_, peg, err := SplitPegTarget(targetValue)
		if err != nil {
			return err
		}
		if options.PegRevision.Kind != svn.RevisionUnspecified {
			peg = options.PegRevision
		}
		options.Revision = peg
	}
	target, err := client.resolveTarget(ctx, targetValue, options.InfoOptions)
	if err != nil {
		return err
	}
	defer target.close()
	paths := options.Paths
	if len(paths) == 0 {
		paths = []string{target.path}
	}
	for _, p := range paths {
		if !svnpath.RelpathIsCanonical(p) || p == ".." || strings.HasPrefix(p, "../") {
			return svn.ErrBadFilename
		}
	}
	resolve := func(rev svn.Revision) (svn.Revnum, error) {
		if target.workingInfo != nil {
			return resolveWCRevision(ctx, target.session, target.workingInfo, rev)
		}
		return resolveRARevision(ctx, target.session, rev)
	}
	ranges := options.Ranges
	if len(ranges) == 0 {
		start := numericRevision(target.revision)
		if _, peg, _ := SplitPegTarget(targetValue); peg.Kind != svn.RevisionUnspecified {
			start = peg
		}
		if options.PegRevision.Kind != svn.RevisionUnspecified {
			start = options.PegRevision
		}
		ranges = []svn.RevisionRange{{Start: start, End: numericRevision(0)}}
	}
	var search svnutf.LogSearch
	for _, pattern := range options.Search {
		if err := search.Add(pattern, false); err != nil {
			return err
		}
	}
	searched := 0
	for _, revisionRange := range ranges {
		start, err := resolve(revisionRange.Start)
		if err != nil {
			return err
		}
		end, err := resolve(revisionRange.End)
		if err != nil {
			return err
		}
		// Log paths are interpreted at the younger endpoint of each range.
		anchor := target.url
		if younger := max(start, end); younger != target.revision && target.revision.IsValid() {
			if err := target.session.Reparent(ctx, target.url); err != nil {
				return err
			}
			locations, err := target.session.GetLocations(ctx, "", target.revision, []svn.Revnum{younger})
			if err != nil {
				return err
			}
			if loc, ok := locations[younger]; ok {
				anchor = svnpath.URIJoin(target.repositoryRoot, strings.TrimPrefix(loc, "/"))
			} else {
				return svn.NewError(svn.ErrClientUnrelatedResources, fmt.Sprintf("Unable to find repository location for '%s' in revision %d", target.url, younger))
			}
		}
		if target.session.URL() != anchor {
			if err := target.session.Reparent(ctx, anchor); err != nil {
				return err
			}
		}
		var parents []bool // Whether each open merge was delivered after search filtering.
		err = target.session.Log(ctx, ra.LogOptions{
			Paths: paths, Start: start, End: end, DiscoverChangedPaths: options.DiscoverChangedPaths,
			StrictNodeHistory: options.StopOnCopy, IncludeMerged: options.IncludeMerged, RevProps: options.RevisionProperties,
		}, func(entry *svn.LogEntry) error {
			depth := len(parents)
			if depth == 0 && options.Limit > 0 && searched >= options.Limit {
				return nil
			}
			if !entry.Revision.IsValid() {
				if depth == 0 {
					return nil
				}
				sent := parents[depth-1]
				parents = parents[:depth-1]
				if sent {
					return callback(entry)
				}
				return nil
			}
			// svn/svn.c:955-956 limits entries searched, not matches.
			if depth == 0 {
				searched++
			}
			match := search.Match(entry, false, false)
			if entry.HasChildren {
				parents = append(parents, match)
			}
			if !match {
				return nil
			}
			if err := callback(entry); err != nil {
				return err
			}
			if options.DiffOutput != nil && entry.Revision > 0 {
				left := DiffTarget{Target: targetValue, Revision: numericRevision(entry.Revision - 1)}
				right := DiffTarget{Target: targetValue, Revision: numericRevision(entry.Revision)}
				if err := client.Diff(ctx, left, right, options.DiffOutput, options.DiffOptions); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		if options.Limit > 0 && searched >= options.Limit {
			break
		}
	}
	return nil
}

// PropertyOptions controls Client.PropList and Client.PropGet.
type PropertyOptions struct {
	InfoOptions
	Depth svn.Depth
	Base  bool
}

func regularProps(properties svn.Props) svn.Props {
	for key := range properties {
		if !svn.IsRegularProp(key) {
			delete(properties, key)
		}
	}
	return properties
}

// WalkTargets visits a versioned target and its descendants within depth.
func (client *Client) WalkTargets(ctx context.Context, value string, revision svn.Revision, depth svn.Depth, visit func(string) error) error {
	if depth <= svn.DepthEmpty {
		return visit(value)
	}
	if !svnpath.IsURL(value) && (revision.Kind == svn.RevisionUnspecified || revision.Kind == svn.RevisionWorking || revision.Kind == svn.RevisionBase) {
		db, err := wc.Open(ctx, value, wc.Options{})
		if err != nil {
			return err
		}
		defer func() { _ = db.Close() }()
		if _, err = db.Info(ctx, value); err != nil {
			return err
		}
		layer := wc.PropertiesWorking
		if revision.Kind == svn.RevisionBase {
			layer = wc.PropertiesBase
		}
		return db.WalkProperties(ctx, value, depth, layer, func(name string, _ svn.Props) error {
			return visit(filepath.Join(db.RootPath(), filepath.FromSlash(name)))
		})
	}
	if err := visit(value); err != nil {
		return err
	}
	return client.List(ctx, value, ListOptions{InfoOptions: InfoOptions{Revision: revision}, Depth: depth}, func(entry ListEntry) error { return visit(entry.URL) })
}

// InheritedProperties returns ancestor properties from the root down, with
// local source paths inside the WC and URLs for repository sources.
func (client *Client) InheritedProperties(ctx context.Context, value string, revision svn.Revision) ([]ra.InheritedProps, error) {
	if svnpath.IsURL(value) || (revision.Kind != svn.RevisionUnspecified && revision.Kind != svn.RevisionWorking && revision.Kind != svn.RevisionBase) {
		t, err := client.resolveTarget(ctx, value, InfoOptions{Revision: revision})
		if err != nil {
			return nil, err
		}
		defer t.close()
		items, err := t.session.GetInheritedProps(ctx, t.path, t.revision)
		if err != nil {
			return nil, err
		}
		for i := range items {
			items[i].Path = svnpath.URIJoin(t.repositoryRoot, strings.TrimPrefix(items[i].Path, "/"))
		}
		return items, nil
	}
	db, err := wc.Open(ctx, value, wc.Options{})
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()
	info, err := db.Info(ctx, value)
	if err != nil {
		return nil, err
	}
	var items []ra.InheritedProps
	for info.Path != db.RootPath() {
		parent, err := db.Info(ctx, filepath.Dir(info.Path))
		if err != nil {
			return nil, err
		}
		if info.OperationDepth == 0 && parent.URL != "" && svnpath.URIDirname(info.URL) != parent.URL {
			break
		}
		p := parent.WorkingProperties
		if revision.Kind == svn.RevisionBase {
			p = parent.BaseProperties
		}
		if len(p) > 0 {
			items = append(items, ra.InheritedProps{Path: parent.Path, Props: p})
		}
		info = parent
	}
	cached, err := db.InheritedPropList(ctx, info.Path)
	if err != nil {
		return nil, err
	}
	for _, item := range slices.Backward(cached) {
		items = append(items, ra.InheritedProps{Path: svnpath.URIJoin(db.RepositoryRoot(), strings.TrimPrefix(item.RepositoryPath, "/")), Props: item.Properties})
	}
	slices.Reverse(items)
	return items, nil
}

// PropList returns the properties of a target.
func (client *Client) PropList(ctx context.Context, targetValue string, options PropertyOptions) (svn.Props, error) {
	return client.readProperties(ctx, targetValue, options, false)
}

func (client *Client) readProperties(ctx context.Context, targetValue string, options PropertyOptions, get bool) (svn.Props, error) {
	if !svnpath.IsURL(targetValue) && (options.Revision.Kind == svn.RevisionUnspecified || options.Revision.Kind == svn.RevisionWorking || options.Revision.Kind == svn.RevisionBase) {
		db, err := wc.Open(ctx, targetValue, wc.Options{})
		if err != nil {
			return nil, err
		}
		defer func() { _ = db.Close() }()
		layer := wc.PropertiesWorking
		if options.Base || options.Revision.Kind == svn.RevisionBase {
			layer = wc.PropertiesBase
		}
		return db.PropList(ctx, targetValue, layer)
	}
	if svnpath.IsURL(targetValue) && options.Revision.Kind == svn.RevisionPrevious {
		return nil, svn.ErrClientVersionedPathRequired
	}
	target, err := client.resolveTarget(ctx, targetValue, options.InfoOptions)
	if err != nil {
		return nil, err
	}
	defer target.close()
	kind, err := target.session.CheckPath(ctx, target.path, target.revision)
	if err != nil {
		return nil, err
	}
	if kind == svn.NodeFile {
		_, properties, err := target.session.GetFile(ctx, target.path, target.revision, nil, true)
		return regularProps(properties), err
	}
	if kind == svn.NodeDir {
		_, _, properties, err := target.session.GetDir(ctx, target.path, target.revision, 0)
		return regularProps(properties), err
	}
	if get && kind == svn.NodeNone {
		return nil, svn.NewError(svn.ErrEntryNotFound, fmt.Sprintf("'%s' does not exist in revision %d", target.url, target.revision))
	}
	return nil, svn.NewError(svn.ErrNodeUnknownKind, fmt.Sprintf("Unknown node kind for '%s'", target.url))
}

// PropGet returns one property of a target and reports whether it is set.
func (client *Client) PropGet(ctx context.Context, targetValue, name string, options PropertyOptions) ([]byte, bool, error) {
	properties, err := client.readProperties(ctx, targetValue, options, true)
	if err != nil {
		return nil, false, err
	}
	value, ok := properties[name]
	return append([]byte(nil), value...), ok, nil
}

// ResolveRevision resolves a repository revision without tracing node history.
func (client *Client) ResolveRevision(ctx context.Context, value string, rev svn.Revision) (svn.Revnum, error) {
	target, err := client.resolveTarget(ctx, value, InfoOptions{})
	if err != nil {
		return svn.InvalidRevnum, err
	}
	defer target.close()
	return resolveRARevision(ctx, target.session, rev)
}

// RevisionProperties returns the properties of a revision.
func (client *Client) RevisionProperties(ctx context.Context, targetValue string, revision svn.Revision) (svn.Props, error) {
	target, err := client.resolveTarget(ctx, targetValue, InfoOptions{})
	if err != nil {
		return nil, err
	}
	defer target.close()
	n, err := resolveRARevision(ctx, target.session, revision)
	if err != nil {
		return nil, err
	}
	return target.session.RevProps(ctx, n)
}

// SetRevisionProperty sets a revision property. Without force it checks oldValue first.
func (client *Client) SetRevisionProperty(ctx context.Context, targetValue string, revision svn.Revision, name string, value, oldValue []byte, force bool) error {
	if force {
		return client.ChangeRevisionProperty(ctx, targetValue, revision, name, value, nil, true)
	}
	return client.ChangeRevisionProperty(ctx, targetValue, revision, name, value, &oldValue, false)
}

// ChangeRevisionProperty validates the new value and optionally compares the
// old value. A non-nil pointer to nil means the property must not exist.
func (client *Client) ChangeRevisionProperty(ctx context.Context, targetValue string, revision svn.Revision, name string, value []byte, old *[]byte, force bool) error {
	var oldValue []byte
	if old != nil {
		oldValue = *old
	}
	if value != nil && !props.ValidPropertyName(name) {
		return svn.ErrClientPropertyName
	}
	if !force && name == "svn:author" && bytes.ContainsRune(value, '\n') {
		return svn.ErrClientRevisionAuthorContainsNewline
	}
	target, err := client.resolveTarget(ctx, targetValue, InfoOptions{})
	if err != nil {
		return err
	}
	defer target.close()
	n, err := resolveRARevision(ctx, target.session, revision)
	if err != nil {
		return err
	}
	if err := target.session.ChangeRevProp(ctx, n, name, value, oldValue, old == nil); err != nil {
		return err
	}
	action := notify.ActionRevisionPropertySet
	if value == nil {
		action = notify.ActionRevisionPropertyDeleted
	}
	client.notify(notify.Notify{Action: action, Path: targetValue, PropertyName: name, Revision: n})
	return nil
}

// Mergeinfo returns the mergeinfo of a target by repository path.
func (client *Client) Mergeinfo(ctx context.Context, targetValue string, revision svn.Revision, inheritance mergeinfo.Inheritance, includeDescendants bool) (map[string]mergeinfo.Mergeinfo, error) {
	target, err := client.resolveTarget(ctx, targetValue, InfoOptions{Revision: revision})
	if err != nil {
		return nil, err
	}
	defer target.close()
	return target.session.GetMergeinfo(ctx, []string{target.path}, target.revision, inheritance, includeDescendants)
}

// MergeinfoRevisions returns the revisions of source that are merged into target, or eligible for it.
func (client *Client) MergeinfoRevisions(ctx context.Context, sourceValue, targetValue string, revision svn.Revision, showMerged bool, start, end svn.Revnum) ([]svn.Revnum, error) {
	return client.mergeinfoRevisions(ctx, sourceValue, targetValue, revision, showMerged, start, end, false, make(map[svn.Revnum]bool))
}

func (client *Client) mergeinfoRevisions(ctx context.Context, sourceValue, targetValue string, revision svn.Revision, showMerged bool, start, end svn.Revnum, recursive bool, partial map[svn.Revnum]bool) ([]svn.Revnum, error) {
	_, sourcePeg, err := SplitPegTarget(sourceValue)
	if err != nil {
		return nil, err
	}
	_, targetPeg, err := SplitPegTarget(targetValue)
	if err != nil {
		return nil, err
	}
	sourceRev, targetRev := revision, revision
	if revision.Kind == svn.RevisionUnspecified {
		// svn/mergeinfo-cmd.c: the source defaults to HEAD even for a WC path.
		if sourcePeg.Kind == svn.RevisionUnspecified {
			sourcePeg.Kind = svn.RevisionHead
		}
		sourceRev, targetRev = sourcePeg, targetPeg
	}
	source, err := client.resolveTarget(ctx, sourceValue, InfoOptions{Revision: sourceRev, PegRevision: sourcePeg})
	if err != nil {
		return nil, err
	}
	defer source.close()
	target, err := client.resolveTarget(ctx, targetValue, InfoOptions{Revision: targetRev})
	if err != nil {
		return nil, err
	}
	defer target.close()
	if err := checkSameRepository(ctx, source, target); err != nil {
		return nil, err
	}
	return client.selectRevisions(ctx, source, target, targetPeg, showMerged, start, end, recursive, partial)
}

func checkSameRepository(ctx context.Context, source, target *resolvedTarget) error {
	sourceUUID, err := source.session.UUID(ctx)
	if err != nil {
		return err
	}
	targetUUID, err := target.session.UUID(ctx)
	if err != nil {
		return err
	}
	if sourceUUID != targetUUID {
		return svn.NewError(svn.ErrClientUnrelatedResources, "mergeinfo sources belong to different repositories")
	}
	return nil
}

func (client *Client) selectRevisions(ctx context.Context, source, target *resolvedTarget, targetPeg svn.Revision, showMerged bool, start, end svn.Revnum, recursive bool, partial map[svn.Revnum]bool) ([]svn.Revnum, error) {
	if !end.IsValid() {
		end = source.revision
	}
	ancestor := svn.Revnum(0)
	if !showMerged {
		var err error
		ancestor, err = youngestCommonLocation(ctx, source, target)
		if err != nil {
			return nil, err
		}
	}
	start = max(start, ancestor+1, 1)
	if start > end {
		return nil, nil
	}
	// A historical peg asks for repository mergeinfo, not local property edits.
	if targetPeg.Kind != svn.RevisionUnspecified && targetPeg.Kind != svn.RevisionWorking {
		target.workingInfo = nil
	}
	catalog, err := client.mergeinfoCatalog(ctx, target, recursive)
	if err != nil {
		return nil, err
	}
	return catalogRevisions(ctx, source, catalog, showMerged, start, end, recursive, partial)
}

// catalogRevisions returns the revisions of source that the target's mergeinfo
// covers, or those that it does not cover.
func catalogRevisions(ctx context.Context, source *resolvedTarget, catalog mergeinfo.Catalog, showMerged bool, start, end svn.Revnum, recursive bool, partial map[svn.Revnum]bool) ([]svn.Revnum, error) {
	sourcePath, ok := svnpath.URISkipAncestor(source.repositoryRoot, source.url)
	if !ok {
		return nil, svn.ErrRAIllegalURL
	}
	if start > source.revision {
		return nil, nil
	}
	coverage := &mergeinfoCoverage{catalog: catalog, sourceIsRoot: sourcePath == "", recursive: recursive}
	result := make([]svn.Revnum, 0)
	err := coverage.walk(ctx, source, start, func(revision svn.Revnum, merged, eligible bool) {
		selected := showMerged && merged || !showMerged && eligible
		if selected && revision <= end {
			result = append(result, revision)
			partial[revision] = merged && eligible
		}
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(result)
	return result, nil
}

type mergeinfoCoverage struct {
	catalog mergeinfo.Catalog
	// Segment and log callbacks both run youngest first. Use the source's
	// name at each revision, including history before a rename.
	history      []ra.LocationSegment
	sourceIsRoot bool
	recursive    bool
}

// walk visits the revisions of the source from its own down to start.
func (c *mergeinfoCoverage) walk(ctx context.Context, source *resolvedTarget, start svn.Revnum, visit func(revision svn.Revnum, merged, eligible bool)) error {
	err := source.session.GetLocationSegments(ctx, source.path, source.revision, source.revision, start, func(s ra.LocationSegment) error {
		c.history = append(c.history, s)
		return nil
	})
	if err != nil {
		return err
	}
	return source.session.Log(ctx, ra.LogOptions{Paths: []string{source.path}, Start: source.revision, End: start, DiscoverChangedPaths: c.recursive}, func(entry *svn.LogEntry) error {
		merged, eligible := c.entry(entry)
		visit(entry.Revision, merged, eligible)
		return nil
	})
}

// entry reports whether a revision of the source is merged and whether it is
// eligible, in whole or in part. Both are false for unrelated revisions.
func (c *mergeinfoCoverage) entry(entry *svn.LogEntry) (bool, bool) {
	for len(c.history) > 0 && entry.Revision < c.history[0].RangeStart {
		c.history = c.history[1:]
	}
	if len(c.history) == 0 || entry.Revision > c.history[0].RangeEnd || c.history[0].Path == "" && !c.sourceIsRoot {
		return false, false
	}
	sourcePath := "/" + strings.Trim(c.history[0].Path, "/")
	if !c.recursive || len(entry.ChangedPaths) == 0 {
		return c.path(sourcePath, ".", entry.Revision)
	}
	anyMerged, anyEligible := false, false
	for _, change := range entry.ChangedPaths {
		rel, ok := svnpath.FspathSkipAncestor(sourcePath, change.Path)
		// mergeinfo.c:1360: a source cannot merge its own creation or deletion.
		if !ok || rel == "" && change.Action != svn.LogModified {
			continue
		}
		merged, eligible := c.path(sourcePath, path.Clean(rel), entry.Revision)
		anyMerged = anyMerged || merged
		anyEligible = anyEligible || eligible
	}
	return anyMerged, anyEligible
}

// path reports the same for one path of the source, using the nearest mergeinfo.
func (c *mergeinfoCoverage) path(sourcePath, name string, revision svn.Revnum) (bool, bool) {
	parent := name
	for parent != "." {
		if _, exists := c.catalog[parent]; exists {
			break
		}
		parent = path.Dir(parent)
	}
	for _, span := range c.catalog[parent][path.Join(sourcePath, parent)] {
		if span.Start < revision && revision <= span.End {
			return true, !span.Inheritable && (!c.recursive || name != parent)
		}
	}
	return false, true
}

// mergeinfo.c:1669. Catalog keys are relative to the merge target.
func (client *Client) mergeinfoCatalog(ctx context.Context, target *resolvedTarget, recursive bool) (mergeinfo.Catalog, error) {
	if target.workingInfo == nil {
		entries, err := target.session.GetMergeinfo(ctx, []string{target.path}, target.revision, mergeinfo.InheritanceInherited, recursive)
		if err != nil {
			return nil, err
		}
		catalog := make(mergeinfo.Catalog)
		for key, info := range entries {
			catalog[path.Clean(strings.TrimPrefix(key, "/"))] = info
		}
		return catalog, nil
	}
	root := target.workingInfo.Path
	working, err := client.WorkingCopyMergeinfo(ctx, root, mergeinfo.InheritanceInherited)
	if err != nil {
		return nil, err
	}
	catalog := mergeinfo.Catalog{".": working.Mergeinfo}
	_, explicit := target.workingInfo.WorkingProperties[props.Mergeinfo]
	if !explicit && !working.Inherited {
		entries, entriesErr := target.session.GetMergeinfo(ctx, []string{target.path}, target.revision, mergeinfo.InheritanceNearestAncestor, false)
		if entriesErr != nil {
			return nil, entriesErr
		}
		for _, info := range entries {
			catalog["."] = info
		}
	}
	if !recursive {
		return catalog, nil
	}
	return catalog, addSubtreeMergeinfo(ctx, target.workingCopy, root, catalog)
}

// addSubtreeMergeinfo adds the explicit mergeinfo of the nodes below root.
func addSubtreeMergeinfo(ctx context.Context, db *wc.Database, root string, catalog mergeinfo.Catalog) error {
	return db.Status(ctx, root, wc.StatusOptions{Depth: svn.DepthInfinity, Verbose: true}, func(s *wc.Status) error {
		if s.Path == root || !s.HasProperties || s.NodeStatus == wc.StatusDeleted {
			return nil
		}
		info, err := db.Info(ctx, s.Path)
		if err != nil {
			return err
		}
		raw, ok := info.WorkingProperties[props.Mergeinfo]
		if !ok {
			return nil
		}
		rel, err := filepath.Rel(root, s.Path)
		if err != nil {
			return fmt.Errorf("mergeinfo path: %w", err)
		}
		catalog[filepath.ToSlash(rel)], err = mergeinfo.Parse(string(raw))
		return err
	})
}

// MergeinfoLog reports the log entries of the merged or eligible revisions from source to target.
func (client *Client) MergeinfoLog(ctx context.Context, sourceValue, targetValue string, revision svn.Revision, showMerged bool, start, end svn.Revnum, callback func(*svn.LogEntry) error) error {
	return client.MergeinfoLogDepth(ctx, sourceValue, targetValue, revision, showMerged, start, end, svn.DepthEmpty, callback)
}

// MergeinfoLogDepth accounts for explicit subtrees at depth infinity.
func (client *Client) MergeinfoLogDepth(ctx context.Context, sourceValue, targetValue string, revision svn.Revision, showMerged bool, start, end svn.Revnum, depth svn.Depth, callback func(*svn.LogEntry) error) error {
	if depth != svn.DepthEmpty && depth != svn.DepthInfinity && depth != svn.DepthUnknown {
		return svn.ErrIncorrectParams
	}
	if callback == nil {
		return svn.NewError(svn.ErrIncorrectParams, "nil mergeinfo log callback")
	}
	partial := make(map[svn.Revnum]bool)
	revisions, err := client.mergeinfoRevisions(ctx, sourceValue, targetValue, revision, showMerged, start, end, depth == svn.DepthInfinity, partial)
	if err != nil {
		return err
	}
	for index := len(revisions) - 1; index >= 0; index-- {
		item := numericRevision(revisions[index])
		if err := client.Log(ctx, sourceValue, LogOptions{InfoOptions: InfoOptions{Revision: item}, Ranges: []svn.RevisionRange{{Start: item, End: item}}, DiscoverChangedPaths: true}, func(entry *svn.LogEntry) error {
			entry.NonInheritable = partial[entry.Revision]
			return callback(entry)
		}); err != nil {
			return err
		}
	}
	return nil
}
