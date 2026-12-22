package ralocal

import (
	"bytes"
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
	"sort"
	"strings"
	"time"

	"github.com/otuschhoff/go-svn/auth"
	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/internal/svnutf"
	"github.com/otuschhoff/go-svn/mergeinfo"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

// Session provides repository access relative to a URL within a local repository.
type Session struct {
	repository     *repos.Repository
	rootURL        string
	url            string
	base           string
	authz          AuthzFunc
	credentials    *auth.Baton
	ownsRepository bool
}

func init() { ra.Register("file", open) }

// NewSession returns a session over an already opened repository. rootURL is the URL clients use for the
// repository root and sessionURL must equal rootURL or be below it. The session does not take ownership of
// repository; Close does not close it.
func NewSession(repository *repos.Repository, rootURL, sessionURL string) (*Session, error) {
	return newSessionWithContext(context.Background(), repository, rootURL, sessionURL)
}

func newSessionWithContext(ctx context.Context, repository *repos.Repository, rootURL, sessionURL string) (*Session, error) {
	if repository == nil {
		return nil, svn.ErrIncorrectParams
	}
	session := &Session{repository: repository, rootURL: strings.TrimSuffix(rootURL, "/")}
	if err := session.Reparent(ctx, sessionURL); err != nil {
		return nil, err
	}
	return session, nil
}

func open(ctx context.Context, parsed *url.URL, callbacks *ra.Callbacks) (ra.Session, string, error) {
	if parsed.Host != "" && (!strings.EqualFold(parsed.Hostname(), "localhost") || parsed.Port() != "") {
		return nil, "", fmt.Errorf("%w: file URL host %q", svn.ErrRAIllegalURL, parsed.Host)
	}
	decodedPath, err := url.PathUnescape(parsed.EscapedPath())
	if err != nil {
		return nil, "", fmt.Errorf("%w: invalid escaped file URL path", svn.ErrRAIllegalURL)
	}
	localPath := localFilePath(decodedPath, runtime.GOOS)
	repositoryPath, base, err := findRepository(localPath)
	if err != nil {
		return nil, "", err
	}
	repository, err := repos.Open(ctx, repositoryPath)
	if err != nil {
		return nil, "", errctx.Wrap("open local repository", err)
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
	// Historically file sessions expose the decoded child path in their URL.
	if base != "" && !strings.ContainsAny(base, "#?") {
		session.url = rootURL + "/" + base
	}
	return session, session.URL(), nil
}

// SetUser sets the authenticated identity for subsequent writes, bypassing
// username callbacks. An empty name explicitly selects anonymous access.
func (session *Session) SetUser(name string) {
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
		return err //nolint:wrapcheck // Propagate the username provider's own failure to its caller.
	}
	session.credentials.Accepted(ctx, creds)
	session.SetUser(creds.Username)
	return nil
}

func localFilePath(decodedPath, goos string) string {
	if goos == "windows" && len(decodedPath) >= 3 && decodedPath[0] == '/' && decodedPath[2] == ':' && (decodedPath[1] >= 'A' && decodedPath[1] <= 'Z' || decodedPath[1] >= 'a' && decodedPath[1] <= 'z') {
		decodedPath = decodedPath[1:]
	}
	return filepath.Clean(filepath.FromSlash(decodedPath))
}

func findRepository(start string) (string, string, error) {
	absolute, err := filepath.Abs(start)
	if err != nil {
		return "", "", errctx.Wrap("resolve local repository path", err)
	}
	for candidate := absolute; ; candidate = filepath.Dir(candidate) {
		if info, statErr := os.Stat(filepath.Join(candidate, "db", "fs-type")); statErr == nil && !info.IsDir() { //nolint:gosec // G703: file URLs intentionally select a local path; probe its ancestors for the fixed repository marker.
			base, err := filepath.Rel(candidate, absolute)
			if err != nil {
				return "", "", errctx.Wrap("determine repository-relative path", err)
			}
			if base == "." {
				base = ""
			}
			return candidate, base, nil
		}
		parent := filepath.Dir(candidate)
		if parent == candidate {
			return "", "", fmt.Errorf("%w: %s is not inside a repository", svn.ErrRALocalReposNotFound, start)
		}
	}
}

func fileURL(localPath string) string {
	path := filepath.ToSlash(localPath)
	if len(path) >= 2 && path[1] == ':' && !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return (&url.URL{Scheme: "file", Path: path}).String()
}

// URL returns the current session URL.
func (session *Session) URL() string { return session.url }

// Reparent moves the session to another URL in the same repository.
func (session *Session) Reparent(ctx context.Context, rawURL string) error {
	if err := ctx.Err(); err != nil {
		return errctx.Wrap("reparent local session", err)
	}
	base, ok := relativeURL(session.rootURL, rawURL)
	if !ok {
		return fmt.Errorf("%w: %q", svn.ErrRAIllegalURL, rawURL)
	}
	session.url = strings.TrimSuffix(rawURL, "/")
	session.base = base
	return nil
}

// RepositoryRoot returns the client-facing URL of the repository root.
func (session *Session) RepositoryRoot(context.Context) (string, error) { return session.rootURL, nil }

// UUID returns the repository identifier.
func (session *Session) UUID(ctx context.Context) (string, error) {
	uuid, err := session.repository.UUID(ctx)
	return uuid, errctx.Wrap("read repository UUID", err)
}

// HasCapability reports which capabilities the local transport advertises.
func (*Session) HasCapability(_ context.Context, capability ra.Capability) (bool, error) {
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
	revision, err := session.repository.Youngest(ctx)
	return revision, errctx.Wrap("read youngest revision", err)
}

// DatedRevision returns the newest revision at or before date.
func (session *Session) DatedRevision(ctx context.Context, date time.Time) (svn.Revnum, error) {
	revision, err := session.repository.DatedRevision(ctx, date)
	return revision, errctx.Wrap("find revision by date", err)
}

func (session *Session) history() *repos.Repository {
	if session.authz == nil {
		return session.repository
	}
	return session.repository.WithHistoryAuthz(session.canRead)
}

// RevProps returns the revision properties visible to this session.
func (session *Session) RevProps(ctx context.Context, revision svn.Revnum) (svn.Props, error) {
	resolved, err := session.repository.ResolveRevision(ctx, revision)
	if err != nil {
		return nil, errctx.Wrap("resolve revision for property lookup", err)
	}
	return session.history().RevisionProps(ctx, resolved) //nolint:wrapcheck // Revision visibility checks can return the authorization callback error.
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
		return errctx.Wrap("resolve revision for property change", err)
	}
	if err := session.getUsername(ctx); err != nil {
		return err
	}
	return session.history().ChangeRevisionProp(ctx, resolved, name, value, oldValue, dontCare) //nolint:wrapcheck // Revprop write checks propagate the authorization callback error.
}

// CheckPath returns the node kind at name, or svn.NodeNone if it is absent.
//
// Ported from subversion/svnserve/serve.c (1.15.0): check_path.
func (session *Session) CheckPath(ctx context.Context, name string, revision svn.Revnum) (svn.NodeKind, error) {
	fullPath := session.join(name)
	root, _, err := session.readRoot(ctx, fullPath, revision)
	if err != nil {
		return svn.NodeUnknown, err
	}
	kind, err := root.CheckPath(ctx, fullPath)
	return kind, errctx.Wrap("check repository path", err)
}

// Stat returns all directory entry fields except the name, or nil for an absent path.
//
// Ported from subversion/svnserve/serve.c (1.15.0): stat_cmd.
// Ported from subversion/libsvn_repos/list.c (1.15.0): svn_repos_stat, fill_dirent.
func (session *Session) Stat(ctx context.Context, name string, revision svn.Revnum) (*svn.Dirent, error) {
	fullPath := session.join(name)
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
	return entry, errctx.Wrap("stat repository path", err)
}

// GetFile writes file contents to a non-nil destination and optionally returns entry properties.
//
// Ported from subversion/libsvn_ra_local/ra_plugin.c (1.15.0): get_file.
func (session *Session) GetFile(ctx context.Context, name string, revision svn.Revnum, destination io.Writer, wantProps bool) (svn.Revnum, svn.Props, error) {
	fullPath := session.join(name)
	root, resolved, err := session.readRoot(ctx, fullPath, revision)
	if err != nil {
		return svn.InvalidRevnum, nil, err
	}
	kind, err := root.CheckPath(ctx, fullPath)
	if err != nil {
		return svn.InvalidRevnum, nil, errctx.Wrap("check file target", err)
	}
	if kind == svn.NodeNone {
		return svn.InvalidRevnum, nil, &svn.Error{Code: svn.ErrFSNotFound, Message: fmt.Sprintf("File not found: revision %d, path '/%s'", resolved, fullPath)}
	}
	if kind != svn.NodeFile {
		return svn.InvalidRevnum, nil, &svn.Error{Code: svn.ErrFSNotFile, Message: fmt.Sprintf("'%s' is not a file", "/"+fullPath)}
	}
	if destination != nil {
		if writeErr := root.FileContents(ctx, fullPath, destination); writeErr != nil {
			return svn.InvalidRevnum, nil, writeErr //nolint:wrapcheck // Return destination writer failures verbatim to the caller.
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
	fullPath := session.join(name)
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
		childPath := path.Join(fullPath, child.Name)
		if !session.lookupRead(ctx, childPath) {
			continue
		}
		entry, entryErr := session.repository.Dirent(ctx, root, childPath, fields)
		if entryErr != nil {
			return nil, svn.InvalidRevnum, nil, errctx.Wrap("read directory entry", entryErr)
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
	start := session.join(name)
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
		return errctx.Wrap("check list target", err)
	}
	if kind == svn.NodeNone {
		return &svn.Error{Code: svn.ErrFSNotFound, Message: name}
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
		return errctx.Wrap("list repository paths", err)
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
	if w.fields&^svn.DirentKind == 0 {
		return w.handler(name, &svn.Dirent{Path: name, Kind: kind})
	}
	entry, err := w.session.repository.Dirent(ctx, w.root, fullPath, svn.DirentAll)
	if err != nil {
		return errctx.Wrap("read list entry", err)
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
		return errctx.Wrap("list directory children", err)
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
	options.Paths = session.paths(options.Paths)
	return session.history().Log(ctx, options, handler) //nolint:wrapcheck // The log receiver can stop traversal with its own sentinel.
}

// GetLocations follows a node at the peg revision to its paths in other revisions.
func (session *Session) GetLocations(ctx context.Context, name string, peg svn.Revnum, revisions []svn.Revnum) (map[svn.Revnum]string, error) {
	return session.history().GetLocations(ctx, session.join(name), peg, revisions) //nolint:wrapcheck // Return errors from the history authorization callback unchanged.
}

// GetLocationSegments reports successive ranges of revisions in which a node had the same path.
func (session *Session) GetLocationSegments(ctx context.Context, name string, peg, start, end svn.Revnum, handler func(ra.LocationSegment) error) error {
	latest, err := session.LatestRevision(ctx)
	if err != nil {
		return err
	}
	start = resolve(start, resolve(peg, latest))
	end = resolve(end, 0)
	return session.history().GetLocationSegments(ctx, session.join(name), resolve(peg, latest), start, end, handler) //nolint:wrapcheck // The segment receiver can stop traversal with its own sentinel.
}

// GetFileRevs sends changes to a file in the requested revision order, optionally including merges.
//
// Ported from subversion/libsvn_repos/rev_hunt.c (1.15.0): svn_repos_get_file_revs2.
func (session *Session) GetFileRevs(ctx context.Context, name string, start, end svn.Revnum, includeMerged bool, handler ra.FileRevHandler) error {
	latest, err := session.LatestRevision(ctx)
	if err != nil {
		return err
	}
	start, end = resolve(start, latest), resolve(end, latest)
	if includeMerged && start > end {
		return fmt.Errorf("%w: reverse merged file revisions", svn.ErrUnsupportedFeature)
	}
	points, err := session.interestingFileRevisions(ctx, session.join(name), start, end, false)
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
		return nil, errctx.Wrap("open file history root", err)
	}
	kind, err := root.CheckPath(ctx, nodePath)
	if err != nil {
		return nil, errctx.Wrap("check file history target", err)
	}
	if kind != svn.NodeFile {
		if merged {
			return nil, nil
		}
		return nil, &svn.Error{Code: svn.ErrFSNotFile, Message: fmt.Sprintf("'/%s' is not a file", nodePath)}
	}
	history, err := root.NodeHistory(ctx, nodePath, true)
	if err != nil {
		return nil, errctx.Wrap("read file history", err)
	}
	points := make([]fileRevisionPoint, 0, len(history))
	for _, item := range history {
		ok, err := session.canRead(ctx, "/"+clean(item.Path))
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
	seen := make(map[fs.HistoryEntry]bool)
	for _, point := range result {
		seen[fs.HistoryEntry{Path: point.path, Revision: point.revision}] = true
	}
	for offset := 0; offset < len(result); offset++ {
		point := result[offset]
		changes, err := session.repository.MergeinfoChanges(ctx, point.revision, []string{point.path})
		if err != nil {
			return nil, errctx.Wrap("read file mergeinfo changes", err)
		}
		for source, ranges := range changes {
			result, err = session.appendMergedRanges(ctx, result, seen, source, ranges, start)
			if err != nil {
				return nil, err
			}
		}
	}
	sort.SliceStable(result, func(first, second int) bool {
		if result[first].revision == result[second].revision {
			return !result[first].merged && result[second].merged
		}
		return result[first].revision < result[second].revision
	})
	return result, nil
}

func (session *Session) appendMergedRanges(ctx context.Context, result []fileRevisionPoint, seen map[fs.HistoryEntry]bool, source string, ranges mergeinfo.Rangelist, start svn.Revnum) ([]fileRevisionPoint, error) {
	for _, item := range ranges {
		if item.End < start {
			continue
		}
		merged, err := session.interestingFileRevisions(ctx, source, item.Start, item.End, true)
		if err != nil {
			return nil, err
		}
		for _, candidate := range merged {
			key := fs.HistoryEntry{Path: candidate.path, Revision: candidate.revision}
			if seen[key] {
				break
			}
			seen[key] = true
			result = append(result, candidate)
		}
	}
	return result, nil
}

type fileRevisionBase struct {
	path     string
	checksum *svn.Checksum
	props    svn.Props
	file     *os.File
}

func (session *Session) sendFileRevisions(ctx context.Context, points []fileRevisionPoint, includeMerged bool, handler ra.FileRevHandler) error {
	base := fileRevisionBase{props: make(svn.Props)}
	defer func() { closeTemporaryFile(base.file) }()
	for _, point := range points {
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
		return errctx.Wrap("open file revision", err)
	}
	checksum, err := root.FileChecksum(ctx, point.path, svn.ChecksumMD5)
	if err != nil {
		return errctx.Wrap("read file revision checksum", err)
	}
	props, err := root.NodeProps(ctx, point.path)
	if err != nil {
		return errctx.Wrap("read file revision properties", err)
	}
	textChanged := base.checksum == nil || !base.checksum.Equal(*checksum) || includeMerged && base.path != point.path
	var currentFile *os.File
	var deltaReader delta.WindowReader
	if textChanged {
		currentFile, deltaReader, err = fileRevisionDelta(ctx, root, point.path, base.file)
		if err != nil {
			return err
		}
	}
	revprops, err := session.repository.RevisionProps(ctx, point.revision)
	if err != nil {
		closeTemporaryFile(currentFile)
		return errctx.Wrap("read file history revision properties", err)
	}
	fileRevision := ra.FileRevision{Path: point.path, Revision: point.revision, RevProps: revprops, PropDiffs: propertyDiff(base.props, props), Merged: point.merged, Delta: deltaReader}
	if err := handler(ctx, fileRevision); err != nil {
		closeTemporaryFile(currentFile)
		return err
	}
	if textChanged {
		closeTemporaryFile(base.file)
		base.file = currentFile
		stored := *checksum
		base.checksum = &stored
	}
	base.path = point.path
	base.props = props.Clone()
	return nil
}

func fileRevisionDelta(ctx context.Context, root fs.Root, name string, previous *os.File) (*os.File, delta.WindowReader, error) {
	current, err := rootToTemporaryFile(ctx, root, name)
	if err != nil {
		return nil, nil, err
	}
	var source io.Reader
	if previous != nil {
		if _, err := previous.Seek(0, io.SeekStart); err != nil {
			closeTemporaryFile(current)
			return nil, nil, errctx.Wrap("rewind file delta source", err)
		}
		source = previous
	}
	return current, delta.NewTxDeltaStream(source, current), nil
}

func rootToTemporaryFile(ctx context.Context, root fs.Root, nodePath string) (*os.File, error) {
	file, err := os.CreateTemp("", "go-svn-file-rev-*")
	if err != nil {
		return nil, errctx.Wrap("create temporary file for delta", err)
	}
	if err := root.FileContents(ctx, nodePath, file); err != nil {
		closeTemporaryFile(file)
		return nil, errctx.Wrap("copy file revision for delta", err)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		closeTemporaryFile(file)
		return nil, errctx.Wrap("rewind file delta target", err)
	}
	return file, nil
}

func closeTemporaryFile(file *os.File) {
	if file != nil {
		name := file.Name()
		_ = file.Close()
		_ = os.Remove(name)
	}
}

func propertyDiff(previous, current svn.Props) svn.Props {
	result := make(svn.Props)
	for name, value := range current {
		if !bytes.Equal(previous[name], value) {
			result[name] = append([]byte(nil), value...)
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
// No path check; the protocol represents an invalid revision with an error.
func (session *Session) GetDeletedRev(ctx context.Context, name string, peg, end svn.Revnum) (svn.Revnum, error) {
	revision, err := session.repository.GetDeletedRev(ctx, session.join(name), peg, end)
	return revision, errctx.Wrap("find deletion revision", err)
}

// GetCommitEditor starts a commit rooted at the session URL.
func (session *Session) GetCommitEditor(ctx context.Context, properties svn.Props, lockTokens map[string]string, keepLocks bool, callback func(*ra.CommitInfo) error) (delta.Editor, error) {
	if err := session.requireWrite(ctx, len(lockTokens) > 0); err != nil {
		return nil, err
	}
	tokens := make(map[string]string, len(lockTokens))
	for name, token := range lockTokens {
		target := "/" + session.join(name)
		if !session.lookupWrite(ctx, target) {
			return nil, svn.ErrRANotAuthorized
		}
		tokens[target] = token
	}
	props := make(svn.Props, len(properties)+2)
	maps.Copy(props, properties)
	props["svn:txn-client-compat-version"] = []byte("1.14.5")
	props["svn:txn-user-agent"] = []byte("go-svn/0")
	if !keepLocks && len(tokens) > 0 {
		// ra_plugin.c: deltify_etc releases even unchanged paths, after publication.
		repo, base, targets, done := session.repository, session.base, maps.Clone(lockTokens), callback
		callback = func(info *ra.CommitInfo) error {
			var err error
			if done != nil {
				err = done(info)
			}
			_ = repo.UnlockMany(ctx, base, targets, false, nil)
			return err
		}
	}
	return session.repository.GetCommitEditor(ctx, repos.CommitOptions{ //nolint:wrapcheck // BeginTxnForCommit calls the session authorization callback directly.
		BasePath: session.base, RepositoryURL: session.rootURL, Properties: props,
		LockTokens: tokens, KeepLocks: true, Callback: callback, Authz: session.authz,
	})
}

// Lock requests locks on session-relative paths and reports each result to callback.
func (session *Session) Lock(ctx context.Context, pathRevisions map[string]svn.Revnum, comment string, steal bool, callback ra.LockCallback) error {
	return changeLocks(ctx, session, pathRevisions, true, callback, func(targets map[string]svn.Revnum, report ra.LockCallback) error {
		return session.repository.LockMany(ctx, session.base, targets, "local", comment, steal, report)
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
	if session.ownsRepository {
		return errctx.Wrap("close local repository", session.repository.Close())
	}
	return nil
}

func (session *Session) join(name string) string { return clean(path.Join(session.base, name)) }

func (session *Session) paths(values []string) []string {
	if values == nil {
		return nil
	}
	result := make([]string, len(values))
	for index, value := range values {
		result[index] = session.join(value)
	}
	return result
}

func clean(value string) string {
	return strings.Trim(strings.TrimPrefix(path.Clean("/"+value), "/"), "/")
}

func resolve(value, fallback svn.Revnum) svn.Revnum {
	if value.IsValid() {
		return value
	}
	return fallback
}

func relativeURL(root, raw string) (string, bool) {
	rel, ok := svnpath.URISkipAncestor(root, raw)
	// Reject parent components rather than letting clean silently resolve them.
	if !ok || strings.ContainsRune(rel, 0) || clean(rel) != rel {
		return "", false
	}
	return rel, true
}

var _ ra.Session = (*Session)(nil)
