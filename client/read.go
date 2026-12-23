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

type statusRun struct {
	client   *Client
	db       *wc.Database
	target   string
	revision svn.Revision
	options  wc.StatusOptions
	receive  func(*wc.Status) error
	against  svn.Revnum
}

// Status returns the revision compared against, or InvalidRevnum for local status.
func (client *Client) Status(ctx context.Context, target string, revision svn.Revision, options wc.StatusOptions, receive func(*wc.Status) error) (svn.Revnum, error) {
	db, err := wc.Open(ctx, target, wc.Options{})
	if err != nil {
		return svn.InvalidRevnum, err
	}
	run := &statusRun{client: client, db: db, target: target, revision: revision, options: options, receive: receive, against: svn.InvalidRevnum}
	err = run.status(ctx)
	if options.Session == nil && run.options.Session != nil {
		_ = run.options.Session.Close()
	}
	if closeErr := db.Close(); err == nil {
		err = closeErr
	}
	return run.against, err
}

func (run *statusRun) status(ctx context.Context) error {
	if run.options.ShowUpdates {
		if err := run.prepareUpdates(ctx); err != nil {
			return err
		}
	}
	if !run.options.IncludeExternals || run.options.Depth != svn.DepthInfinity && run.options.Depth != svn.DepthUnknown {
		return run.db.Status(ctx, run.target, run.options, run.receive)
	}
	return run.withExternals(ctx)
}

// prepareUpdates opens a session if needed and resolves the revision to compare against.
func (run *statusRun) prepareUpdates(ctx context.Context) error {
	info, err := run.db.Info(ctx, run.target)
	// A repository-only status target has no WC row. Anchor at its parent.
	if errors.Is(err, svn.ErrWCPathNotFound) {
		info, err = run.db.Info(ctx, filepath.Dir(run.target))
	}
	if err != nil {
		return err
	}
	if run.options.Session == nil {
		if sessionErr := run.openSession(ctx, info); sessionErr != nil {
			return sessionErr
		}
	}
	if run.revision.Kind == svn.RevisionUnspecified {
		run.revision.Kind = svn.RevisionHead
	}
	if run.options.Revision != nil {
		run.against = *run.options.Revision
		return nil
	}
	run.against, err = resolveWCRevision(ctx, run.options.Session, info, run.revision)
	if err != nil {
		return err
	}
	run.options.Revision = &run.against
	return nil
}

func (run *statusRun) openSession(ctx context.Context, anchor *wc.Info) error {
	var err error
	if anchor.Kind != svn.NodeDir {
		anchor, err = run.db.Info(ctx, filepath.Dir(anchor.Path))
		if err != nil {
			return err
		}
	}
	if anchor.URL == "" && anchor.OperationDepth > 0 {
		if _, err = workingInfo(ctx, run.db, anchor); err != nil {
			return err
		}
	}
	session, _, err := ra.Open(ctx, anchor.URL, run.client.Callbacks)
	if err != nil {
		return err
	}
	run.options.Session = session
	return nil
}

// withExternals only follows registered directory externals, not arbitrary nested WCs.
func (run *statusRun) withExternals(ctx context.Context) error {
	externals, err := run.db.Externals(ctx)
	if err != nil {
		return err
	}
	dirs, parents := externalDirectories(externals)
	err = run.db.Status(ctx, run.target, run.options, func(s *wc.Status) error {
		if handled, addErr := run.additionInExternal(ctx, s, dirs); handled {
			return addErr
		}
		markExternal(s, dirs, parents)
		return run.receive(s)
	})
	if err != nil {
		return err
	}
	// Nested definitions can belong to an outer WC, not to the parent external.
	abs, err := filepath.Abs(run.target)
	if err != nil {
		return fmt.Errorf("resolve status target: %w", err)
	}
	for _, ext := range externals {
		if ext.Kind != svn.NodeDir {
			continue
		}
		if err := run.external(ctx, abs, ext); err != nil {
			return err
		}
	}
	return nil
}

// externalDirectories returns the directory externals and the unversioned
// directories between them and their definitions.
func externalDirectories(externals []wc.External) (map[string]bool, map[string]bool) {
	dirs := map[string]bool{}
	parents := map[string]bool{}
	for _, ext := range externals {
		if ext.Kind != svn.NodeDir && ext.Kind != svn.NodeUnknown {
			continue
		}
		dirs[ext.LocalPath] = true
		for p := path.Dir(ext.LocalPath); p != "." && p != "/" && p != ext.DefinitionPath; p = path.Dir(p) {
			parents[p] = true
		}
	}
	return dirs, parents
}

func markExternal(s *wc.Status, dirs, parents map[string]bool) {
	if s.Kind == svn.NodeDir && parents[s.RelativePath] && (s.NodeStatus == wc.StatusUnversioned || s.NodeStatus == wc.StatusIgnored) {
		s.NodeStatus, s.TextStatus = wc.StatusExternal, wc.StatusExternal
	} else if s.NodeStatus == wc.StatusExternal && !dirs[s.RelativePath] {
		s.NodeStatus, s.TextStatus = wc.StatusUnversioned, wc.StatusUnversioned
	}
}

// additionInExternal reports a repository addition that overlaps a versioned
// node in an external. It returns false if s is no such addition.
func (run *statusRun) additionInExternal(ctx context.Context, s *wc.Status, dirs map[string]bool) (bool, error) {
	if s.NodeStatus != wc.StatusNone || s.RepositoryStatus != wc.StatusAdded {
		return false, nil
	}
	parent := path.Dir(s.RelativePath)
	for parent != "." && !dirs[parent] {
		parent = path.Dir(parent)
	}
	if parent == "." {
		return false, nil
	}
	external, err := wc.Open(ctx, filepath.Join(run.db.RootPath(), filepath.FromSlash(parent)), wc.Options{})
	if err != nil { // Not checked out, so no node can overlap.
		return false, nil
	}
	defer func() { _ = external.Close() }()
	if external.RootPath() == run.db.RootPath() {
		return false, nil
	}
	return true, external.Status(ctx, s.Path, wc.StatusOptions{Depth: svn.DepthEmpty, Verbose: true}, func(local *wc.Status) error {
		local.RepositoryStatus = s.RepositoryStatus
		local.RelativePath = s.RelativePath
		return run.receive(local)
	})
}

// external reports the status of an external below base that is checked out.
func (run *statusRun) external(ctx context.Context, base string, ext wc.External) error {
	rel, err := filepath.Rel(base, filepath.Join(run.db.RootPath(), filepath.FromSlash(ext.LocalPath)))
	if err != nil {
		return fmt.Errorf("external path: %w", err)
	}
	if !filepath.IsLocal(rel) || rel == "." {
		return nil
	}
	p, err := run.db.ExternalPath(ext.LocalPath)
	if err != nil {
		return err
	}
	exists, err := isWorkingCopyRoot(p)
	if err != nil || !exists {
		return err
	}
	revision := run.revision
	if ext.Operative.Kind != svn.RevisionUnspecified {
		revision = ext.Operative
	} else if ext.Peg.Kind != svn.RevisionUnspecified {
		revision = ext.Peg
	}
	child := run.options
	child.Session = nil
	child.Revision = nil
	against, err := run.client.Status(ctx, p, revision, child, run.receive)
	if err != nil {
		return err
	}
	if run.options.ExternalStatus != nil {
		run.options.ExternalStatus(p, against)
	}
	return nil
}

func isWorkingCopyRoot(name string) (bool, error) {
	stat, err := os.Lstat(name)
	if errors.Is(err, os.ErrNotExist) || err == nil && !stat.IsDir() {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("stat external %s: %w", name, err)
	}
	_, err = os.Stat(filepath.Join(name, ".svn", "wc.db"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("stat external wc.db %s: %w", name, err)
	}
	return true, nil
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
	return client.mergeinfoRevisions(ctx, sourceValue, targetValue, revision, showMerged, start, end, false, nil)
}

func (client *Client) mergeinfoRevisions(ctx context.Context, sourceValue, targetValue string, revision svn.Revision, showMerged bool, start, end svn.Revnum, recursive bool, partial map[svn.Revnum]bool) ([]svn.Revnum, error) {
	// svn/mergeinfo-cmd.c: the source defaults to HEAD even for a WC path.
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
	sourceUUID, err := source.session.UUID(ctx)
	if err != nil {
		return nil, err
	}
	targetUUID, err := target.session.UUID(ctx)
	if err != nil {
		return nil, err
	}
	if sourceUUID != targetUUID {
		return nil, svn.NewError(svn.ErrClientUnrelatedResources, "mergeinfo sources belong to different repositories")
	}
	if !end.IsValid() {
		end = source.revision
	}
	if start < 1 {
		start = 1
	}
	if !showMerged {
		ancestor, err := youngestCommonLocation(ctx, source, target)
		if err != nil {
			return nil, err
		}
		if ancestor >= start {
			start = ancestor + 1
		}
	}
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
	sourcePath, ok := svnpath.URISkipAncestor(source.repositoryRoot, source.url)
	if !ok {
		return nil, svn.ErrRAIllegalURL
	}
	// Segment and log callbacks both run youngest first. Use the source's
	// name at each revision, including history before a rename.
	var history []ra.LocationSegment
	if start > source.revision {
		return nil, nil
	}
	err = source.session.GetLocationSegments(ctx, source.path, source.revision, source.revision, start, func(s ra.LocationSegment) error {
		history = append(history, s)
		return nil
	})
	if err != nil {
		return nil, err
	}
	result := make([]svn.Revnum, 0)
	err = source.session.Log(ctx, ra.LogOptions{Paths: []string{source.path}, Start: source.revision, End: start, DiscoverChangedPaths: recursive}, func(entry *svn.LogEntry) error {
		if entry.Revision > end {
			return nil
		}
		for len(history) > 0 && entry.Revision < history[0].RangeStart {
			history = history[1:]
		}
		if len(history) == 0 || entry.Revision > history[0].RangeEnd || history[0].Path == "" && sourcePath != "" {
			return nil
		}
		sourcePath := "/" + strings.Trim(history[0].Path, "/")
		anyMerged, anyEligible := false, false
		check := func(name string) {
			for parent := name; ; parent = path.Dir(parent) {
				info, exists := catalog[parent]
				if exists || parent == "." {
					for _, span := range info[path.Join(sourcePath, parent)] {
						if span.Start < entry.Revision && entry.Revision <= span.End {
							anyMerged = true
							if !span.Inheritable && (!recursive || name != parent) {
								anyEligible = true
							}
							return
						}
					}
					anyEligible = true
					return
				}
			}
		}
		if recursive {
			for _, change := range entry.ChangedPaths {
				if rel, ok := svnpath.FspathSkipAncestor(sourcePath, change.Path); ok {
					// mergeinfo.c:1360: a source cannot merge its own creation or deletion.
					if rel != "" || change.Action == svn.LogModified {
						check(path.Clean(rel))
					}
				}
			}
			if !anyMerged && !anyEligible && len(entry.ChangedPaths) > 0 {
				return nil
			}
		}
		if !anyMerged && !anyEligible {
			check(".")
		}
		if showMerged && anyMerged || !showMerged && anyEligible {
			result = append(result, entry.Revision)
			if partial != nil {
				partial[entry.Revision] = anyMerged && anyEligible
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(result)
	return result, nil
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
		entries, err := target.session.GetMergeinfo(ctx, []string{target.path}, target.revision, mergeinfo.InheritanceNearestAncestor, false)
		if err != nil {
			return nil, err
		}
		for _, info := range entries {
			catalog["."] = info
		}
	}
	if !recursive {
		return catalog, nil
	}
	err = target.workingCopy.Status(ctx, root, wc.StatusOptions{Depth: svn.DepthInfinity, Verbose: true}, func(s *wc.Status) error {
		if s.Path == root || !s.HasProperties || s.NodeStatus == wc.StatusDeleted {
			return nil
		}
		info, err := target.workingCopy.Info(ctx, s.Path)
		if err != nil {
			return err
		}
		if raw, ok := info.WorkingProperties[props.Mergeinfo]; ok {
			rel, err := filepath.Rel(root, s.Path)
			if err != nil {
				return err
			}
			catalog[filepath.ToSlash(rel)], err = mergeinfo.Parse(string(raw))
			return err
		}
		return nil
	})
	return catalog, err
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
