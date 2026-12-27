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
	"syscall"

	"github.com/otuschhoff/go-svn/internal/spillbuf"
	"github.com/otuschhoff/go-svn/internal/svnutf"
	"github.com/otuschhoff/go-svn/mergeinfo"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
	"github.com/otuschhoff/go-svn/wc"
)

const (
	wcAdminDirName  = ".svn"
	wcDBFileName    = "wc.db"
	catSpillPattern = "gosvn-cat-*"
)

type statusRun struct {
	client      *Client
	db          *wc.Database
	externalDBs map[string]*wc.Database // nil values record non-checked-out or non-nested externals
	target      string
	revision    svn.Revision
	options     wc.StatusOptions
	receive     func(*wc.Status) error
	against     svn.Revnum
}

// Status returns the revision compared against, or InvalidRevnum for local status.
func (client *Client) Status(ctx context.Context, target string, revision svn.Revision, options wc.StatusOptions, receive func(*wc.Status) error) (svn.Revnum, error) {
	if receive == nil {
		return svn.InvalidRevnum, svn.NewError(svn.ErrIncorrectParams, "nil status callback")
	}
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
	defer run.closeExternalDBs()
	dirs, parents := externalDirectories(externals)
	err = run.db.Status(ctx, run.target, run.options, func(s *wc.Status) error {
		if handled, addErr := run.additionInExternal(ctx, s, dirs); handled {
			return addErr
		}
		markExternal(s, dirs, parents)
		return run.receive(s)
	})
	run.closeExternalDBs()
	if err != nil {
		return err
	}
	// Nested definitions can belong to an outer WC, not to the parent external.
	abs, err := filepath.Abs(run.target)
	if err != nil {
		return fmt.Errorf("resolve status target: %w", err)
	}
	for _, ext := range externals {
		if err := ctx.Err(); err != nil {
			return err
		}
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
	external := run.externalAt(ctx, parent)
	if external == nil {
		return false, nil
	}
	return true, external.Status(ctx, s.Path, wc.StatusOptions{Depth: svn.DepthEmpty, Verbose: true}, func(local *wc.Status) error {
		local.RepositoryStatus = s.RepositoryStatus
		local.RelativePath = s.RelativePath
		return run.receive(local)
	})
}

func (run *statusRun) closeExternalDBs() {
	for key, db := range run.externalDBs {
		if db != nil {
			_ = db.Close()
		}
		delete(run.externalDBs, key)
	}
}

func (run *statusRun) externalAt(ctx context.Context, parent string) *wc.Database {
	if db, cached := run.externalDBs[parent]; cached {
		return db
	}
	if run.externalDBs == nil {
		run.externalDBs = make(map[string]*wc.Database)
	}
	extDB, err := wc.Open(ctx, filepath.Join(run.db.RootPath(), filepath.FromSlash(parent)), wc.Options{})
	if err != nil {
		if ctx.Err() == nil {
			run.externalDBs[parent] = nil
		}
		return nil
	}
	if extDB.RootPath() == run.db.RootPath() {
		_ = extDB.Close()
		run.externalDBs[parent] = nil
		return nil
	}
	run.externalDBs[parent] = extDB
	return extDB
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
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || err == nil && !stat.IsDir() {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("stat external %s: %w", name, err)
	}
	_, err = os.Stat(filepath.Join(name, wcAdminDirName, wcDBFileName))
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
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
	defer func() { _ = base.Close() }()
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

// Cat writes the contents of a file target to destination.
func (client *Client) Cat(ctx context.Context, targetValue string, destination io.Writer, options CatOptions) error {
	if destination == nil {
		return svn.NewError(svn.ErrIncorrectParams, "nil cat destination")
	}
	name, peg, err := SplitPegTarget(targetValue)
	if err != nil {
		return err
	}
	if options.Revision.Kind == svn.RevisionUnspecified {
		options.Revision = peg
	}
	rev := options.Revision.Kind
	localPeg := !svnpath.IsURL(name) && isWorkingRevision(peg.Kind)
	if localPeg && (rev == svn.RevisionUnspecified || rev == svn.RevisionBase) {
		baseErr := client.catBase(ctx, name, destination, options)
		if errors.Is(baseErr, svn.ErrWCPathNotFound) || errors.Is(baseErr, svn.ErrWCNotWorkingCopy) {
			abs, _ := filepath.Abs(name)
			return svn.NewError(svn.ErrUnversionedResource, fmt.Sprintf("'%s' is not under version control", abs))
		}
		return baseErr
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
		return catWorking(target.workingInfo, destination)
	}
	return target.cat(ctx, targetValue, destination, options)
}

// isWorkingRevision reports whether kind can be read from a working copy alone.
func isWorkingRevision(kind svn.RevisionKind) bool {
	return kind == svn.RevisionUnspecified || kind == svn.RevisionWorking || kind == svn.RevisionBase
}

func catWorking(info *wc.Info, destination io.Writer) error {
	if len(info.WorkingProperties[props.Special]) != 0 {
		link, err := os.Readlink(info.Path)
		if err != nil {
			return fmt.Errorf("read working symlink: %w", err)
		}
		_, err = destination.Write(props.EncodeSpecial(link))
		return err
	}
	input, err := os.Open(info.Path)
	if err != nil {
		return fmt.Errorf("open working file: %w", err)
	}
	defer func() { _ = input.Close() }()
	_, err = io.Copy(destination, input)
	return err
}

func (target *resolvedTarget) cat(ctx context.Context, name string, destination io.Writer, options CatOptions) error {
	if options.IgnoreKeywords && options.EOL == "" {
		_, _, err := target.session.GetFile(ctx, target.path, target.revision, destination, false)
		return target.wrapCatGetFileError(err)
	}
	var contents spillbuf.Buffer
	contents.Pattern = catSpillPattern
	defer func() { _ = contents.Close() }()
	_, properties, err := target.session.GetFile(ctx, target.path, target.revision, &contents, true)
	if err != nil {
		return target.wrapCatGetFileError(err)
	}
	keywords, err := target.catKeywords(ctx, name, properties, options.IgnoreKeywords)
	if err != nil {
		return err
	}
	eol := options.EOL
	if eol == "" {
		eol = string(properties[props.EOLStyle])
	}
	reader, err := contents.Reader()
	if err != nil {
		return fmt.Errorf("open staged cat buffer: %w", err)
	}
	if len(keywords) == 0 && eol == "" {
		_, err = io.Copy(destination, reader)
		return err
	}
	return props.Translate(reader, destination, eol, keywords, true, true)
}

func (target *resolvedTarget) wrapCatGetFileError(err error) error {
	if errors.Is(err, svn.ErrFSNotFile) {
		return svn.NewError(svn.ErrClientIsDirectory, fmt.Sprintf("URL '%s' refers to a directory", svnpath.URICanonicalize(target.url)))
	}
	return err
}

func (target *resolvedTarget) catKeywords(ctx context.Context, name string, properties svn.Props, ignore bool) (props.KeywordValues, error) {
	spec := string(properties[props.Keywords])
	if ignore || strings.TrimSpace(spec) == "" {
		return nil, nil
	}
	entry, err := target.session.Stat(ctx, target.path, target.revision)
	if err != nil {
		return nil, err
	}
	if entry == nil {
		return nil, svn.NewError(svn.ErrFSNotFound, name)
	}
	repositoryPath, _ := svnpath.URISkipAncestor(target.repositoryRoot, target.url)
	return props.ParseKeywords(spec, props.KeywordContext{
		Author: entry.LastAuthor, Basename: path.Base(repositoryPath), Date: entry.Time, Revision: entry.CreatedRev,
		Path: repositoryPath, RootURL: target.repositoryRoot, URL: target.url,
	}), nil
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
	patterns, err := searchKeys(options.Patterns)
	if err != nil {
		return err
	}
	l := &lister{client: client, target: target, options: options, depth: options.Depth, patterns: patterns, locks: map[string]*svn.Lock{}, callback: callback, visiting: visiting}
	if l.depth == svn.DepthUnknown {
		l.depth = svn.DepthImmediates
	}
	return l.run(ctx)
}

func (l *lister) run(ctx context.Context) error {
	if l.options.FetchLocks {
		if err := l.fetchLocks(ctx); err != nil {
			return err
		}
	}
	filter := l.patterns
	if l.options.IncludeExternals {
		if l.visiting[l.target.url] {
			return svn.ErrClientCycleDetected
		}
		l.visiting[l.target.url] = true
		defer delete(l.visiting, l.target.url)
		if l.depth == svn.DepthInfinity {
			// A non-matching directory may still define matching externals.
			filter = nil
		}
		if err := l.addRoot(ctx); err != nil {
			return err
		}
	}
	fields := l.options.Fields
	if fields == 0 {
		fields = svn.DirentAll
	}
	if err := l.target.listChildren(ctx, filter, l.depth, fields, l.entry); err != nil {
		return err
	}
	for _, dir := range l.dirs {
		if err := l.externals(ctx, dir); err != nil {
			return err
		}
	}
	return nil
}

// addRoot records the target as a possible source of externals if it is a directory.
func (l *lister) addRoot(ctx context.Context) error {
	kind, err := l.target.session.CheckPath(ctx, l.target.path, l.target.revision)
	if err == nil && kind == svn.NodeDir {
		l.dirs = append(l.dirs, "")
	}
	return err
}

// searchKeys prepares patterns before sending them to RA (svn/svn.c:2713-2725).
func searchKeys(patterns []string) ([]string, error) {
	if patterns == nil {
		return nil, nil
	}
	keys := make([]string, len(patterns))
	for i, pattern := range patterns {
		key, ok := svnutf.SearchKey(pattern)
		if !ok {
			return nil, svn.NewError(svn.ErrUtf8procError, "invalid UTF-8 in search pattern")
		}
		keys[i] = key
	}
	return keys, nil
}

type lister struct {
	client   *Client
	target   *resolvedTarget
	options  ListOptions
	depth    svn.Depth
	patterns []string
	locks    map[string]*svn.Lock
	dirs     []string // Directories that can define externals.
	callback func(ListEntry) error
	visiting map[string]bool
}

// fetchLocks also reports the target itself if it is a directory.
func (l *lister) fetchLocks(ctx context.Context) error {
	target := l.target
	all, err := target.session.GetLocks(ctx, target.path, l.depth)
	if err != nil && !errors.Is(err, svn.ErrFSNotFound) { // The listing reports a missing target.
		return err
	}
	for _, lock := range all {
		if lock != nil {
			l.locks[strings.TrimPrefix(lock.Path, "/")] = lock
		}
	}
	if !svnutf.Matches(l.patterns, svnpath.URIBasename(target.url)) {
		return nil
	}
	item, err := target.session.Stat(ctx, target.path, target.revision)
	if err != nil || item == nil || item.Kind != svn.NodeDir {
		return err
	}
	return l.callback(ListEntry{Path: ".", URL: target.url, Entry: *item})
}

func (l *lister) entry(name string, entry *svn.Dirent) error {
	url := l.target.url
	if name == "" {
		name = svnpath.URIBasename(url)
	} else {
		url = joinRepositoryURL(url, name)
	}
	if l.options.IncludeExternals && l.depth == svn.DepthInfinity && entry.Kind == svn.NodeDir {
		l.dirs = append(l.dirs, name)
	}
	if !svnutf.Matches(l.patterns, name) {
		return nil
	}
	item := *entry
	item.Path = name
	rel, _ := svnpath.URISkipAncestor(l.target.repositoryRoot, url)
	return l.callback(ListEntry{Path: name, URL: url, Entry: item, Lock: l.locks[rel]})
}

func (l *lister) externals(ctx context.Context, dir string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	parent := l.target.url
	p := l.target.path
	if dir != "" {
		parent = joinRepositoryURL(parent, dir)
		p = path.Join(p, dir)
	}
	_, _, properties, err := l.target.session.GetDir(ctx, p, l.target.revision, 0)
	if err != nil || len(properties[props.Externals]) == 0 {
		return err
	}
	defs, err := wc.ParseExternals(string(properties[props.Externals]))
	if err != nil {
		return err
	}
	for _, def := range defs {
		if err := l.listExternal(ctx, parent, def); err != nil {
			return err
		}
	}
	return nil
}

func (l *lister) listExternal(ctx context.Context, parent string, def wc.ExternalDefinition) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	url, err := resolveExportExternalURL(l.target.repositoryRoot, parent, def.URL)
	if err != nil {
		return err
	}
	child := l.options
	child.InfoOptions = InfoOptions{Revision: def.OperativeRevision, PegRevision: def.PegRevision}
	if child.Revision.Kind == svn.RevisionUnspecified {
		child.Revision = def.PegRevision
	}
	return l.client.list(ctx, url+"@", child, func(entry ListEntry) error {
		if entry.ExternalTarget == "" {
			entry.ExternalParentURL, entry.ExternalTarget = parent, def.LocalPath
		}
		return l.callback(entry)
	}, l.visiting)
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

// operativeRevision defaults to the peg revision, given as an option or in value.
func operativeRevision(value string, options InfoOptions) (svn.Revision, error) {
	if options.Revision.Kind != svn.RevisionUnspecified {
		return options.Revision, nil
	}
	if options.PegRevision.Kind != svn.RevisionUnspecified {
		return options.PegRevision, nil
	}
	_, peg, err := SplitPegTarget(value)
	return peg, err
}

type logRun struct {
	client   *Client
	target   *resolvedTarget
	name     string
	paths    []string
	options  LogOptions
	callback func(*svn.LogEntry) error
	search   svnutf.LogSearch
	searched int
	parents  []bool // Whether each open merge was delivered after search filtering.
}

// Log reports the history of a target.
func (client *Client) Log(ctx context.Context, targetValue string, options LogOptions, callback func(*svn.LogEntry) error) error {
	if callback == nil {
		return svn.NewError(svn.ErrIncorrectParams, "nil log callback")
	}
	var err error
	options.Revision, err = operativeRevision(targetValue, options.InfoOptions)
	if err != nil {
		return err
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
	if slices.ContainsFunc(paths, func(p string) bool {
		return !svnpath.RelpathIsCanonical(p) || p == ".." || strings.HasPrefix(p, "../")
	}) {
		return svn.ErrBadFilename
	}
	run := &logRun{client: client, target: target, name: targetValue, paths: paths, options: options, callback: callback}
	for _, pattern := range options.Search {
		if err := run.search.Add(pattern, false); err != nil {
			return err
		}
	}
	if len(options.Ranges) == 0 {
		return run.logRange(ctx, run.defaultRange())
	}
	for _, revisionRange := range options.Ranges {
		if err := run.logRange(ctx, revisionRange); err != nil || run.limitReached() {
			return err
		}
	}
	return nil
}

func (run *logRun) defaultRange() svn.RevisionRange {
	start := numericRevision(run.target.revision)
	if _, peg, _ := SplitPegTarget(run.name); peg.Kind != svn.RevisionUnspecified {
		start = peg
	}
	if run.options.PegRevision.Kind != svn.RevisionUnspecified {
		start = run.options.PegRevision
	}
	return svn.RevisionRange{Start: start, End: numericRevision(0)}
}

func (run *logRun) limitReached() bool {
	return run.options.Limit > 0 && run.searched >= run.options.Limit
}

func (run *logRun) resolve(ctx context.Context, rev svn.Revision) (svn.Revnum, error) {
	if run.target.workingInfo != nil {
		return resolveWCRevision(ctx, run.target.session, run.target.workingInfo, rev)
	}
	return resolveRARevision(ctx, run.target.session, rev)
}

func (run *logRun) logRange(ctx context.Context, revisionRange svn.RevisionRange) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	start, err := run.resolve(ctx, revisionRange.Start)
	if err != nil {
		return err
	}
	end, err := run.resolve(ctx, revisionRange.End)
	if err != nil {
		return err
	}
	if err := run.reparent(ctx, max(start, end)); err != nil {
		return err
	}
	run.parents = nil
	return run.target.session.Log(ctx, ra.LogOptions{
		Paths: run.paths, Start: start, End: end, DiscoverChangedPaths: run.options.DiscoverChangedPaths,
		StrictNodeHistory: run.options.StopOnCopy, IncludeMerged: run.options.IncludeMerged, RevProps: run.options.RevisionProperties,
	}, func(entry *svn.LogEntry) error { return run.entry(ctx, entry) })
}

// reparent moves the session to the target's location at the younger endpoint
// of a range, where log paths are interpreted.
func (run *logRun) reparent(ctx context.Context, younger svn.Revnum) error {
	target := run.target
	anchor := target.url
	if younger != target.revision && target.revision.IsValid() {
		if err := target.session.Reparent(ctx, target.url); err != nil {
			return err
		}
		locations, err := target.session.GetLocations(ctx, "", target.revision, []svn.Revnum{younger})
		if err != nil {
			return err
		}
		loc, ok := locations[younger]
		if !ok {
			return svn.NewError(svn.ErrClientUnrelatedResources, fmt.Sprintf("Unable to find repository location for '%s' in revision %d", target.url, younger))
		}
		anchor = svnpath.URIJoin(target.repositoryRoot, strings.TrimPrefix(loc, "/"))
	}
	if target.session.URL() == anchor {
		return nil
	}
	return target.session.Reparent(ctx, anchor)
}

func (run *logRun) entry(ctx context.Context, entry *svn.LogEntry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if entry == nil {
		return nil
	}
	depth := len(run.parents)
	if depth == 0 && run.limitReached() {
		return nil
	}
	if !entry.Revision.IsValid() {
		return run.endMerge(entry)
	}
	// svn/svn.c:955-956 limits entries searched, not matches.
	if depth == 0 {
		run.searched++
	}
	match := run.search.Match(entry, false, false)
	if entry.HasChildren {
		run.parents = append(run.parents, match)
	}
	if !match {
		return nil
	}
	if err := run.callback(entry); err != nil {
		return err
	}
	if run.options.DiffOutput == nil || entry.Revision <= 0 {
		return nil
	}
	left := DiffTarget{Target: run.name, Revision: numericRevision(entry.Revision - 1)}
	right := DiffTarget{Target: run.name, Revision: numericRevision(entry.Revision)}
	return run.client.Diff(ctx, left, right, run.options.DiffOutput, run.options.DiffOptions)
}

func (run *logRun) endMerge(entry *svn.LogEntry) error {
	last := len(run.parents) - 1
	if last < 0 {
		return nil
	}
	sent := run.parents[last]
	run.parents = run.parents[:last]
	if !sent {
		return nil
	}
	return run.callback(entry)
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
// The URL of a descendant with an '@' ends with an empty peg revision.
func (client *Client) WalkTargets(ctx context.Context, value string, revision svn.Revision, depth svn.Depth, visit func(string) error) error {
	if visit == nil {
		return svn.NewError(svn.ErrIncorrectParams, "nil target callback")
	}
	if depth <= svn.DepthEmpty {
		return visit(value)
	}
	if !svnpath.IsURL(value) && (revision.Kind == svn.RevisionUnspecified || revision.Kind == svn.RevisionWorking || revision.Kind == svn.RevisionBase) {
		return walkWorkingTargets(ctx, value, revision, depth, visit)
	}
	if err := visit(value); err != nil {
		return err
	}
	return client.List(ctx, value, ListOptions{InfoOptions: InfoOptions{Revision: revision}, Depth: depth}, func(entry ListEntry) error {
		if strings.Contains(entry.URL, "@") {
			return visit(entry.URL + "@") // no peg revision
		}
		return visit(entry.URL)
	})
}

func walkWorkingTargets(ctx context.Context, value string, revision svn.Revision, depth svn.Depth, visit func(string) error) error {
	db, err := wc.Open(ctx, value, wc.Options{})
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	layer := wc.PropertiesWorking
	if revision.Kind == svn.RevisionBase {
		layer = wc.PropertiesBase
	}
	if _, err = db.PropList(ctx, value, layer); errors.Is(err, svn.ErrUnversionedResource) {
		return visit(value) // The walk skips absent nodes, but the caller named this one.
	}
	if err != nil {
		return err
	}
	return db.WalkProperties(ctx, value, depth, layer, func(name string, _ svn.Props) error {
		return visit(filepath.Join(db.RootPath(), filepath.FromSlash(name)))
	})
}

// InheritedProperties returns ancestor properties from the root down, with
// local source paths inside the WC and URLs for repository sources.
func (client *Client) InheritedProperties(ctx context.Context, value string, revision svn.Revision) ([]ra.InheritedProps, error) {
	if svnpath.IsURL(value) || !isWorkingRevision(revision.Kind) {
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
	items, top, err := ancestorProperties(ctx, db, info, revision.Kind == svn.RevisionBase)
	if err != nil {
		return nil, err
	}
	cached, err := db.InheritedPropList(ctx, top)
	if err != nil {
		return nil, err
	}
	for _, item := range slices.Backward(cached) {
		items = append(items, ra.InheritedProps{Path: svnpath.URIJoin(db.RepositoryRoot(), strings.TrimPrefix(item.RepositoryPath, "/")), Props: item.Properties})
	}
	slices.Reverse(items)
	return items, nil
}

// ancestorProperties returns the properties of the parents of info in its
// working copy, nearest first, and the topmost path that was reached. It stops
// at a switched node.
func ancestorProperties(ctx context.Context, db *wc.Database, info *wc.Info, base bool) ([]ra.InheritedProps, string, error) {
	var items []ra.InheritedProps
	for info.Path != db.RootPath() {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		parent, err := db.Info(ctx, filepath.Dir(info.Path))
		if err != nil {
			return nil, "", err
		}
		if info.OperationDepth == 0 && parent.URL != "" && svnpath.URIDirname(info.URL) != parent.URL {
			break
		}
		p := parent.WorkingProperties
		if base {
			p = parent.BaseProperties
		}
		if len(p) > 0 {
			items = append(items, ra.InheritedProps{Path: parent.Path, Props: p})
		}
		info = parent
	}
	return items, info.Path, nil
}

// PropList returns the properties of a target.
func (client *Client) PropList(ctx context.Context, targetValue string, options PropertyOptions) (svn.Props, error) {
	return client.readProperties(ctx, targetValue, options, false)
}

func (client *Client) readProperties(ctx context.Context, targetValue string, options PropertyOptions, get bool) (svn.Props, error) {
	if !svnpath.IsURL(targetValue) && isWorkingRevision(options.Revision.Kind) {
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
	return bytes.Clone(value), ok, nil
}

// ResolveRevision resolves a repository revision without tracing node history.
func (client *Client) ResolveRevision(ctx context.Context, value string, rev svn.Revision) (svn.Revnum, error) {
	if err := ctx.Err(); err != nil {
		return svn.InvalidRevnum, err
	}
	if rev.Kind == svn.RevisionNumber {
		return rev.Number, nil // the target need not exist at HEAD
	}
	_, peg, err := SplitPegTarget(value)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	target, err := client.resolveTarget(ctx, value, InfoOptions{Revision: peg}) // nor if it has a peg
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
	if !force && name == props.Author && bytes.ContainsRune(value, '\n') {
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
	var revisions []svn.Revnum
	err := client.walkMergeinfoEntries(ctx, sourceValue, targetValue, revision, showMerged, start, end, false, func(entry *svn.LogEntry, _ bool) error {
		revisions = append(revisions, entry.Revision)
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(revisions)
	return revisions, nil
}

func (client *Client) walkMergeinfoEntries(ctx context.Context, sourceValue, targetValue string, revision svn.Revision, showMerged bool, start, end svn.Revnum, recursive bool, onEntry func(*svn.LogEntry, bool) error) error {
	_, sourcePeg, err := SplitPegTarget(sourceValue)
	if err != nil {
		return err
	}
	_, targetPeg, err := SplitPegTarget(targetValue)
	if err != nil {
		return err
	}
	sourceRev, targetRev := revision, revision
	if revision.Kind == svn.RevisionUnspecified {
		// svn/mergeinfo-cmd.c: the source defaults to HEAD even for a WC path.
		if sourcePeg.Kind == svn.RevisionUnspecified {
			sourcePeg.Kind = svn.RevisionHead
		}
		sourceRev, targetRev = sourcePeg, targetPeg
	}
	target, err := client.resolveTarget(ctx, targetValue, InfoOptions{Revision: targetRev})
	if err != nil {
		return err
	}
	defer target.close()
	// mergeinfo.c, get_mergeinfo: a peg at another location asks for repository mergeinfo, not local property edits.
	if info := target.workingInfo; info != nil && targetPeg.Kind != svn.RevisionUnspecified && targetPeg.Kind != svn.RevisionWorking &&
		(info.URL != target.url || info.Revision != target.revision) {
		target.workingInfo = nil
	}
	catalog, err := client.mergeinfoCatalog(ctx, target, recursive)
	if err != nil {
		return err
	}
	// mergeinfo.c:1825: without mergeinfo nothing is merged, whether the source exists or not.
	if showMerged && len(catalog) == 0 {
		return nil
	}
	source, err := client.resolveTarget(ctx, sourceValue, InfoOptions{Revision: sourceRev, PegRevision: sourcePeg})
	if err != nil {
		return err
	}
	defer source.close()
	if err := checkSameRepository(ctx, source, target); err != nil {
		return err
	}
	return selectMergeinfoEntries(ctx, source, target, catalog, showMerged, start, end, recursive, onEntry)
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

func selectMergeinfoEntries(ctx context.Context, source, target *resolvedTarget, catalog mergeinfo.Catalog, showMerged bool, start, end svn.Revnum, recursive bool, onEntry func(*svn.LogEntry, bool) error) error {
	if end.IsValid() && end > source.revision {
		return svn.NewError(svn.ErrFSNoSuchRevision, fmt.Sprintf("No such revision %d", end))
	}
	if !end.IsValid() {
		end = source.revision
	}
	ancestor := svn.Revnum(0)
	if !showMerged {
		var err error
		ancestor, err = youngestCommonLocation(ctx, source, target)
		if err != nil {
			return err
		}
	}
	start = max(start, ancestor+1, 1)
	if start > end {
		return nil
	}
	return streamCatalogEntries(ctx, source, catalog, showMerged, start, end, recursive, onEntry)
}

// streamCatalogEntries streams source log entries matching showMerged in
// youngest-to-oldest order so MergeinfoLogDepth needs only a single Log RPC.
func streamCatalogEntries(ctx context.Context, source *resolvedTarget, catalog mergeinfo.Catalog, showMerged bool, start, end svn.Revnum, recursive bool, onEntry func(*svn.LogEntry, bool) error) error {
	sourcePath, ok := svnpath.URISkipAncestor(source.repositoryRoot, source.url)
	if !ok {
		return svn.ErrRAIllegalURL
	}
	if start > source.revision {
		return nil
	}
	coverage := &mergeinfoCoverage{catalog: catalog, sourceIsRoot: sourcePath == "", recursive: recursive}
	return coverage.walk(ctx, source, start, func(entry *svn.LogEntry, merged, eligible bool) error {
		selected := showMerged && merged || !showMerged && eligible
		if !selected || entry.Revision > end {
			return nil
		}
		return onEntry(entry, merged && eligible)
	})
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
func (c *mergeinfoCoverage) walk(ctx context.Context, source *resolvedTarget, start svn.Revnum, visit func(entry *svn.LogEntry, merged, eligible bool) error) error {
	err := source.session.GetLocationSegments(ctx, source.path, source.revision, source.revision, start, func(s ra.LocationSegment) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		c.history = append(c.history, s)
		return nil
	})
	if err != nil {
		return err
	}
	return source.session.Log(ctx, ra.LogOptions{Paths: []string{source.path}, Start: source.revision, End: start, DiscoverChangedPaths: true}, func(entry *svn.LogEntry) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if entry == nil {
			return nil
		}
		merged, eligible := c.entry(entry)
		return visit(entry, merged, eligible)
	})
}

// entry reports whether a revision of the source is merged and whether it is
// eligible, in whole or in part. Both are false for unrelated revisions.
func (c *mergeinfoCoverage) entry(entry *svn.LogEntry) (bool, bool) {
	if entry == nil {
		return false, false
	}
	for len(c.history) > 0 && entry.Revision < c.history[0].RangeStart {
		c.history[0] = ra.LocationSegment{}
		c.history = c.history[1:]
	}
	if len(c.history) == 0 || entry.Revision > c.history[0].RangeEnd || c.history[0].Path == "" && !c.sourceIsRoot {
		return false, false
	}
	sourcePath := "/" + strings.Trim(c.history[0].Path, "/")
	if c.inEveryEntry(sourcePath, entry.Revision) {
		return true, false
	}
	merged, eligible := c.path(sourcePath, ".", entry.Revision)
	if len(entry.ChangedPaths) == 0 {
		return merged, eligible
	}
	return merged || c.recursive && c.recorded(sourcePath, entry.Revision), c.anyEligible(sourcePath, entry)
}

// anyEligible reports whether a changed path of the source is eligible.
func (c *mergeinfoCoverage) anyEligible(sourcePath string, entry *svn.LogEntry) bool {
	for _, change := range entry.ChangedPaths {
		rel, ok := svnpath.FspathSkipAncestor(sourcePath, change.Path)
		// mergeinfo.c:1360: a source cannot merge its own creation or deletion.
		if !ok || rel == "" && change.Action != svn.LogModified {
			continue
		}
		name := "."
		if c.recursive {
			name = path.Clean(rel)
		}
		// mergeinfo.c:1391 (issue 3791): mergeinfo never describes the addition of its own path.
		if own := c.catalog[path.Clean(rel)][change.Path]; change.Action != svn.LogModified && len(own) > 0 && own[len(own)-1].End > entry.Revision {
			continue
		}
		if _, eligible := c.path(sourcePath, name, entry.Revision); eligible {
			return true
		}
	}
	return false
}

// inEveryEntry reports whether all mergeinfo of the target contains a revision as inheritable.
// Like svn (mergeinfo.c:2049), it then counts as merged even if it changes a path without mergeinfo.
func (c *mergeinfoCoverage) inEveryEntry(sourcePath string, revision svn.Revnum) bool {
	for name, info := range c.catalog {
		if !rangesCover(info[path.Join(sourcePath, name)], revision, false) {
			return false
		}
	}
	return len(c.catalog) > 0
}

// recorded reports whether the mergeinfo of any subtree contains a revision,
// even if the revision does not change that subtree.
func (c *mergeinfoCoverage) recorded(sourcePath string, revision svn.Revnum) bool {
	for name, info := range c.catalog {
		if slices.ContainsFunc(info[path.Join(sourcePath, name)], func(r mergeinfo.Range) bool { return rangeContains(r, revision) }) {
			return true
		}
	}
	return false
}

// path reports whether a revision is merged and eligible for one path of the source, using the nearest mergeinfo.
func (c *mergeinfoCoverage) path(sourcePath, name string, revision svn.Revnum) (bool, bool) {
	parent := name
	for parent != "." {
		if _, exists := c.catalog[parent]; exists {
			break
		}
		parent = path.Dir(parent)
	}
	for _, span := range c.catalog[parent][path.Join(sourcePath, parent)] {
		if rangeContains(span, revision) {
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
	catalog := make(mergeinfo.Catalog)
	_, explicit := target.workingInfo.WorkingProperties[props.Mergeinfo]
	if explicit || working.Inherited {
		catalog["."] = working.Mergeinfo
	} else {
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
	return db.WalkInfo(ctx, root, svn.DepthInfinity, func(info *wc.Info) error {
		if info.Path == root || info.Schedule == wc.ScheduleDelete ||
			info.Presence == wc.PresenceExcluded || info.Presence == wc.PresenceServerExcluded || info.Presence == wc.PresenceNotPresent {
			return nil
		}
		raw, ok := info.WorkingProperties[props.Mergeinfo]
		if !ok {
			return nil
		}
		rel, err := filepath.Rel(root, info.Path)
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
	return client.walkMergeinfoEntries(ctx, sourceValue, targetValue, revision, showMerged, start, end, depth == svn.DepthInfinity, func(entry *svn.LogEntry, isPartial bool) error {
		entry.NonInheritable = isPartial
		return callback(entry)
	})
}
