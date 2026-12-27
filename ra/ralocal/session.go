package ralocal

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/otuschhoff/go-svn/auth"
	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/fs/fsfs"
	"github.com/otuschhoff/go-svn/internal/flightlru"
	"github.com/otuschhoff/go-svn/internal/spillbuf"
	"github.com/otuschhoff/go-svn/internal/svnutf"
	"github.com/otuschhoff/go-svn/mergeinfo"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

const (
	maxEntryRevPropCache = 4096
	fileURLScheme        = "file"
	localhostHost        = "localhost"
	windowsOS            = "windows"
	reposDBDir           = "db"
	reposFSTypeFile      = "fs-type"
	localLockClient      = "local"
)

// Session provides repository access relative to a URL within a local repository.
type Session struct {
	repository          *repos.Repository
	rootURL             string
	url                 string
	base                string
	authz               AuthzFunc
	credentials         *auth.Baton
	ownsRepository      bool
	passthroughTxnProps bool
	entryRevProps       *flightlru.Shard[svn.Revnum, svn.Props] // bounded LRU cache for client-owned file:// sessions
}

func (session *Session) validSession(ctx context.Context) error {
	if session == nil || session.repository == nil || ctx == nil {
		return svn.ErrIncorrectParams
	}
	return ctx.Err()
}

// WithPassthroughTxnProps disables automatic injection of default local-client
// svn:txn-* ephemeral properties in GetCommitEditor so server front-ends
// (e.g. svnproto) forward the remote client's exact transaction properties
// to pre-commit hooks.
func (session *Session) WithPassthroughTxnProps() *Session {
	if session == nil {
		return nil
	}
	session.passthroughTxnProps = true
	return session
}

func init() { ra.Register(fileURLScheme, open) }

// NewSession returns a session over an already opened repository. rootURL is the URL clients use for the
// repository root and sessionURL must equal rootURL or be below it. The session does not take ownership of
// repository; Close does not close it.
func NewSession(repository *repos.Repository, rootURL, sessionURL string) (*Session, error) {
	trimmedRoot := strings.TrimSuffix(rootURL, "/")
	if repository == nil || trimmedRoot == "" {
		return nil, svn.ErrIncorrectParams
	}
	session := &Session{repository: repository, rootURL: trimmedRoot}
	if err := session.reparent(sessionURL); err != nil {
		return nil, err
	}
	return session, nil
}

func newSessionWithContext(ctx context.Context, repository *repos.Repository, rootURL, sessionURL string) (*Session, error) {
	if ctx == nil {
		return nil, svn.ErrIncorrectParams
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return NewSession(repository, rootURL, sessionURL)
}

func open(ctx context.Context, parsed *url.URL, callbacks *ra.Callbacks) (ra.Session, string, error) {
	if ctx == nil || parsed == nil {
		return nil, "", svn.ErrIncorrectParams
	}
	redacted := ra.SanitizeURL(parsed.String())
	if parsed.Host != "" && (!strings.EqualFold(parsed.Hostname(), localhostHost) || parsed.Port() != "") {
		return nil, "", svn.NewError(svn.ErrRAIllegalURL, fmt.Sprintf("Local URL '%s' contains unsupported hostname", redacted))
	}
	if parsed.ForceQuery || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.RawFragment != "" {
		return nil, "", svn.NewError(svn.ErrRAIllegalURL, fmt.Sprintf("Illegal repository URL '%s'", redacted))
	}
	decodedPath, err := url.PathUnescape(parsed.EscapedPath())
	if err != nil || strings.IndexByte(decodedPath, 0) >= 0 {
		return nil, "", svn.NewError(svn.ErrRAIllegalURL, "invalid escaped file URL path")
	}
	localPath := localFilePath(decodedPath, runtime.GOOS)
	repositoryPath, base, err := findRepository(localPath)
	if errors.Is(err, svn.ErrRALocalReposNotFound) {
		return nil, "", svn.NewError(svn.ErrRALocalReposOpenFailed, fmt.Sprintf("Unable to open repository '%s'", redacted))
	}
	if err != nil {
		return nil, "", err
	}
	// Use Apache's default 16 MiB FSFS read cache (with RevProps enabled) for
	// file:// sessions so multi-file exports, checkouts, and commits reuse
	// directory, L2P index, and revprop pages.
	cacheCfg := fsfs.DefaultCacheConfig()
	cacheCfg.RevProps = true
	repository, err := repos.OpenWithOptions(ctx, repositoryPath, repos.OpenOptions{
		Cache: fsfs.NewCache(cacheCfg),
	})
	if err != nil {
		return nil, "", svn.Wrap(svn.ErrRALocalReposOpenFailed, fmt.Sprintf("Unable to open repository '%s'", redacted), err)
	}
	// libsvn_ra_local/split_url.c asserts mergeinfo for file:// clients.
	repository = repository.WithClientCapabilities([]string{string(ra.CapabilityMergeinfo)})
	rootURL := fileURL(repositoryPath)
	base = filepath.ToSlash(base)
	session, err := newSessionWithContext(ctx, repository, rootURL, rootURL+"/"+svnpath.URIEncode(base))
	if err != nil {
		_ = repository.Close()
		return nil, "", err
	}
	if callbacks != nil {
		session.credentials = &callbacks.Auth
	}
	session.ownsRepository = true
	session.entryRevProps = &flightlru.Shard[svn.Revnum, svn.Props]{}
	return session, session.URL(), nil
}

// SetUser sets the authenticated identity for subsequent writes, bypassing
// username callbacks. An empty name explicitly selects anonymous access.
func (session *Session) SetUser(name string) {
	if session == nil || session.repository == nil {
		return
	}
	session.repository = session.repository.WithUser(name)
	session.credentials = nil
}

// Ported from libsvn_ra_local/ra_plugin.c: get_username.
func (session *Session) getUsername(ctx context.Context) error {
	if session.credentials == nil {
		return nil
	}
	uuid, err := session.UUID(ctx)
	if err != nil {
		return err
	}
	creds, err := session.credentials.GetCredentials(ctx, auth.Username, uuid, "")
	if errors.Is(err, svn.ErrAuthnNoProvider) || errors.Is(err, svn.ErrAuthnProvidersExhausted) {
		session.credentials = nil
		return nil
	}
	if err != nil {
		return err
	}
	if creds == nil {
		session.credentials = nil
		return nil
	}
	session.credentials.Accepted(ctx, creds)
	session.SetUser(creds.Username)
	return nil
}

func localFilePath(decodedPath, goos string) string {
	if goos == windowsOS && len(decodedPath) >= 3 && decodedPath[0] == '/' && decodedPath[2] == ':' && (decodedPath[1] >= 'A' && decodedPath[1] <= 'Z' || decodedPath[1] >= 'a' && decodedPath[1] <= 'z') {
		decodedPath = decodedPath[1:]
	}
	return filepath.Clean(filepath.FromSlash(decodedPath))
}

func findRepository(start string) (string, string, error) {
	absolute, err := filepath.Abs(start)
	if err != nil {
		return "", "", fmt.Errorf("resolve local repository path %q: %w", start, err)
	}
	for candidate := absolute; ; candidate = filepath.Dir(candidate) {
		info, statErr := os.Stat(filepath.Join(candidate, reposDBDir, reposFSTypeFile)) //nolint:gosec // G703: file URLs select a local path whose ancestors must be probed for the repository marker.
		if statErr == nil && info.Mode().IsRegular() {
			base, err := filepath.Rel(candidate, absolute)
			if err != nil {
				return "", "", fmt.Errorf("determine path relative to repository %q: %w", candidate, err)
			}
			if base == "." {
				base = ""
			}
			return candidate, base, nil
		}
		parent := filepath.Dir(candidate)
		if parent == candidate {
			return "", "", svn.NewError(svn.ErrRALocalReposNotFound, start+" is not inside a repository")
		}
	}
}

func fileURL(localPath string) string {
	slashPath := filepath.ToSlash(localPath)
	if len(slashPath) >= 2 && slashPath[1] == ':' && !strings.HasPrefix(slashPath, "/") {
		slashPath = "/" + slashPath
	}
	return (&url.URL{Scheme: fileURLScheme, Path: slashPath}).String()
}

// URL returns the current session URL.
func (session *Session) URL() string {
	if session == nil {
		return ""
	}
	return session.url
}

// Reparent moves the session to another URL in the same repository.
func (session *Session) reparent(rawURL string) error {
	base, ok := relativeURL(session.rootURL, rawURL)
	if !ok {
		return svn.NewError(svn.ErrRAIllegalURL, fmt.Sprintf("%q", ra.RedactURL(rawURL)))
	}
	session.url = strings.TrimSuffix(rawURL, "/")
	session.base = base
	return nil
}

// Reparent updates the session URL to another path within the same repository.
func (session *Session) Reparent(ctx context.Context, rawURL string) error {
	if err := session.validSession(ctx); err != nil {
		return err
	}
	return session.reparent(rawURL)
}

// RepositoryRoot returns the client-facing URL of the repository root.
func (session *Session) RepositoryRoot(ctx context.Context) (string, error) {
	if err := session.validSession(ctx); err != nil {
		return "", err
	}
	return session.rootURL, nil
}

// UUID returns the repository identifier.
func (session *Session) UUID(ctx context.Context) (string, error) {
	if err := session.validSession(ctx); err != nil {
		return "", err
	}
	return session.repository.UUID(ctx)
}

// HasCapability reports which capabilities the local transport advertises.
func (session *Session) HasCapability(ctx context.Context, capability ra.Capability) (bool, error) {
	if session == nil || ctx == nil {
		return false, svn.ErrIncorrectParams
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	switch capability {
	case ra.CapabilityAtomicRevprops, ra.CapabilityCommitRevprops, ra.CapabilityDepth, ra.CapabilityLogRevprops, ra.CapabilityMergeinfo, ra.CapabilityPartialReplay, ra.CapabilityInheritedProps:
		return true, nil
	case ra.CapabilityEphemeralTxnprops, ra.CapabilityFileRevsReverse, ra.CapabilityList, ra.CapabilitySvndiff1, ra.CapabilitySvndiff2:
		return false, nil
	}
	return false, nil
}

// LatestRevision returns the youngest committed revision.
func (session *Session) LatestRevision(ctx context.Context) (svn.Revnum, error) {
	if err := session.validSession(ctx); err != nil {
		return svn.InvalidRevnum, err
	}
	return session.repository.Youngest(ctx)
}

// DatedRevision returns the newest revision at or before date.
func (session *Session) DatedRevision(ctx context.Context, date time.Time) (svn.Revnum, error) {
	if err := session.validSession(ctx); err != nil {
		return svn.InvalidRevnum, err
	}
	return session.repository.DatedRevision(ctx, date)
}

func (session *Session) history() *repos.Repository {
	if session.authz == nil {
		return session.repository
	}
	return session.repository.WithHistoryAuthz(session.canRead)
}

// RevProps returns the revision properties visible to this session.
func (session *Session) RevProps(ctx context.Context, revision svn.Revnum) (svn.Props, error) {
	if err := session.validSession(ctx); err != nil {
		return nil, err
	}
	resolved, err := session.repository.ResolveRevision(ctx, revision)
	if err != nil {
		return nil, err
	}
	return session.history().RevisionProps(ctx, resolved)
}

// RevProp looks up a visible revision property and reports whether it exists.
func (session *Session) RevProp(ctx context.Context, revision svn.Revnum, name string) ([]byte, bool, error) {
	props, err := session.RevProps(ctx, revision)
	if err != nil {
		return nil, false, err
	}
	value, found := props[name]
	return value, found, nil
}

// ChangeRevProp sets or deletes a revision property, checking oldValue unless dontCare is set.
func (session *Session) ChangeRevProp(ctx context.Context, revision svn.Revnum, name string, value, oldValue []byte, dontCare bool) error {
	if err := session.validSession(ctx); err != nil {
		return err
	}
	// Ported from subversion/svnserve/serve.c (1.15.0): do_change_rev_prop.
	if session.authz != nil {
		ok, err := session.authz(ctx, "", true, false)
		if err != nil {
			return err
		}
		if !ok {
			return svn.ErrRANotAuthorized
		}
	}
	resolved, err := session.repository.ResolveRevision(ctx, revision)
	if err != nil {
		return err
	}
	if userErr := session.getUsername(ctx); userErr != nil {
		return userErr
	}
	err = session.history().ChangeRevisionProp(ctx, resolved, name, value, oldValue, dontCare)
	if err == nil && session.entryRevProps != nil {
		session.entryRevProps.Remove(resolved)
	}
	return err
}

// CheckPath returns the node kind at name, or svn.NodeNone if it is absent.
//
// Ported from subversion/svnserve/serve.c (1.15.0): check_path.
func (session *Session) CheckPath(ctx context.Context, name string, revision svn.Revnum) (svn.NodeKind, error) {
	if err := session.validSession(ctx); err != nil {
		return svn.NodeUnknown, err
	}
	fullPath, err := session.joinPath(name)
	if err != nil {
		return svn.NodeUnknown, err
	}
	root, _, err := session.readRoot(ctx, fullPath, revision)
	if err != nil {
		return svn.NodeUnknown, err
	}
	return root.CheckPath(ctx, fullPath)
}

// Stat returns all directory entry fields except the name, or nil for an absent path.
//
// Ported from subversion/svnserve/serve.c (1.15.0): stat_cmd.
// Ported from subversion/libsvn_repos/list.c (1.15.0): svn_repos_stat, fill_dirent.
func (session *Session) Stat(ctx context.Context, name string, revision svn.Revnum) (*svn.Dirent, error) {
	if err := session.validSession(ctx); err != nil {
		return nil, err
	}
	fullPath, err := session.joinPath(name)
	if err != nil {
		return nil, err
	}
	root, _, err := session.readRoot(ctx, fullPath, revision)
	if err != nil {
		return nil, err
	}
	entry, err := session.repository.Dirent(ctx, root, fullPath, svn.DirentAll)
	if entry != nil {
		entry.Path = "" // stat_cmd sends no name.
		if entry.Kind == svn.NodeDir {
			entry.Size = -1
		}
	}
	return entry, err
}

// GetFile writes file contents to a non-nil destination and optionally returns entry properties.
//
// Ported from subversion/libsvn_ra_local/ra_plugin.c (1.15.0): get_file.
func (session *Session) GetFile(ctx context.Context, name string, revision svn.Revnum, destination io.Writer, wantProps bool) (svn.Revnum, svn.Props, error) {
	if err := session.validSession(ctx); err != nil {
		return svn.InvalidRevnum, nil, err
	}
	fullPath, err := session.joinPath(name)
	if err != nil {
		return svn.InvalidRevnum, nil, err
	}
	root, resolved, err := session.readRoot(ctx, fullPath, revision)
	if err != nil {
		return svn.InvalidRevnum, nil, err
	}
	kind, err := root.CheckPath(ctx, fullPath)
	if err != nil {
		return svn.InvalidRevnum, nil, err
	}
	if kind == svn.NodeNone {
		return svn.InvalidRevnum, nil, svn.NewError(svn.ErrFSNotFound, fmt.Sprintf("'/%s' path not found", fullPath))
	}
	if kind != svn.NodeFile {
		return svn.InvalidRevnum, nil, svn.NewError(svn.ErrFSNotFile, fmt.Sprintf("'%s' is not a file", "/"+fullPath))
	}
	if destination != nil {
		if writeErr := root.FileContents(ctx, fullPath, destination); writeErr != nil {
			return svn.InvalidRevnum, nil, writeErr
		}
	}
	var props svn.Props
	if wantProps {
		props, err = session.entryProps(ctx, root, fullPath)
	}
	return resolved, props, err
}

// GetDir lists readable children and returns the directory's entry properties.
//
// Ported from subversion/svnserve/serve.c (1.15.0): get_dir.
func (session *Session) GetDir(ctx context.Context, name string, revision svn.Revnum, fields svn.DirentFields) ([]svn.Dirent, svn.Revnum, svn.Props, error) {
	if err := session.validSession(ctx); err != nil {
		return nil, svn.InvalidRevnum, nil, err
	}
	fullPath, err := session.joinPath(name)
	if err != nil {
		return nil, svn.InvalidRevnum, nil, err
	}
	root, resolved, err := session.readRoot(ctx, fullPath, revision)
	if err != nil {
		return nil, svn.InvalidRevnum, nil, err
	}
	children, err := root.DirEntries(ctx, fullPath)
	if errors.Is(err, svn.ErrFSNotDirectory) {
		err = session.notDirectory(ctx, root, fullPath, resolved)
	}
	if err != nil {
		return nil, svn.InvalidRevnum, nil, err
	}
	entries := make([]svn.Dirent, 0, len(children))
	for _, child := range children {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, svn.InvalidRevnum, nil, ctxErr
		}
		childPath := path.Join(fullPath, child.Name)
		if !session.lookupRead(ctx, childPath) {
			continue
		}
		entry, entryErr := session.repository.Dirent(ctx, root, childPath, fields)
		if entryErr != nil {
			return nil, svn.InvalidRevnum, nil, entryErr
		}
		if entry == nil {
			continue
		}
		entry.Path = child.Name
		entries = append(entries, *entry)
	}
	props, err := session.entryProps(ctx, root, fullPath)
	return entries, resolved, props, err
}

// List visits matching readable paths in depth-first order, starting at name.
//
// Ported from subversion/svnserve/serve.c (1.15.0): list.
// Ported from subversion/libsvn_ra_local/ra_plugin.c (1.15.0): svn_ra_local__list.
// Ported from subversion/libsvn_repos/list.c (1.15.0): svn_repos_list, do_list.
func (session *Session) List(ctx context.Context, name string, revision svn.Revnum, patterns []string, depth svn.Depth, fields svn.DirentFields, handler func(string, *svn.Dirent) error) error {
	if err := session.validSession(ctx); err != nil {
		return err
	}
	start, err := session.joinPath(name)
	if err != nil {
		return err
	}
	root, _, err := session.readRoot(ctx, start, revision)
	if err != nil {
		return err
	}
	if depth < svn.DepthEmpty {
		return svn.ErrReposBadArgs
	}
	allowed, err := session.canRead(ctx, "/"+start)
	if err != nil || !allowed {
		return err
	}
	kind, err := root.CheckPath(ctx, start)
	if err != nil {
		return err
	}
	if kind == svn.NodeNone {
		return svn.NewError(svn.ErrFSNotFound, fmt.Sprintf("Path '/%s' not found", start))
	}
	if patterns != nil && len(patterns) == 0 {
		return nil
	}
	walker := listWalker{session: session, root: root, start: start, patterns: patterns, fields: fields, handler: handler}
	return walker.walk(ctx, start, kind, depth)
}

type listWalker struct {
	session  *Session
	root     fs.Root
	start    string
	patterns []string
	fields   svn.DirentFields
	handler  func(string, *svn.Dirent) error
}

func (w *listWalker) walk(ctx context.Context, fullPath string, kind svn.NodeKind, depth svn.Depth) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	name := "/" + fullPath
	match := svnutf.Matches(w.patterns, name)
	if !match && kind == svn.NodeFile {
		return nil
	}
	if fullPath != w.start {
		allowed, err := w.session.canRead(ctx, name)
		if err != nil || !allowed {
			return err
		}
	}
	if match {
		if err := w.report(ctx, fullPath, name, kind); err != nil {
			return err
		}
	}
	if kind != svn.NodeDir || depth == svn.DepthEmpty {
		return nil
	}
	return w.walkChildren(ctx, fullPath, depth)
}

// Ported from subversion/libsvn_repos/list.c (1.15.0): report_dirent, fill_dirent.
func (w *listWalker) report(ctx context.Context, fullPath, name string, kind svn.NodeKind) error {
	if w.handler == nil {
		return nil
	}
	if w.fields&^svn.DirentKind == 0 {
		return w.handler(name, &svn.Dirent{Path: name, Kind: kind})
	}
	entry, err := w.session.repository.Dirent(ctx, w.root, fullPath, svn.DirentAll)
	if err != nil || entry == nil {
		return err
	}
	if kind == svn.NodeDir {
		entry.Size = -1
	}
	entry.Path = name
	return w.handler(name, entry)
}

func (w *listWalker) walkChildren(ctx context.Context, fullPath string, depth svn.Depth) error {
	children, err := w.root.DirEntries(ctx, fullPath)
	if err != nil {
		return err
	}
	childDepth := svn.DepthEmpty
	if depth == svn.DepthInfinity {
		childDepth = depth
	}
	for _, child := range children {
		if depth == svn.DepthFiles && child.Kind == svn.NodeDir {
			continue
		}
		if err := w.walk(ctx, path.Join(fullPath, child.Name), child.Kind, childDepth); err != nil {
			return err
		}
	}
	return nil
}

// Log sends revision history for session-relative paths to handler.
func (session *Session) Log(ctx context.Context, options ra.LogOptions, handler func(*svn.LogEntry) error) error {
	if err := session.validSession(ctx); err != nil {
		return err
	}
	joinedPaths, err := session.joinPaths(options.Paths)
	if err != nil {
		return err
	}
	options.Paths = joinedPaths
	return session.history().Log(ctx, options, handler)
}

// GetLocations follows a node at the peg revision to its paths in other revisions.
func (session *Session) GetLocations(ctx context.Context, name string, peg svn.Revnum, revisions []svn.Revnum) (map[svn.Revnum]string, error) {
	if err := session.validSession(ctx); err != nil {
		return nil, err
	}
	fullPath, err := session.joinPath(name)
	if err != nil {
		return nil, err
	}
	return session.history().GetLocations(ctx, fullPath, peg, revisions)
}

// GetLocationSegments reports successive ranges of revisions in which a node had the same path.
func (session *Session) GetLocationSegments(ctx context.Context, name string, peg, start, end svn.Revnum, handler func(ra.LocationSegment) error) error {
	if err := session.validSession(ctx); err != nil {
		return err
	}
	fullPath, err := session.joinPath(name)
	if err != nil {
		return err
	}
	latest, err := session.LatestRevision(ctx)
	if err != nil {
		return err
	}
	start = resolve(start, resolve(peg, latest))
	end = resolve(end, 0)
	return session.history().GetLocationSegments(ctx, fullPath, resolve(peg, latest), start, end, handler)
}

// GetFileRevs sends changes to a file in the requested revision order, optionally including merges.
//
// Ported from subversion/libsvn_repos/rev_hunt.c (1.15.0): svn_repos_get_file_revs2.
func (session *Session) GetFileRevs(ctx context.Context, name string, start, end svn.Revnum, includeMerged bool, handler ra.FileRevHandler) error {
	if err := session.validSession(ctx); err != nil {
		return err
	}
	fullPath, err := session.joinPath(name)
	if err != nil {
		return err
	}
	latest, err := session.LatestRevision(ctx)
	if err != nil {
		return err
	}
	start, end = resolve(start, latest), resolve(end, latest)
	if includeMerged && start > end {
		return svn.ErrUnsupportedFeature
	}
	points, err := session.interestingFileRevisions(ctx, fullPath, start, end, false)
	if err != nil {
		return err
	}
	// svn_repos_get_file_revs2 asserts a nonempty forward mainline.
	if start <= end && len(points) == 0 && session.authz != nil {
		return svn.ErrAssertionFail
	}
	if includeMerged {
		points, err = session.addMergedFileRevisions(ctx, points, start)
		if err != nil {
			return err
		}
	}
	return session.sendFileRevisions(ctx, points, includeMerged, handler)
}

type fileRevisionPoint struct {
	path     string
	revision svn.Revnum
	merged   bool
}

// Ported from subversion/libsvn_repos/rev_hunt.c (1.15.0): find_interesting_revisions.
func (session *Session) interestingFileRevisions(ctx context.Context, nodePath string, start, end svn.Revnum, merged bool) ([]fileRevisionPoint, error) {
	high, low := max(start, end), min(start, end)
	root, _, err := session.repository.Root(ctx, high)
	if err != nil {
		return nil, err
	}
	kind, err := root.CheckPath(ctx, nodePath)
	if err != nil {
		return nil, err
	}
	if kind != svn.NodeFile {
		if merged {
			return nil, nil
		}
		return nil, svn.NewError(svn.ErrFSNotFile, fmt.Sprintf("'/%s' is not a file in revision %d", nodePath, high))
	}
	history, err := root.NodeHistory(ctx, nodePath, true)
	if err != nil {
		return nil, err
	}
	points := make([]fileRevisionPoint, 0, len(history))
	for _, item := range history {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		ok, err := session.canRead(ctx, "/"+svnpath.RelpathCanonicalize(item.Path))
		if err != nil {
			return nil, err
		}
		if !ok {
			break
		}
		points = append(points, fileRevisionPoint{path: item.Path, revision: item.Revision, merged: merged})
		if item.Revision <= low {
			break
		}
	}
	if start <= end && !merged {
		slices.Reverse(points)
	}
	return points, nil
}

// Ported from subversion/libsvn_repos/rev_hunt.c (1.15.0): find_merged_revisions.
func (session *Session) addMergedFileRevisions(ctx context.Context, mainline []fileRevisionPoint, start svn.Revnum) ([]fileRevisionPoint, error) {
	// Walk newest first: encountering a known path-revision ends that history.
	result := mainline
	slices.Reverse(result)
	seen := make(map[fs.HistoryEntry]struct{}, len(result))
	for _, point := range result {
		seen[fs.HistoryEntry{Path: point.path, Revision: point.revision}] = struct{}{}
	}
	for offset := 0; offset < len(result); offset++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		point := result[offset]
		changes, err := session.repository.MergeinfoChanges(ctx, point.revision, []string{point.path})
		if err != nil {
			return nil, err
		}
		for _, source := range slices.Sorted(maps.Keys(changes)) {
			result, err = session.appendMergedRanges(ctx, result, seen, source, changes[source], start)
			if err != nil {
				return nil, err
			}
		}
	}
	slices.SortStableFunc(result, compareFileRevisions)
	return result, nil
}

// Deliver mainline revisions before merged revisions at the same revision number.
func compareFileRevisions(first, second fileRevisionPoint) int {
	if order := cmp.Compare(first.revision, second.revision); order != 0 {
		return order
	}
	if first.merged == second.merged {
		return 0
	}
	if first.merged {
		return 1
	}
	return -1
}

func (session *Session) appendMergedRanges(ctx context.Context, result []fileRevisionPoint, seen map[fs.HistoryEntry]struct{}, source string, ranges mergeinfo.Rangelist, start svn.Revnum) ([]fileRevisionPoint, error) {
	for _, item := range ranges {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if item.End < start {
			continue
		}
		merged, err := session.interestingFileRevisions(ctx, source, item.Start, item.End, true)
		if err != nil {
			return nil, err
		}
		for _, candidate := range merged {
			key := fs.HistoryEntry{Path: candidate.path, Revision: candidate.revision}
			if _, ok := seen[key]; ok {
				break
			}
			seen[key] = struct{}{}
			result = append(result, candidate)
		}
	}
	return result, nil
}

type fileRevisionBase struct {
	path     string
	checksum *svn.Checksum
	props    svn.Props
	buf      *spillbuf.Buffer
}

func (session *Session) sendFileRevisions(ctx context.Context, points []fileRevisionPoint, includeMerged bool, handler ra.FileRevHandler) error {
	base := fileRevisionBase{props: make(svn.Props)}
	defer func() {
		if base.buf != nil {
			_ = base.buf.Close()
		}
	}()
	for _, point := range points {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := session.sendFileRevision(ctx, point, &base, includeMerged, handler); err != nil {
			return err
		}
	}
	return nil
}

// Ported from subversion/libsvn_repos/rev_hunt.c (1.15.0): send_path_revision.
func (session *Session) sendFileRevision(ctx context.Context, point fileRevisionPoint, base *fileRevisionBase, includeMerged bool, handler ra.FileRevHandler) error {
	root, _, err := session.repository.Root(ctx, point.revision)
	if err != nil {
		return err
	}
	checksum, err := root.FileChecksum(ctx, point.path, svn.ChecksumMD5)
	if err != nil {
		return err
	}
	props, err := root.NodeProps(ctx, point.path)
	if err != nil {
		return err
	}
	textChanged := base.checksum == nil || checksum == nil || !base.checksum.Equal(*checksum) || includeMerged && base.path != point.path
	var currentBuf *spillbuf.Buffer
	var deltaReader delta.WindowReader
	if textChanged {
		currentBuf, deltaReader, err = fileRevisionDelta(ctx, root, point.path, base.buf)
		if err != nil {
			return err
		}
	}
	revprops, err := session.repository.RevisionProps(ctx, point.revision)
	if err == nil && handler != nil {
		err = handler(ctx, ra.FileRevision{Path: point.path, Revision: point.revision, RevProps: revprops, PropDiffs: propertyDiff(base.props, props), Merged: point.merged, Delta: deltaReader})
	}
	if err != nil {
		if currentBuf != nil {
			_ = currentBuf.Close()
		}
		return err
	}
	if textChanged {
		if base.buf != nil {
			_ = base.buf.Close()
		}
		base.buf = currentBuf
		if checksum != nil {
			base.checksum = new(*checksum)
		} else {
			base.checksum = nil
		}
	}
	base.path = point.path
	base.props = props
	return nil
}

// fileRevisionDelta stages each revision in pooled memory (spilling to disk
// only above spillbuf.MaxInMemoryBytes) so blame/GetFileRevs avoids per-rev
// temp files for typical source files.
func fileRevisionDelta(ctx context.Context, root fs.Root, name string, previous *spillbuf.Buffer) (*spillbuf.Buffer, delta.WindowReader, error) {
	current := spillbuf.New("go-svn-file-rev-*")
	if err := root.FileContents(ctx, name, current); err != nil {
		_ = current.Close()
		return nil, nil, err
	}
	var source io.Reader
	if previous != nil {
		var err error
		if source, err = previous.Reader(); err != nil {
			_ = current.Close()
			return nil, nil, fmt.Errorf("rewind delta source for %q: %w", name, err)
		}
	}
	target, err := current.Reader()
	if err != nil {
		_ = current.Close()
		return nil, nil, fmt.Errorf("rewind delta target for %q: %w", name, err)
	}
	return current, delta.NewTxDeltaStream(source, target), nil
}

func propertyDiff(previous, current svn.Props) svn.Props {
	result := make(svn.Props)
	for name, value := range current {
		if prev, existed := previous[name]; !existed || !bytes.Equal(prev, value) {
			// Preserve non-nil []byte{} so empty values are not encoded as deletions.
			if len(value) == 0 {
				result[name] = []byte{}
			} else {
				result[name] = bytes.Clone(value)
			}
		}
	}
	for name := range previous {
		if _, found := current[name]; !found {
			result[name] = nil
		}
	}
	return result
}

// GetDeletedRev finds the revision in which the node at peg was deleted or replaced.
//
// Ported from subversion/svnserve/serve.c (1.15.0): get_deleted_rev.
func (session *Session) GetDeletedRev(ctx context.Context, name string, peg, end svn.Revnum) (svn.Revnum, error) {
	if err := session.validSession(ctx); err != nil {
		return svn.InvalidRevnum, err
	}
	fullPath, err := session.joinPath(name)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	return session.repository.GetDeletedRev(ctx, fullPath, peg, end)
}

const (
	txnClientCompatVersionProp = "svn:txn-client-compat-version"
	txnClientCompatVersion     = "1.15.0"
	txnUserAgentProp           = "svn:txn-user-agent"
	txnUserAgent               = "SVN/1.15.0 (go-svn)"
	defaultTxnPropCount        = 2
)

func (session *Session) prepareCommitLockTokens(ctx context.Context, lockTokens map[string]string) (map[string]string, error) {
	tokens := make(map[string]string, len(lockTokens))
	for name, token := range lockTokens {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		joined, err := session.joinPath(name)
		if err != nil {
			return nil, err
		}
		tokens["/"+joined] = token
	}
	if err := session.requireWrite(ctx, len(lockTokens) > 0); err != nil {
		return nil, err
	}
	for target := range tokens {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !session.lookupWrite(ctx, target) {
			return nil, svn.ErrRANotAuthorized
		}
	}
	return tokens, nil
}

// GetCommitEditor starts a commit rooted at the session URL.
func (session *Session) GetCommitEditor(ctx context.Context, properties svn.Props, lockTokens map[string]string, keepLocks bool, callback func(*ra.CommitInfo) error) (delta.Editor, error) {
	if err := session.validSession(ctx); err != nil {
		return nil, err
	}
	tokens, err := session.prepareCommitLockTokens(ctx, lockTokens)
	if err != nil {
		return nil, err
	}
	props := make(svn.Props, len(properties)+defaultTxnPropCount)
	maps.Copy(props, properties)
	if !session.passthroughTxnProps {
		if _, ok := props[txnClientCompatVersionProp]; !ok {
			props[txnClientCompatVersionProp] = []byte(txnClientCompatVersion)
		}
		if _, ok := props[txnUserAgentProp]; !ok {
			props[txnUserAgentProp] = []byte(txnUserAgent)
		}
	}
	if !keepLocks && len(tokens) > 0 {
		// ra_plugin.c: deltify_etc releases even unchanged paths, after publication.
		repo, base, targets, done := session.repository, session.base, maps.Clone(lockTokens), callback
		callback = func(info *ra.CommitInfo) error {
			var err error
			if done != nil {
				err = done(info)
			}
			_ = repo.UnlockMany(context.WithoutCancel(ctx), base, targets, false, nil)
			return err
		}
	}
	return session.repository.GetCommitEditor(ctx, repos.CommitOptions{
		BasePath: session.base, RepositoryURL: session.rootURL, Properties: props,
		LockTokens: tokens, KeepLocks: true, Callback: callback, Authz: session.authz,
	})
}

// Lock requests locks on session-relative paths and reports each result to callback.
func (session *Session) Lock(ctx context.Context, pathRevisions map[string]svn.Revnum, comment string, steal bool, callback ra.LockCallback) error {
	return changeLocks(ctx, session, pathRevisions, true, callback, func(targets map[string]svn.Revnum, report ra.LockCallback) error {
		return session.repository.LockMany(ctx, session.base, targets, localLockClient, comment, steal, report)
	})
}

// Unlock releases locks on session-relative paths and reports each result to callback.
func (session *Session) Unlock(ctx context.Context, pathTokens map[string]string, breakLock bool, callback ra.LockCallback) error {
	return changeLocks(ctx, session, pathTokens, !breakLock, callback, func(targets map[string]string, report ra.LockCallback) error {
		return session.repository.UnlockMany(ctx, session.base, targets, breakLock, report)
	})
}

// Close closes the repository only if the session opened it.
func (session *Session) Close() error {
	if session == nil || !session.ownsRepository || session.repository == nil {
		return nil
	}
	return session.repository.Close()
}

// joinPath resolves a session-relative path under session.base while rejecting
// NUL bytes and ".." parent segments so callers cannot escape session.base.
// Canonical relative paths avoid intermediate allocations.
func (session *Session) joinPath(name string) (string, error) {
	if name == "" {
		return session.base, nil
	}
	canonical, ok := inspectRelpath(name)
	if !ok {
		return "", svn.ErrFSPathSyntax
	}
	cleaned := name
	if !canonical {
		cleaned = svnpath.RelpathCanonicalize(name)
		if cleaned == "" {
			return session.base, nil
		}
	}
	if session.base == "" {
		return cleaned, nil
	}
	return session.base + "/" + cleaned, nil
}

func (session *Session) joinPaths(values []string) ([]string, error) {
	if values == nil {
		return nil, nil
	}
	result := make([]string, len(values))
	for index, value := range values {
		joined, err := session.joinPath(value)
		if err != nil {
			return nil, err
		}
		result[index] = joined
	}
	return result, nil
}

// inspectRelpath scans value in a single zero-allocation pass, returning ok=false
// if value contains NUL bytes or any ".." parent segment, and canonical=true
// when value has no leading/trailing "/", empty "//" segments, or "." segments.
func inspectRelpath(value string) (bool, bool) {
	if value == "" {
		return true, true
	}
	canonical := true
	segStart := 0
	for i := 0; i <= len(value); i++ {
		if i < len(value) && value[i] == 0 {
			return false, false
		}
		if i == len(value) || value[i] == '/' {
			seg := value[segStart:i]
			if seg == ".." {
				return false, false
			}
			if seg == "" || seg == "." {
				canonical = false
			}
			segStart = i + 1
		}
	}
	return canonical, true
}

func resolve(value, fallback svn.Revnum) svn.Revnum {
	if value.IsValid() {
		return value
	}
	return fallback
}

func relativeURL(root, raw string) (string, bool) {
	if strings.ContainsAny(raw, "?#") {
		return "", false
	}
	rel, ok := svnpath.URISkipAncestor(root, raw)
	if !ok {
		return "", false
	}
	// Reject NUL, parent "..", ".", and empty segments without allocating.
	canonical, valid := inspectRelpath(rel)
	if !valid || !canonical {
		return "", false
	}
	return rel, true
}

var _ ra.Session = (*Session)(nil)
