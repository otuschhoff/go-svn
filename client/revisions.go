package client

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
	"github.com/otuschhoff/go-svn/wc"
)

// InfoOptions selects the peg and operative revisions of a target.
type InfoOptions struct {
	PegRevision svn.Revision
	Revision    svn.Revision
}

// Info describes a node in a repository or working copy.
type Info struct {
	Path              string
	URL               string
	RepositoryRoot    string
	RepositoryUUID    string
	Kind              svn.NodeKind
	Revision          svn.Revnum
	Size              int64
	HasProperties     bool
	ChangedRevision   svn.Revnum
	ChangedDate       time.Time
	ChangedAuthor     string
	Lock              *svn.Lock
	WorkingCopy       *wc.Info
	WorkingCopyRoot   string
	WorkingCopyFormat int
	OptionalPristines bool
	CopyFromURL       string
}

type resolvedTarget struct {
	session        ra.Session
	path           string
	url            string
	repositoryRoot string
	revision       svn.Revnum
	workingCopy    *wc.Database
	workingInfo    *wc.Info
}

func (target *resolvedTarget) close() {
	if target.session != nil {
		_ = target.session.Close()
	}
	if target.workingCopy != nil {
		_ = target.workingCopy.Close()
	}
}

// ResolveRelativeTargets expands ^/ using the common explicit repository,
// falling back to the current working copy (libsvn_client/cmdline.c).
func (client *Client) ResolveRelativeTargets(ctx context.Context, targets []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, t := range targets {
		target, _, splitErr := SplitPegTarget(t)
		if splitErr != nil || !targetIsURL(target) {
			continue
		}
		for seg := range strings.SplitSeq(target, "/") {
			if seg == ".." {
				return svn.NewError(svn.ErrBadURL, fmt.Sprintf("URL '%s' contains a '..' element", target))
			}
		}
	}
	isRelative := func(target string) bool { return strings.HasPrefix(target, "^/") }
	firstIdx := slices.IndexFunc(targets, isRelative)
	if firstIdx < 0 {
		return nil
	}
	root, err := client.commonRoot(ctx, slices.DeleteFunc(slices.Clone(targets), isRelative))
	if errors.Is(err, svn.ErrWCPathNotFound) || errors.Is(err, svn.ErrWCNotWorkingCopy) {
		return svn.NewError(svn.ErrWCNotWorkingCopy, fmt.Sprintf("Resolving '%s': no repository root found in the target arguments or in the current directory", targets[firstIdx]))
	}
	if err != nil {
		return err
	}
	for i, t := range targets {
		if suffix, ok := strings.CutPrefix(t, "^/"); ok {
			targets[i] = svnpath.URICanonicalize(strings.TrimSuffix(root, "/") + "/" + strings.TrimLeft(suffix, "/"))
		}
	}
	return nil
}

// commonRoot returns the repository root that all targets share, or that of
// the current working copy without targets.
func (client *Client) commonRoot(ctx context.Context, targets []string) (string, error) {
	root := ""
	for _, t := range targets {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		info, err := client.Info(ctx, t, InfoOptions{})
		if noRepositoryRoot(err) {
			continue
		}
		if err != nil {
			return "", err
		}
		if root != "" && root != info.RepositoryRoot {
			return "", svn.NewError(svn.ErrIllegalTarget, "All non-relative targets must have the same root URL")
		}
		root = info.RepositoryRoot
	}
	if root != "" {
		return root, nil
	}
	info, err := client.WorkingInfo(ctx, ".")
	if err != nil {
		return "", err
	}
	return info.RepositoryRoot, nil
}

// noRepositoryRoot reports whether a target, such as a path that a command
// creates, does not take part in finding the root.
func noRepositoryRoot(err error) bool {
	return errors.Is(err, svn.ErrWCPathNotFound) ||
		errors.Is(err, svn.ErrWCNotWorkingCopy) ||
		errors.Is(err, svn.ErrUnversionedResource) ||
		errors.Is(err, svn.ErrFSNotFound) ||
		errors.Is(err, svn.ErrRACannotCreateSession)
}

// SplitPegTarget separates a trailing revision or the literal-at escape.
func SplitPegTarget(value string) (string, svn.Revision, error) {
	index := strings.LastIndex(value, "@")
	if index < 0 {
		return value, svn.Revision{}, nil
	}
	if index == len(value)-1 {
		return value[:index], svn.Revision{}, nil
	}
	peg, err := svn.ParseRevision(value[index+1:])
	if err != nil {
		return value, svn.Revision{}, nil //nolint:nilerr // unparseable suffix after '@' is treated as a literal path character
	}
	return value[:index], peg, nil
}

func resolveRARevision(ctx context.Context, session ra.Session, revision svn.Revision) (svn.Revnum, error) {
	switch revision.Kind {
	case svn.RevisionUnspecified, svn.RevisionHead:
		if session == nil {
			return svn.InvalidRevnum, svn.ErrIncorrectParams
		}
		return session.LatestRevision(ctx)
	case svn.RevisionNumber:
		return revision.Number, nil
	case svn.RevisionDate:
		if session == nil {
			return svn.InvalidRevnum, svn.ErrIncorrectParams
		}
		return session.DatedRevision(ctx, revision.Date)
	case svn.RevisionCommitted, svn.RevisionPrevious, svn.RevisionBase, svn.RevisionWorking:
		fallthrough
	default:
		return svn.InvalidRevnum, svn.NewError(svn.ErrClientBadRevision, fmt.Sprintf("revision %s requires a working copy", revision.String()))
	}
}

func resolveWCRevision(ctx context.Context, session ra.Session, info *wc.Info, revision svn.Revision) (svn.Revnum, error) {
	switch revision.Kind {
	case svn.RevisionUnspecified, svn.RevisionWorking, svn.RevisionBase:
		if info == nil {
			return svn.InvalidRevnum, svn.ErrIncorrectParams
		}
		return info.Revision, nil
	case svn.RevisionCommitted, svn.RevisionPrevious:
		if info == nil {
			return svn.InvalidRevnum, svn.ErrIncorrectParams
		}
		if !info.ChangedRevision.IsValid() {
			return svn.InvalidRevnum, svn.NewError(svn.ErrClientBadRevision, fmt.Sprintf("Path '%s' has no committed revision", info.Path))
		}
		if revision.Kind == svn.RevisionCommitted {
			return info.ChangedRevision, nil
		}
		if info.ChangedRevision <= 0 {
			return svn.InvalidRevnum, svn.NewError(svn.ErrClientBadRevision, "no previous revision for "+info.Path)
		}
		return info.ChangedRevision - 1, nil
	case svn.RevisionNumber, svn.RevisionDate, svn.RevisionHead:
		fallthrough
	default:
		return resolveRARevision(ctx, session, revision)
	}
}

func (client *Client) resolveTarget(ctx context.Context, value string, options InfoOptions) (*resolvedTarget, error) {
	targetValue, parsedPeg, err := SplitPegTarget(value)
	if err != nil {
		return nil, err
	}
	if options.PegRevision.Kind == svn.RevisionUnspecified {
		options.PegRevision = parsedPeg
	}
	result := &resolvedTarget{}
	if targetIsURL(targetValue) {
		err = client.resolveURL(ctx, result, targetValue, options)
	} else {
		err = client.resolvePath(ctx, result, targetValue, options)
	}
	if err != nil {
		result.close()
		return nil, err
	}
	return result, nil
}

func (client *Client) resolveURL(ctx context.Context, result *resolvedTarget, value string, options InfoOptions) error {
	if svnpath.IsURL(value) {
		value = svnpath.URICanonicalize(value)
	}
	session, corrected, err := ra.Open(ctx, value, client.Callbacks)
	if err != nil {
		return err
	}
	result.session, result.url = session, value
	if corrected != "" {
		result.url = strings.TrimSuffix(corrected, "/")
	}
	result.repositoryRoot, err = session.RepositoryRoot(ctx)
	if err != nil {
		return err
	}
	result.revision, err = resolveRARevision(ctx, session, options.Revision)
	if err != nil {
		return err
	}
	// An unspecified peg means HEAD.
	peg, err := resolveRARevision(ctx, session, options.PegRevision)
	if err != nil {
		return err
	}
	return result.follow(ctx, value, peg)
}

func (client *Client) resolvePath(ctx context.Context, result *resolvedTarget, value string, options InfoOptions) error {
	database, err := wc.Open(ctx, value, wc.Options{Callbacks: client.Callbacks})
	if err != nil {
		return err
	}
	result.workingCopy = database
	info, err := database.Info(ctx, value)
	if errors.Is(err, svn.ErrWCPathNotFound) {
		p, _ := filepath.Abs(value)
		return svn.NewError(svn.ErrWCPathNotFound, fmt.Sprintf("The node '%s' was not found.", p))
	}
	if err != nil {
		return err
	}
	infoURL := info.URL
	if infoURL == "" && info.OperationDepth > 0 {
		working, workingErr := workingInfo(ctx, database, info)
		if workingErr != nil {
			return workingErr
		}
		infoURL = working.URL
	}
	if infoURL == "" {
		infoURL = joinRepositoryURL(info.RepositoryRoot, info.RepositoryPath)
	}
	session, _, err := ra.Open(ctx, infoURL, client.Callbacks)
	if err != nil {
		return err
	}
	result.session, result.url, result.repositoryRoot, result.workingInfo = session, infoURL, info.RepositoryRoot, info
	result.revision, err = resolveWCRevision(ctx, session, info, options.Revision)
	if err != nil {
		return err
	}
	// An unspecified peg means the working revision.
	peg, err := resolveWCRevision(ctx, session, info, options.PegRevision)
	if err != nil {
		return err
	}
	return result.follow(ctx, infoURL, peg)
}

// follow moves the target from its location at the peg to that at its revision.
func (target *resolvedTarget) follow(ctx context.Context, name string, peg svn.Revnum) error {
	if peg == target.revision {
		return nil
	}
	locations, err := target.session.GetLocations(ctx, "", peg, []svn.Revnum{target.revision})
	if err != nil {
		return err
	}
	location, ok := locations[target.revision]
	if !ok {
		return svn.NewError(svn.ErrClientUnrelatedResources, fmt.Sprintf("Unable to find repository location for '%s' in revision %d", name, target.revision))
	}
	target.url = joinRepositoryURL(target.repositoryRoot, location)
	return target.session.Reparent(ctx, target.url)
}

// WorkingInfo reads local metadata without requiring repository access.
func (client *Client) WorkingInfo(ctx context.Context, target string) (*Info, error) {
	db, err := wc.Open(ctx, target, wc.Options{Callbacks: client.Callbacks})
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()
	w, err := db.InfoIncludingConflicts(ctx, target)
	if err != nil {
		return nil, err
	}
	return workingInfo(ctx, db, w)
}

// WalkInfo uses WC metadata unless a peg or operative revision requests the repository.
func (client *Client) WalkInfo(ctx context.Context, target string, revision svn.Revision, depth svn.Depth, includeExternals bool, visit func(*Info) error) error {
	base, peg, err := SplitPegTarget(target)
	if err != nil {
		return err
	}
	if revision.Kind == svn.RevisionUnspecified {
		revision = peg
	}
	if !targetIsURL(base) && revision.Kind == svn.RevisionUnspecified {
		return client.walkWorkingInfo(ctx, base, depth, includeExternals, visit)
	}
	root := ""
	return client.WalkTargets(ctx, target, revision, depth, func(name string) error {
		info, err := client.Info(ctx, name, InfoOptions{Revision: revision})
		if err != nil {
			return err
		}
		info.WorkingCopy = nil
		// Like svn_client_info4: the name of the target, and the paths below it.
		if root == "" {
			root = info.URL
			info.Path = svnpath.URIBasename(root)
		} else if info.Path, err = svnpath.URIDecode(strings.TrimPrefix(strings.TrimPrefix(info.URL, root), "/")); err != nil {
			return err
		}
		return visit(info)
	})
}

func (client *Client) walkWorkingInfo(ctx context.Context, base string, depth svn.Depth, includeExternals bool, visit func(*Info) error) error {
	db, err := wc.Open(ctx, base, wc.Options{Callbacks: client.Callbacks})
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	err = db.WalkInfo(ctx, base, depth, func(w *wc.Info) error {
		info, infoErr := workingInfo(ctx, db, w)
		if infoErr != nil {
			return infoErr
		}
		return visit(info)
	})
	if err != nil || !includeExternals || depth != svn.DepthInfinity {
		return err
	}
	absolute, err := filepath.Abs(base)
	if err != nil {
		return fmt.Errorf("resolve info target: %w", err)
	}
	externals, err := db.Externals(ctx)
	if err != nil {
		return err
	}
	for _, ext := range externals {
		if ext.Kind != svn.NodeDir {
			continue
		}
		local, err := db.ExternalPath(ext.LocalPath)
		if err != nil {
			return err
		}
		if err := client.walkExternalInfo(ctx, absolute, local, visit); err != nil {
			return err
		}
	}
	return nil
}

// walkExternalInfo visits the external at local if it lies below base and is checked out.
func (client *Client) walkExternalInfo(ctx context.Context, base, local string, visit func(*Info) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if rel, err := filepath.Rel(base, local); err != nil || !filepath.IsLocal(rel) || rel == "." {
		return nil //nolint:nilerr // an external without a relative path is not below base
	}
	root, err := wc.FindRoot(ctx, local)
	if err != nil {
		return err
	}
	if root != local {
		return nil
	}
	return client.walkWorkingInfo(ctx, local, svn.DepthInfinity, true, visit)
}

func workingInfo(ctx context.Context, db *wc.Database, w *wc.Info) (*Info, error) {
	if w.Presence == wc.PresenceServerExcluded || w.Presence == wc.PresenceNotPresent && w.OperationDepth == 0 && w.Conflict == nil {
		return nil, svn.NewError(svn.ErrWCPathNotFound, fmt.Sprintf("The node '%s' was not found.", w.Path))
	}
	if w.Presence == wc.PresenceNotPresent && w.OperationDepth > 0 {
		w.Kind = svn.NodeUnknown
		w.Depth = svn.DepthExclude
	}
	if w.Presence == wc.PresenceExcluded {
		w.Schedule = wc.ScheduleNormal
		w.Depth = svn.DepthExclude
	}
	copyURL, err := locateAddition(ctx, db, w)
	if err != nil {
		return nil, err
	}
	if err = locateDeletion(ctx, db, w); err != nil {
		return nil, err
	}
	lock := w.Lock
	if w.OperationDepth > 0 {
		lock = nil // svn_wc__db_read_info: the lock of a changed node is not part of its information
	}
	return &Info{WorkingCopyRoot: db.RootPath(), WorkingCopyFormat: db.Format(), OptionalPristines: !db.StorePristine(), CopyFromURL: copyURL, Path: w.Path, URL: w.URL, RepositoryRoot: w.RepositoryRoot, RepositoryUUID: w.RepositoryUUID, Kind: w.Kind, Revision: w.Revision, Size: -1, ChangedRevision: w.ChangedRevision, ChangedDate: w.ChangedDate, ChangedAuthor: w.ChangedAuthor, Lock: lock, WorkingCopy: w}, nil
}

// locateDeletion fills in where a node below a moved directory went.
func locateDeletion(ctx context.Context, db *wc.Database, w *wc.Info) error {
	if w == nil || db == nil || w.Schedule != wc.ScheduleDelete {
		return nil
	}
	w.LastModified = time.Time{} // it belongs to the deleted BASE file
	parts := strings.Split(w.RelativePath, "/")
	if w.MovedTo != "" || w.OperationDepth <= 0 || w.OperationDepth >= len(parts) {
		return nil
	}
	root, err := db.Info(ctx, filepath.Join(db.RootPath(), filepath.Join(parts[:w.OperationDepth]...)))
	if err != nil {
		return err
	}
	if root != nil && root.MovedTo != "" && root.OperationDepth == w.OperationDepth {
		w.MovedTo = filepath.Join(append([]string{root.MovedTo}, parts[w.OperationDepth:]...)...)
	}
	return nil
}

// locateAddition fills in the location of an added node and returns the URL
// that it was copied from. The working URL follows the destination; NODES
// records the copy source.
func locateAddition(ctx context.Context, db *wc.Database, w *wc.Info) (string, error) {
	if w.Schedule != wc.ScheduleAdd && w.Schedule != wc.ScheduleReplace {
		return "", nil
	}
	parent := w
	for parent.OperationDepth > 0 {
		var err error
		parent, err = db.Info(ctx, filepath.Dir(parent.Path))
		if err != nil {
			return "", err
		}
	}
	suffix := strings.TrimPrefix(strings.TrimPrefix(w.RelativePath, parent.RelativePath), "/")
	w.URL = strings.TrimSuffix(parent.URL, "/") + "/" + svnpath.URIEncode(suffix)
	w.RepositoryPath = svnpath.RelpathJoin(parent.RepositoryPath, suffix)
	if !w.Copied {
		return "", nil
	}
	if w.OperationDepth == strings.Count(w.RelativePath, "/")+1 {
		return joinRepositoryURL(w.RepositoryRoot, w.CopyFromPath), nil
	}
	w.Schedule = wc.ScheduleNormal
	return "", nil
}

// Info describes a target in the repository.
func (client *Client) Info(ctx context.Context, targetValue string, options InfoOptions) (*Info, error) {
	target, err := client.resolveTarget(ctx, targetValue, options)
	if err != nil {
		return nil, err
	}
	defer target.close()
	entry, err := target.session.Stat(ctx, target.path, target.revision)
	if err != nil {
		return nil, err
	}
	if entry == nil {
		return nil, svn.NewError(svn.ErrFSNotFound, fmt.Sprintf("URL '%s' non-existent in revision %d", target.url, target.revision))
	}
	uuid, err := target.session.UUID(ctx)
	if err != nil {
		return nil, err
	}
	lock, err := target.lock(ctx)
	if err != nil {
		return nil, err
	}
	result := &Info{
		Path: targetValue, URL: target.url, RepositoryRoot: target.repositoryRoot, RepositoryUUID: uuid,
		Kind: entry.Kind, Revision: target.revision, Size: entry.Size, HasProperties: entry.HasProps,
		ChangedRevision: entry.CreatedRev, ChangedDate: entry.Time, ChangedAuthor: entry.LastAuthor,
		Lock: lock, WorkingCopy: target.workingInfo,
	}
	if target.workingInfo != nil {
		result.Path = target.workingInfo.Path
		result.RepositoryUUID = target.workingInfo.RepositoryUUID
	}
	return result, nil
}

// lock returns the lock on the target. Locks belong to HEAD; a historical URL
// can have been reused.
func (target *resolvedTarget) lock(ctx context.Context) (*svn.Lock, error) {
	lock, err := target.session.GetLock(ctx, target.path)
	if err != nil || lock == nil {
		return nil, err
	}
	head, err := target.session.LatestRevision(ctx)
	if err != nil {
		return nil, err
	}
	if head == target.revision {
		return lock, nil
	}
	locations, err := target.session.GetLocations(ctx, target.path, head, []svn.Revnum{target.revision})
	if err != nil && !errors.Is(err, svn.ErrFSNotFound) && !errors.Is(err, svn.ErrFSNotDirectory) {
		return nil, err
	}
	if loc, ok := locations[target.revision]; !ok || joinRepositoryURL(target.repositoryRoot, loc) != target.url {
		return nil, nil
	}
	return lock, nil
}

func targetIsURL(value string) bool {
	if svnpath.IsURL(value) {
		return true
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme == "" {
		return false
	}
	return runtime.GOOS != "windows" || !hasDriveLetter(value)
}

func hasDriveLetter(value string) bool {
	return len(value) >= 2 && value[1] == ':' && (value[0] >= 'A' && value[0] <= 'Z' || value[0] >= 'a' && value[0] <= 'z')
}

// joinRepositoryURL adds a path, which is not quoted, to a URL.
func joinRepositoryURL(root, repositoryPath string) string {
	name := strings.TrimPrefix(path.Clean("/"+repositoryPath), "/")
	if name == "" || name == "." {
		return strings.TrimSuffix(root, "/")
	}
	return strings.TrimSuffix(root, "/") + "/" + svnpath.URIEncode(name)
}

// DiffSource resolves an explicit old/new source and optional relative child.
func DiffSource(value, child string, revision svn.Revision, working bool) (DiffTarget, error) {
	base, peg, err := SplitPegTarget(value)
	if err != nil {
		return DiffTarget{}, err
	}
	remote := targetIsURL(base)
	if peg.Kind != svn.RevisionUnspecified {
		revision = peg
	}
	if revision.Kind == svn.RevisionUnspecified {
		switch {
		case remote:
			revision.Kind = svn.RevisionHead
		case working:
			revision.Kind = svn.RevisionWorking
		default:
			revision.Kind = svn.RevisionBase
		}
	}
	if child != "." {
		if remote {
			base = joinRepositoryURL(base, filepath.ToSlash(child))
		} else {
			base = filepath.Join(base, child)
		}
	}
	if peg.Kind != svn.RevisionUnspecified {
		base += "@" + peg.String()
	}
	return DiffTarget{Target: base, Revision: revision}, nil
}

func numericRevision(revision svn.Revnum) svn.Revision {
	return svn.Revision{Kind: svn.RevisionNumber, Number: revision}
}

func revisionString(revision svn.Revnum) string {
	return strconv.FormatInt(int64(revision), 10)
}
