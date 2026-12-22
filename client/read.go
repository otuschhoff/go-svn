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

	"github.com/otuschhoff/go-svn/internal/errctx"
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
func (client *Client) Status(ctx context.Context, target string, revision svn.Revision, options wc.StatusOptions, receive func(*wc.Status) error) (_ svn.Revnum, err error) {
	against := svn.InvalidRevnum
	db, err := wc.Open(ctx, target, wc.Options{})
	if err != nil {
		return against, errctx.Wrap("open status working copy", err)
	}
	defer func() {
		if closeErr := db.Close(); err == nil {
			err = closeErr
		}
	}()
	if !options.ShowUpdates {
		return against, client.walkStatus(ctx, db, target, revision, options, receive)
	}
	info, err := db.Info(ctx, target)
	// A repository-only status target has no WC row. Anchor at its parent.
	if errors.Is(err, svn.ErrWCPathNotFound) {
		info, err = db.Info(ctx, filepath.Dir(target))
	}
	if err != nil {
		return against, errctx.Wrap("read status target", err)
	}
	if options.Session == nil {
		options.Session, err = client.openStatusSession(ctx, db, info)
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
	return against, client.walkStatus(ctx, db, target, revision, options, receive)
}

func (client *Client) openStatusSession(ctx context.Context, db *wc.Database, anchor *wc.Info) (ra.Session, error) {
	if anchor.Kind != svn.NodeDir {
		parent, err := db.Info(ctx, filepath.Dir(anchor.Path))
		if err != nil {
			return nil, errctx.Wrap("read status anchor", err)
		}
		anchor = parent
	}
	if anchor.URL == "" && anchor.OperationDepth > 0 {
		if _, err := workingInfo(ctx, db, anchor); err != nil {
			return nil, err
		}
	}
	session, _, err := ra.Open(ctx, anchor.URL, client.Callbacks)
	return session, errctx.Wrap("open status session", err)
}

func (client *Client) walkStatus(ctx context.Context, db *wc.Database, target string, revision svn.Revision, options wc.StatusOptions, receive func(*wc.Status) error) error {
	follow := options.IncludeExternals && (options.Depth == svn.DepthInfinity || options.Depth == svn.DepthUnknown)
	var externals []wc.External
	visit := receive
	if follow {
		var err error
		externals, err = db.Externals(ctx)
		if err != nil {
			return errctx.Wrap("read status externals", err)
		}
		visit = externalStatusReceiver(ctx, db, externals, receive)
	}
	if err := db.Status(ctx, target, options, visit); err != nil {
		return err //nolint:wrapcheck // Status must pass the receiver's stop error through unchanged.
	}
	if !follow {
		return nil
	}
	return client.walkExternalStatus(ctx, db, target, externals, revision, options, receive)
}

func (client *Client) walkExternalStatus(ctx context.Context, db *wc.Database, target string, externals []wc.External, revision svn.Revision, options wc.StatusOptions, receive func(*wc.Status) error) error {
	// Nested definitions can belong to an outer WC, not to the parent external.
	abs, err := filepath.Abs(target)
	if err != nil {
		return errctx.Wrap("locate status target", err)
	}
	options.Session = nil
	options.Revision = nil
	for _, ext := range externals {
		p, pathErr := statusExternalPath(db, abs, ext)
		if pathErr != nil {
			return pathErr
		}
		if p == "" {
			continue
		}
		externalRev := revision
		if ext.Operative.Kind != svn.RevisionUnspecified {
			externalRev = ext.Operative
		} else if ext.Peg.Kind != svn.RevisionUnspecified {
			externalRev = ext.Peg
		}
		rev, statusErr := client.Status(ctx, p, externalRev, options, receive)
		if statusErr != nil {
			return statusErr
		}
		if options.ExternalStatus != nil {
			options.ExternalStatus(p, rev)
		}
	}
	return nil
}

// Only follow registered directory externals, not arbitrary nested WCs.
func statusExternalPath(db *wc.Database, abs string, ext wc.External) (string, error) {
	if ext.Kind != svn.NodeDir {
		return "", nil
	}
	rel, err := filepath.Rel(abs, filepath.Join(db.RootPath(), filepath.FromSlash(ext.LocalPath)))
	if err != nil {
		return "", errctx.Wrap("relativize status external", err)
	}
	if !filepath.IsLocal(rel) || rel == "." {
		return "", nil
	}
	p, err := db.ExternalPath(ext.LocalPath)
	if err != nil {
		return "", errctx.Wrap("resolve status external", err)
	}
	if stat, statErr := os.Lstat(p); errors.Is(statErr, os.ErrNotExist) || statErr == nil && !stat.IsDir() {
		return "", nil
	} else if statErr != nil {
		return "", fmt.Errorf("stat external %s: %w", p, statErr)
	}
	if _, statErr := os.Stat(filepath.Join(p, ".svn", "wc.db")); errors.Is(statErr, os.ErrNotExist) {
		return "", nil
	} else if statErr != nil {
		return "", fmt.Errorf("stat external wc.db %s: %w", p, statErr)
	}
	return p, nil
}

func externalStatusReceiver(ctx context.Context, db *wc.Database, externals []wc.External, receive func(*wc.Status) error) func(*wc.Status) error {
	dirs, parents := externalStatusPaths(externals)
	return func(s *wc.Status) error {
		if s.NodeStatus == wc.StatusNone && s.RepositoryStatus == wc.StatusAdded {
			return reportRepositoryAddition(ctx, db, dirs, s, receive)
		}
		if s.Kind == svn.NodeDir && parents[s.RelativePath] && (s.NodeStatus == wc.StatusUnversioned || s.NodeStatus == wc.StatusIgnored) {
			s.NodeStatus, s.TextStatus = wc.StatusExternal, wc.StatusExternal
		} else if s.NodeStatus == wc.StatusExternal && !dirs[s.RelativePath] {
			s.NodeStatus, s.TextStatus = wc.StatusUnversioned, wc.StatusUnversioned
		}
		return receive(s)
	}
}

func externalStatusPaths(externals []wc.External) (map[string]bool, map[string]bool) {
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

// A repository addition can overlap a versioned node in an external.
func reportRepositoryAddition(ctx context.Context, db *wc.Database, dirs map[string]bool, s *wc.Status, receive func(*wc.Status) error) error {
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
		err = external.Status(ctx, s.Path, wc.StatusOptions{Depth: svn.DepthEmpty, Verbose: true}, func(local *wc.Status) error {
			local.RepositoryStatus = s.RepositoryStatus
			local.RelativePath = s.RelativePath
			return receive(local)
		})
		return err //nolint:wrapcheck // Preserve the external status receiver's stop error.
	}
	return receive(s)
}

func (client *Client) catBase(ctx context.Context, name string, destination io.Writer, options CatOptions) error {
	db, err := wc.Open(ctx, name, wc.Options{Callbacks: client.Callbacks})
	if err != nil {
		return errctx.Wrap("open cat working copy", err)
	}
	defer func() { _ = db.Close() }()
	info, err := db.Info(ctx, name)
	if err != nil {
		return errctx.Wrap("read cat target", err)
	}
	if info.Presence == wc.PresenceNotPresent {
		return svn.ErrWCPathNotFound
	}
	if info.Kind == svn.NodeDir {
		return errctx.Wrap("resolve cat target", svn.NewError(svn.ErrClientIsDirectory, fmt.Sprintf("'%s' refers to a directory", info.Path)))
	}
	base, err := db.OpenTextBase(ctx, name)
	if err != nil {
		return errctx.Wrap("open text base", err)
	}
	defer base.Close()
	return options.translate(base, destination, info.BaseProperties, props.KeywordContext{
		Author: info.ChangedAuthor, Basename: filepath.Base(name), Date: info.ChangedDate,
		Path: info.RepositoryPath, Revision: info.ChangedRevision, RootURL: info.RepositoryRoot, URL: info.URL,
	})
}

// CatOptions selects the file revision, keyword expansion and line endings.
type CatOptions struct {
	InfoOptions
	IgnoreKeywords bool
	EOL            string
}

func (options CatOptions) translate(src io.Reader, dst io.Writer, properties svn.Props, values props.KeywordContext) error {
	eol := options.EOL
	if eol == "" {
		eol = string(properties[props.EOLStyle])
	}
	var keywords props.KeywordValues
	if !options.IgnoreKeywords {
		keywords = props.ParseKeywords(string(properties[props.Keywords]), values)
	}
	return props.Translate(src, dst, eol, keywords, true, true) //nolint:wrapcheck // Translate forwards destination writer errors to Cat callers.
}

// Cat writes the file at the requested revision to destination.
func (client *Client) Cat(ctx context.Context, targetValue string, destination io.Writer, options CatOptions) error {
	if destination == nil {
		return fmt.Errorf("%w: nil cat destination", svn.ErrIncorrectParams)
	}
	name, peg, err := SplitPegTarget(targetValue)
	if err != nil {
		return err
	}
	rev := options.Revision.Kind
	if rev == svn.RevisionUnspecified {
		rev = peg.Kind
	}
	if workingCopyTarget(name, peg) && (rev == svn.RevisionUnspecified || rev == svn.RevisionBase) {
		catBaseErr := client.catBase(ctx, name, destination, options)
		if errors.Is(catBaseErr, svn.ErrWCPathNotFound) || errors.Is(catBaseErr, svn.ErrWCNotWorkingCopy) {
			abs, _ := filepath.Abs(name)
			return errctx.Wrap("resolve cat target", svn.NewError(svn.ErrUnversionedResource, fmt.Sprintf("'%s' is not under version control", abs)))
		}
		return catBaseErr
	}
	target, err := client.resolveTarget(ctx, targetValue, options.InfoOptions)
	if err != nil {
		return err
	}
	defer target.close()
	if target.workingInfo != nil && target.workingInfo.Kind == svn.NodeDir {
		return errctx.Wrap("resolve cat target", svn.NewError(svn.ErrClientIsDirectory, fmt.Sprintf("'%s' refers to a directory", target.workingInfo.Path)))
	}
	if target.workingInfo != nil && rev == svn.RevisionWorking {
		return catWorking(target.workingInfo, destination)
	}
	return target.catRepository(ctx, targetValue, destination, options)
}

func catWorking(info *wc.Info, destination io.Writer) error {
	if len(info.WorkingProperties[props.Special]) != 0 {
		link, err := os.Readlink(info.Path)
		if err != nil {
			return errctx.Wrap("read working symlink", err)
		}
		_, err = destination.Write(props.EncodeSpecial(link))
		return err //nolint:wrapcheck // Return the exact error from the caller's writer.
	}
	input, err := os.Open(info.Path)
	if err != nil {
		return errctx.Wrap("open working file", err)
	}
	defer input.Close()
	_, err = io.Copy(destination, input)
	return err //nolint:wrapcheck // Copy can return the caller's writer error verbatim.
}

func (target *resolvedTarget) catRepository(ctx context.Context, targetValue string, destination io.Writer, options CatOptions) error {
	var contents bytes.Buffer
	_, properties, err := target.session.GetFile(ctx, target.path, target.revision, &contents, true)
	if errors.Is(err, svn.ErrFSNotFile) {
		return errctx.Wrap("resolve cat target", svn.NewError(svn.ErrClientIsDirectory, fmt.Sprintf("URL '%s' refers to a directory", svnpath.URICanonicalize(target.url))))
	}
	if err != nil {
		return errctx.Wrap("read repository file", err)
	}
	if options.IgnoreKeywords && options.EOL == "" {
		_, err = io.Copy(destination, &contents)
		return err //nolint:wrapcheck // The buffer copy returns the caller's writer error.
	}
	var values props.KeywordContext
	if !options.IgnoreKeywords {
		entry, err := target.session.Stat(ctx, target.path, target.revision)
		if err != nil {
			return errctx.Wrap("read keyword metadata", err)
		}
		if entry == nil {
			return fmt.Errorf("%w: %s", svn.ErrFSNotFound, targetValue)
		}
		values = props.KeywordContext{
			Author: entry.LastAuthor, Basename: path.Base(target.url), Date: entry.Time, Revision: entry.CreatedRev,
			Path:    strings.TrimPrefix(strings.TrimPrefix(target.url, target.repositoryRoot), "/"),
			RootURL: target.repositoryRoot, URL: target.url,
		}
	}
	return options.translate(&contents, destination, properties, values)
}

// ListOptions controls the depth, filters and metadata of a repository listing.
type ListOptions struct {
	InfoOptions
	Depth            svn.Depth
	Patterns         []string
	Fields           svn.DirentFields
	FetchLocks       bool
	IncludeExternals bool
}

// ListEntry describes a listed node and, for externals, its defining directory and local target.
type ListEntry struct {
	Path                              string
	URL                               string
	Entry                             svn.Dirent
	Lock                              *svn.Lock
	ExternalParentURL, ExternalTarget string
}

// List calls callback for each matching node, following externals when requested.
func (client *Client) List(ctx context.Context, targetValue string, options ListOptions, callback func(ListEntry) error) error {
	if callback == nil {
		return fmt.Errorf("%w: nil list callback", svn.ErrIncorrectParams)
	}
	if options.Depth == svn.DepthUnknown {
		options.Depth = svn.DepthImmediates
	}
	if options.Fields == 0 {
		options.Fields = svn.DirentAll
	}
	return client.list(ctx, targetValue, options, callback, make(map[string]bool))
}

func (client *Client) list(ctx context.Context, targetValue string, options ListOptions, callback func(ListEntry) error, visiting map[string]bool) error {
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
	patterns, err := listPatterns(options.Patterns)
	if err != nil {
		return err
	}
	var locks map[string]*svn.Lock
	if options.FetchLocks {
		locks, err = target.listLocks(ctx, options.Depth, patterns, callback)
		if err != nil {
			return err
		}
	}
	if options.IncludeExternals {
		if visiting[target.url] {
			return svn.ErrClientCycleDetected
		}
		visiting[target.url] = true
		defer delete(visiting, target.url)
	}
	dirs, err := target.listEntries(ctx, options, patterns, locks, callback)
	if err != nil {
		return err
	}
	for _, dir := range dirs {
		if externalErr := client.listExternals(ctx, target, dir, options, callback, visiting); externalErr != nil {
			return externalErr
		}
	}
	return nil
}

// svn/svn.c:2713-2725 prepares patterns before sending them to RA.
func listPatterns(patterns []string) ([]string, error) {
	if patterns == nil {
		return nil, nil
	}
	keys := make([]string, len(patterns))
	for i, pattern := range patterns {
		key, ok := svnutf.SearchKey(pattern)
		if !ok {
			return nil, fmt.Errorf("%w: invalid UTF-8 in search pattern", svn.ErrUtf8procError)
		}
		keys[i] = key
	}
	return keys, nil
}

func (target *resolvedTarget) listLocks(ctx context.Context, depth svn.Depth, patterns []string, callback func(ListEntry) error) (map[string]*svn.Lock, error) {
	all, err := target.session.GetLocks(ctx, target.path, depth)
	if err != nil {
		return nil, errctx.Wrap("list repository locks", err)
	}
	locks := map[string]*svn.Lock{}
	for _, lock := range all {
		if lock != nil {
			locks[strings.TrimPrefix(lock.Path, "/")] = lock
		}
	}
	if !svnutf.Matches(patterns, svnpath.URIBasename(target.url)) {
		return locks, nil
	}
	item, err := target.session.Stat(ctx, target.path, target.revision)
	if err != nil {
		return nil, errctx.Wrap("stat list target", err)
	}
	if item != nil && item.Kind == svn.NodeDir {
		return locks, callback(ListEntry{Path: ".", URL: target.url, Entry: *item})
	}
	return locks, nil
}

func (target *resolvedTarget) listEntries(ctx context.Context, options ListOptions, patterns []string, locks map[string]*svn.Lock, callback func(ListEntry) error) ([]string, error) {
	var dirs []string
	filter := patterns
	if options.IncludeExternals {
		kind, err := target.session.CheckPath(ctx, target.path, target.revision)
		if err != nil {
			return nil, errctx.Wrap("check external definition target", err)
		}
		if kind == svn.NodeDir {
			dirs = append(dirs, "")
		}
		if options.Depth == svn.DepthInfinity {
			// A non-matching directory may still define matching externals.
			filter = nil
		}
	}
	err := target.listChildren(ctx, filter, options.Depth, options.Fields, func(name string, entry *svn.Dirent) error {
		url := target.url
		if name == "" {
			name = svnpath.URIBasename(target.url)
		} else {
			url = joinRepositoryURL(target.url, name)
		}
		if options.IncludeExternals && options.Depth == svn.DepthInfinity && entry.Kind == svn.NodeDir {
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
	return dirs, err
}

func (client *Client) listExternals(ctx context.Context, target *resolvedTarget, dir string, options ListOptions, callback func(ListEntry) error, visiting map[string]bool) error {
	parent := target.url
	p := target.path
	if dir != "" {
		parent = joinRepositoryURL(parent, dir)
		p = path.Join(p, dir)
	}
	_, _, properties, err := target.session.GetDir(ctx, p, target.revision, 0)
	if err != nil {
		return errctx.Wrap("read external definitions", err)
	}
	defs, err := wc.ParseExternals(string(properties[props.Externals]))
	if err != nil {
		return errctx.Wrap("parse external definitions", err)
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
	return nil
}

// Ported from subversion/libsvn_client/list.c (1.15.0): list_receiver.
func (target *resolvedTarget) listChildren(ctx context.Context, patterns []string, depth svn.Depth, fields svn.DirentFields, receive func(string, *svn.Dirent) error) error {
	base, ok := svnpath.URISkipAncestor(target.repositoryRoot, target.url)
	if !ok {
		return svn.ErrRAReposRootURLMismatch
	}
	err := target.session.List(ctx, target.path, target.revision, patterns, depth, fields, func(name string, entry *svn.Dirent) error {
		relative, ok := svnpath.FspathSkipAncestor(base, name)
		if !ok {
			return svn.ErrRASessionURLMismatch
		}
		if entry == nil || relative == "" && entry.Kind != svn.NodeFile {
			return nil
		}
		return receive(relative, entry)
	})
	return err //nolint:wrapcheck // RA forwards the list callback's stop error unchanged.
}

// LogOptions selects revision ranges, history filters and optional per-revision diffs.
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

// Log delivers matching entries in range order, counting only top-level entries toward Limit.
func (client *Client) Log(ctx context.Context, targetValue string, options LogOptions, callback func(*svn.LogEntry) error) error {
	if callback == nil {
		return fmt.Errorf("%w: nil log callback", svn.ErrIncorrectParams)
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
	filter := logFilter{limit: options.Limit}
	if err := options.prepareLog(targetValue, target, &filter); err != nil {
		return err
	}
	for _, revisionRange := range options.Ranges {
		filter.parents = nil
		if rangeErr := client.logRange(ctx, targetValue, target, revisionRange, &options, &filter, callback); rangeErr != nil {
			return rangeErr
		}
		if filter.full() {
			break
		}
	}
	return nil
}

func (options *LogOptions) prepareLog(targetValue string, target *resolvedTarget, filter *logFilter) error {
	if len(options.Paths) == 0 {
		options.Paths = []string{target.path}
	}
	for _, p := range options.Paths {
		if !svnpath.RelpathIsCanonical(p) || p == ".." || strings.HasPrefix(p, "../") {
			return svn.ErrBadFilename
		}
	}
	if len(options.Ranges) == 0 {
		start := numericRevision(target.revision)
		if _, peg, _ := SplitPegTarget(targetValue); peg.Kind != svn.RevisionUnspecified {
			start = peg
		}
		if options.PegRevision.Kind != svn.RevisionUnspecified {
			start = options.PegRevision
		}
		options.Ranges = []svn.RevisionRange{{Start: start, End: numericRevision(0)}}
	}
	for _, pattern := range options.Search {
		if err := filter.search.Add(pattern, false); err != nil {
			return errctx.Wrap("prepare log search", err)
		}
	}
	return nil
}

func (client *Client) logRange(ctx context.Context, targetValue string, target *resolvedTarget, revisions svn.RevisionRange, options *LogOptions, filter *logFilter, callback func(*svn.LogEntry) error) error {
	resolve := func(rev svn.Revision) (svn.Revnum, error) {
		if target.workingInfo != nil {
			return resolveWCRevision(ctx, target.session, target.workingInfo, rev)
		}
		return resolveRARevision(ctx, target.session, rev)
	}
	start, err := resolve(revisions.Start)
	if err != nil {
		return err
	}
	end, err := resolve(revisions.End)
	if err != nil {
		return err
	}
	if err = target.anchorLog(ctx, max(start, end)); err != nil {
		return err
	}
	err = target.session.Log(ctx, ra.LogOptions{
		Paths: options.Paths, Start: start, End: end, DiscoverChangedPaths: options.DiscoverChangedPaths,
		StrictNodeHistory: options.StopOnCopy, IncludeMerged: options.IncludeMerged, RevProps: options.RevisionProperties,
	}, func(entry *svn.LogEntry) error {
		if !filter.match(entry) {
			return nil
		}
		if !entry.Revision.IsValid() {
			return callback(entry)
		}
		if callbackErr := callback(entry); callbackErr != nil {
			return callbackErr
		}
		if options.DiffOutput != nil && entry.Revision > 0 {
			left := DiffTarget{Target: targetValue, Revision: numericRevision(entry.Revision - 1)}
			right := DiffTarget{Target: targetValue, Revision: numericRevision(entry.Revision)}
			return client.Diff(ctx, left, right, options.DiffOutput, options.DiffOptions)
		}
		return nil
	})
	return err //nolint:wrapcheck // Log must return a callback's stop error verbatim.
}

// Log paths are interpreted at the younger endpoint of each range.
func (target *resolvedTarget) anchorLog(ctx context.Context, younger svn.Revnum) error {
	anchor := target.url
	if younger != target.revision && target.revision.IsValid() {
		if err := target.session.Reparent(ctx, target.url); err != nil {
			return errctx.Wrap("restore log target", err)
		}
		locations, err := target.session.GetLocations(ctx, "", target.revision, []svn.Revnum{younger})
		if err != nil {
			return errctx.Wrap("trace log target", err)
		}
		loc, ok := locations[younger]
		if !ok {
			return errctx.Wrap("trace log target", svn.NewError(svn.ErrClientUnrelatedResources, fmt.Sprintf("Unable to find repository location for '%s' in revision %d", target.url, younger)))
		}
		anchor = svnpath.URIJoin(target.repositoryRoot, strings.TrimPrefix(loc, "/"))
	}
	if target.session.URL() != anchor {
		return errctx.Wrap("anchor log range", target.session.Reparent(ctx, anchor))
	}
	return nil
}

type logFilter struct {
	search          svnutf.LogSearch
	limit, searched int
	parents         []bool // Whether each open merge was delivered after search filtering.
}

func (f *logFilter) full() bool {
	return f.limit > 0 && f.searched >= f.limit
}

func (f *logFilter) match(entry *svn.LogEntry) bool {
	depth := len(f.parents)
	if depth == 0 && f.full() {
		return false
	}
	if !entry.Revision.IsValid() {
		if depth == 0 {
			return false
		}
		sent := f.parents[depth-1]
		f.parents = f.parents[:depth-1]
		return sent
	}
	// svn/svn.c:955-956 limits entries searched, not matches.
	if depth == 0 {
		f.searched++
	}
	match := f.search.Match(entry, false, false)
	if entry.HasChildren {
		f.parents = append(f.parents, match)
	}
	return match
}

// PropertyOptions selects the target revision and working-copy property layer.
type PropertyOptions struct {
	InfoOptions
	Depth svn.Depth
	Base  bool
}

func workingCopyTarget(value string, revision svn.Revision) bool {
	return !svnpath.IsURL(value) && (revision.Kind == svn.RevisionUnspecified || revision.Kind == svn.RevisionWorking || revision.Kind == svn.RevisionBase)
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
	if workingCopyTarget(value, revision) {
		db, err := wc.Open(ctx, value, wc.Options{})
		if err != nil {
			return errctx.Wrap("open property walk", err)
		}
		defer func() { _ = db.Close() }()
		if _, err = db.Info(ctx, value); err != nil {
			return errctx.Wrap("read property walk target", err)
		}
		layer := wc.PropertiesWorking
		if revision.Kind == svn.RevisionBase {
			layer = wc.PropertiesBase
		}
		err = db.WalkProperties(ctx, value, depth, layer, func(name string, _ svn.Props) error {
			return visit(filepath.Join(db.RootPath(), filepath.FromSlash(name)))
		})
		return err //nolint:wrapcheck // WalkTargets passes the visitor's error back unchanged.
	}
	if err := visit(value); err != nil {
		return err
	}
	return client.List(ctx, value, ListOptions{InfoOptions: InfoOptions{Revision: revision}, Depth: depth}, func(entry ListEntry) error { return visit(entry.URL) })
}

// InheritedProperties returns ancestor properties from the root down, with
// local source paths inside the WC and URLs for repository sources.
func (client *Client) InheritedProperties(ctx context.Context, value string, revision svn.Revision) ([]ra.InheritedProps, error) {
	if !workingCopyTarget(value, revision) {
		t, err := client.resolveTarget(ctx, value, InfoOptions{Revision: revision})
		if err != nil {
			return nil, err
		}
		defer t.close()
		items, err := t.session.GetInheritedProps(ctx, t.path, t.revision)
		if err != nil {
			return nil, errctx.Wrap("read inherited repository properties", err)
		}
		for i := range items {
			items[i].Path = svnpath.URIJoin(t.repositoryRoot, strings.TrimPrefix(items[i].Path, "/"))
		}
		return items, nil
	}
	return inheritedWCProperties(ctx, value, revision)
}

func inheritedWCProperties(ctx context.Context, value string, revision svn.Revision) ([]ra.InheritedProps, error) {
	db, err := wc.Open(ctx, value, wc.Options{})
	if err != nil {
		return nil, errctx.Wrap("open inherited property working copy", err)
	}
	defer func() { _ = db.Close() }()
	info, err := db.Info(ctx, value)
	if err != nil {
		return nil, errctx.Wrap("read inherited property target", err)
	}
	var items []ra.InheritedProps
	for info.Path != db.RootPath() {
		parent, parentErr := db.Info(ctx, filepath.Dir(info.Path))
		if parentErr != nil {
			return nil, errctx.Wrap("read property ancestor", parentErr)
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
		return nil, errctx.Wrap("read cached inherited properties", err)
	}
	for _, item := range slices.Backward(cached) {
		items = append(items, ra.InheritedProps{Path: svnpath.URIJoin(db.RepositoryRoot(), strings.TrimPrefix(item.RepositoryPath, "/")), Props: item.Properties})
	}
	slices.Reverse(items)
	return items, nil
}

// PropList returns the regular properties of a versioned node.
func (client *Client) PropList(ctx context.Context, targetValue string, options PropertyOptions) (svn.Props, error) {
	return client.readProperties(ctx, targetValue, options, false)
}

func (client *Client) readProperties(ctx context.Context, targetValue string, options PropertyOptions, get bool) (svn.Props, error) {
	if workingCopyTarget(targetValue, options.Revision) {
		db, err := wc.Open(ctx, targetValue, wc.Options{})
		if err != nil {
			return nil, errctx.Wrap("open property working copy", err)
		}
		defer func() { _ = db.Close() }()
		layer := wc.PropertiesWorking
		if options.Base || options.Revision.Kind == svn.RevisionBase {
			layer = wc.PropertiesBase
		}
		properties, err := db.PropList(ctx, targetValue, layer)
		return properties, errctx.Wrap("read working copy properties", err)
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
		return nil, errctx.Wrap("check property target", err)
	}
	if kind == svn.NodeFile {
		_, properties, err := target.session.GetFile(ctx, target.path, target.revision, nil, true)
		return regularProps(properties), errctx.Wrap("read file properties", err)
	}
	if kind == svn.NodeDir {
		_, _, properties, err := target.session.GetDir(ctx, target.path, target.revision, 0)
		return regularProps(properties), errctx.Wrap("read directory properties", err)
	}
	if get && kind == svn.NodeNone {
		return nil, errctx.Wrap("check property target", svn.NewError(svn.ErrEntryNotFound, fmt.Sprintf("'%s' does not exist in revision %d", target.url, target.revision)))
	}
	return nil, errctx.Wrap("check property target", svn.NewError(svn.ErrNodeUnknownKind, fmt.Sprintf("Unknown node kind for '%s'", target.url)))
}

// PropGet returns a copy of the named property and whether it exists.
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

// RevisionProperties returns the properties attached to a repository revision.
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
	properties, err := target.session.RevProps(ctx, n)
	return properties, errctx.Wrap("read revision properties", err)
}

// SetRevisionProperty sets or deletes a revision property, checking oldValue unless forced.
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
		return errctx.Wrap("change revision property", err)
	}
	action := notify.ActionRevisionPropertySet
	if value == nil {
		action = notify.ActionRevisionPropertyDeleted
	}
	client.notify(notify.Notify{Action: action, Path: targetValue, PropertyName: name, Revision: n})
	return nil
}

// Mergeinfo reads repository merge tracking data with the requested inheritance.
func (client *Client) Mergeinfo(ctx context.Context, targetValue string, revision svn.Revision, inheritance mergeinfo.Inheritance, includeDescendants bool) (map[string]mergeinfo.Mergeinfo, error) {
	target, err := client.resolveTarget(ctx, targetValue, InfoOptions{Revision: revision})
	if err != nil {
		return nil, err
	}
	defer target.close()
	entries, err := target.session.GetMergeinfo(ctx, []string{target.path}, target.revision, inheritance, includeDescendants)
	return entries, errctx.Wrap("read repository mergeinfo", err)
}

// MergeinfoRevisions returns merged or eligible source revisions in ascending order.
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
	start, end, err = mergeinfoBounds(ctx, source, target, showMerged, start, end)
	if err != nil {
		return nil, err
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
	return filterMergeinfo(ctx, source, catalog, showMerged, start, end, recursive, partial)
}

func mergeinfoBounds(ctx context.Context, source, target *resolvedTarget, showMerged bool, start, end svn.Revnum) (svn.Revnum, svn.Revnum, error) {
	sourceUUID, err := source.session.UUID(ctx)
	if err != nil {
		return 0, 0, errctx.Wrap("read merge source UUID", err)
	}
	targetUUID, err := target.session.UUID(ctx)
	if err != nil {
		return 0, 0, errctx.Wrap("read merge target UUID", err)
	}
	if sourceUUID != targetUUID {
		return 0, 0, fmt.Errorf("%w: mergeinfo sources belong to different repositories", svn.ErrClientUnrelatedResources)
	}
	if !end.IsValid() {
		end = source.revision
	}
	if start < 1 {
		start = 1
	}
	if !showMerged {
		ancestor, ancestorErr := youngestCommonLocation(ctx, source, target)
		if ancestorErr != nil {
			return 0, 0, ancestorErr
		}
		if ancestor >= start {
			start = ancestor + 1
		}
	}
	return start, end, nil
}

func filterMergeinfo(ctx context.Context, source *resolvedTarget, catalog mergeinfo.Catalog, showMerged bool, start, end svn.Revnum, recursive bool, partial map[svn.Revnum]bool) ([]svn.Revnum, error) {
	sourcePath, ok := svnpath.URISkipAncestor(source.repositoryRoot, source.url)
	if !ok {
		return nil, svn.ErrRAIllegalURL
	}
	if start > source.revision {
		return nil, nil
	}
	history := mergeSourceHistory{root: sourcePath == ""}
	err := source.session.GetLocationSegments(ctx, source.path, source.revision, source.revision, start, func(s ra.LocationSegment) error {
		history.segments = append(history.segments, s)
		return nil
	})
	if err != nil {
		return nil, errctx.Wrap("trace merge source", err)
	}
	result := make([]svn.Revnum, 0)
	err = source.session.Log(ctx, ra.LogOptions{Paths: []string{source.path}, Start: source.revision, End: start, DiscoverChangedPaths: recursive}, func(entry *svn.LogEntry) error {
		if entry.Revision > end {
			return nil
		}
		coverage := history.revisionCoverage(catalog, entry, recursive)
		if showMerged && coverage.merged || !showMerged && coverage.eligible {
			result = append(result, entry.Revision)
			if partial != nil {
				partial[entry.Revision] = coverage.merged && coverage.eligible
			}
		}
		return nil
	})
	if err != nil {
		return nil, errctx.Wrap("read merge source log", err)
	}
	slices.Sort(result)
	return result, nil
}

// A partially merged revision is both merged and eligible.
type mergeCoverage struct {
	merged, eligible bool
}

type mergeSourceHistory struct {
	root     bool
	segments []ra.LocationSegment
}

func (history *mergeSourceHistory) revisionCoverage(catalog mergeinfo.Catalog, entry *svn.LogEntry, recursive bool) mergeCoverage {
	// Segment and log callbacks both run youngest first. Use the source's
	// name at each revision, including history before a rename.
	for len(history.segments) > 0 && entry.Revision < history.segments[0].RangeStart {
		history.segments = history.segments[1:]
	}
	var coverage mergeCoverage
	if len(history.segments) == 0 || entry.Revision > history.segments[0].RangeEnd || history.segments[0].Path == "" && !history.root {
		return coverage
	}
	source := "/" + strings.Trim(history.segments[0].Path, "/")
	if !recursive || len(entry.ChangedPaths) == 0 {
		coverage.check(catalog, source, ".", entry.Revision, recursive)
		return coverage
	}
	for _, change := range entry.ChangedPaths {
		rel, ok := svnpath.FspathSkipAncestor(source, change.Path)
		// mergeinfo.c:1360: a source cannot merge its own creation or deletion.
		if ok && (rel != "" || change.Action == svn.LogModified) {
			coverage.check(catalog, source, path.Clean(rel), entry.Revision, recursive)
		}
	}
	return coverage
}

func (coverage *mergeCoverage) check(catalog mergeinfo.Catalog, source, name string, revision svn.Revnum, recursive bool) {
	// The nearest explicit subtree overrides inherited mergeinfo.
	parent := name
	info, exists := catalog[parent]
	for !exists && parent != "." {
		parent = path.Dir(parent)
		info, exists = catalog[parent]
	}
	for _, span := range info[path.Join(source, parent)] {
		if span.Start < revision && revision <= span.End {
			coverage.merged = true
			if !span.Inheritable && (!recursive || name != parent) {
				coverage.eligible = true
			}
			return
		}
	}
	coverage.eligible = true
}

// mergeinfo.c:1669. Catalog keys are relative to the merge target.
func (client *Client) mergeinfoCatalog(ctx context.Context, target *resolvedTarget, recursive bool) (mergeinfo.Catalog, error) {
	if target.workingInfo == nil {
		entries, err := target.session.GetMergeinfo(ctx, []string{target.path}, target.revision, mergeinfo.InheritanceInherited, recursive)
		if err != nil {
			return nil, errctx.Wrap("read mergeinfo catalog", err)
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
		entries, ancestorErr := target.session.GetMergeinfo(ctx, []string{target.path}, target.revision, mergeinfo.InheritanceNearestAncestor, false)
		if ancestorErr != nil {
			return nil, errctx.Wrap("read ancestor mergeinfo", ancestorErr)
		}
		for _, info := range entries {
			catalog["."] = info
		}
	}
	if !recursive {
		return catalog, nil
	}
	return catalog, target.collectSubtreeMergeinfo(ctx, catalog)
}

func (target *resolvedTarget) collectSubtreeMergeinfo(ctx context.Context, catalog mergeinfo.Catalog) error {
	root := target.workingInfo.Path
	err := target.workingCopy.Status(ctx, root, wc.StatusOptions{Depth: svn.DepthInfinity, Verbose: true}, func(s *wc.Status) error {
		if s.Path == root || !s.HasProperties || s.NodeStatus == wc.StatusDeleted {
			return nil
		}
		info, err := target.workingCopy.Info(ctx, s.Path)
		if err != nil {
			return errctx.Wrap("read subtree properties", err)
		}
		raw, ok := info.WorkingProperties[props.Mergeinfo]
		if !ok {
			return nil
		}
		rel, err := filepath.Rel(root, s.Path)
		if err != nil {
			return errctx.Wrap("relativize mergeinfo subtree", err)
		}
		catalog[filepath.ToSlash(rel)], err = mergeinfo.Parse(string(raw))
		return errctx.Wrap("parse subtree mergeinfo", err)
	})
	return errctx.Wrap("collect subtree mergeinfo", err)
}

// MergeinfoLog delivers merged or eligible source log entries youngest first.
func (client *Client) MergeinfoLog(ctx context.Context, sourceValue, targetValue string, revision svn.Revision, showMerged bool, start, end svn.Revnum, callback func(*svn.LogEntry) error) error {
	return client.MergeinfoLogDepth(ctx, sourceValue, targetValue, revision, showMerged, start, end, svn.DepthEmpty, callback)
}

// MergeinfoLogDepth accounts for explicit subtrees at depth infinity.
func (client *Client) MergeinfoLogDepth(ctx context.Context, sourceValue, targetValue string, revision svn.Revision, showMerged bool, start, end svn.Revnum, depth svn.Depth, callback func(*svn.LogEntry) error) error {
	if depth != svn.DepthEmpty && depth != svn.DepthInfinity && depth != svn.DepthUnknown {
		return svn.ErrIncorrectParams
	}
	if callback == nil {
		return fmt.Errorf("%w: nil mergeinfo log callback", svn.ErrIncorrectParams)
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
