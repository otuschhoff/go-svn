package client

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
	"github.com/otuschhoff/go-svn/wc"
)

// InfoOptions selects a node at PegRevision and follows its history to Revision.
type InfoOptions struct {
	PegRevision svn.Revision
	Revision    svn.Revision
}

// Info describes a repository node and, for local paths, its working-copy metadata.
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
	relative := false
	for _, t := range targets {
		if strings.HasPrefix(t, "^/") {
			relative = true
			break
		}
	}
	if !relative {
		return nil
	}
	root, err := client.commonRepositoryRoot(ctx, targets)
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

func (client *Client) commonRepositoryRoot(ctx context.Context, targets []string) (string, error) {
	root := ""
	for _, t := range targets {
		if strings.HasPrefix(t, "^/") {
			continue
		}
		info, err := client.Info(ctx, t, InfoOptions{})
		if err != nil {
			return "", err
		}
		if root != "" && root != info.RepositoryRoot {
			return "", errctx.Wrap("resolve relative targets", svn.NewError(svn.ErrIllegalTarget, "All non-relative targets must have the same root URL"))
		}
		root = info.RepositoryRoot
	}
	if root == "" {
		info, err := client.WorkingInfo(ctx, ".")
		if err != nil {
			return "", err
		}
		root = info.RepositoryRoot
	}
	return root, nil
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
		rev, err := session.LatestRevision(ctx)
		return rev, errctx.Wrap("resolve HEAD revision", err)
	case svn.RevisionNumber:
		return revision.Number, nil
	case svn.RevisionDate:
		rev, err := session.DatedRevision(ctx, revision.Date)
		return rev, errctx.Wrap("resolve dated revision", err)
	case svn.RevisionCommitted, svn.RevisionPrevious, svn.RevisionBase, svn.RevisionWorking:
		fallthrough
	default:
		return svn.InvalidRevnum, fmt.Errorf("%w: revision %s requires a working copy", svn.ErrClientBadRevision, revision.String())
	}
}

func resolveWCRevision(ctx context.Context, session ra.Session, info *wc.Info, revision svn.Revision) (svn.Revnum, error) {
	switch revision.Kind {
	case svn.RevisionUnspecified, svn.RevisionWorking, svn.RevisionBase:
		return info.Revision, nil
	case svn.RevisionCommitted, svn.RevisionPrevious:
		if !info.ChangedRevision.IsValid() {
			return svn.InvalidRevnum, errctx.Wrap("resolve working-copy revision", svn.NewError(svn.ErrClientBadRevision, fmt.Sprintf("Path '%s' has no committed revision", info.Path)))
		}
		if revision.Kind == svn.RevisionCommitted {
			return info.ChangedRevision, nil
		}
		if info.ChangedRevision <= 0 {
			return svn.InvalidRevnum, fmt.Errorf("%w: no previous revision for %s", svn.ErrClientBadRevision, info.Path)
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
	var result *resolvedTarget
	if targetIsURL(targetValue, runtime.GOOS) {
		if svnpath.IsURL(targetValue) {
			targetValue = svnpath.URICanonicalize(targetValue)
		}
		result, err = client.openURLTarget(ctx, targetValue)
	} else {
		result, err = client.openWorkingTarget(ctx, targetValue)
	}
	if err != nil {
		return nil, err
	}
	if result.workingInfo != nil {
		targetValue = result.url
	}
	if err := result.resolveLocation(ctx, targetValue, options); err != nil {
		result.close()
		return nil, err
	}
	return result, nil
}

func (client *Client) openURLTarget(ctx context.Context, targetValue string) (*resolvedTarget, error) {
	session, corrected, err := ra.Open(ctx, targetValue, client.Callbacks)
	if errors.Is(err, svn.ErrRALocalReposNotFound) {
		return nil, svn.Wrap(svn.ErrRACannotCreateSession, fmt.Sprintf("Unable to connect to a repository at URL '%s'", targetValue), svn.NewError(svn.ErrRALocalReposOpenFailed, fmt.Sprintf("Unable to open repository '%s'", targetValue)))
	}
	if err != nil {
		return nil, errctx.Wrap("open repository URL", err)
	}
	result := &resolvedTarget{session: session, url: targetValue}
	if corrected != "" {
		result.url = strings.TrimSuffix(corrected, "/")
	}
	result.repositoryRoot, err = session.RepositoryRoot(ctx)
	if err != nil {
		result.close()
		return nil, errctx.Wrap("read repository root", err)
	}
	return result, nil
}

func (client *Client) openWorkingTarget(ctx context.Context, targetValue string) (*resolvedTarget, error) {
	database, err := wc.Open(ctx, targetValue, wc.Options{Callbacks: client.Callbacks})
	if err != nil {
		return nil, errctx.Wrap("open target working copy", err)
	}
	info, err := database.Info(ctx, targetValue)
	if err != nil {
		_ = database.Close()
		if errors.Is(err, svn.ErrWCPathNotFound) {
			p, _ := filepath.Abs(targetValue)
			return nil, errctx.Wrap("locate working-copy target", svn.NewError(svn.ErrWCPathNotFound, fmt.Sprintf("The node '%s' was not found.", p)))
		}
		return nil, errctx.Wrap("read working-copy target", err)
	}
	infoURL := info.URL
	if infoURL == "" && info.OperationDepth > 0 {
		working, workingInfoErr := workingInfo(ctx, database, info)
		if workingInfoErr != nil {
			_ = database.Close()
			return nil, workingInfoErr
		}
		infoURL = working.URL
	}
	if infoURL == "" {
		infoURL = joinRepositoryURL(info.RepositoryRoot, info.RepositoryPath)
	}
	session, _, err := ra.Open(ctx, infoURL, client.Callbacks)
	if err != nil {
		_ = database.Close()
		return nil, errctx.Wrap("open working-copy repository URL", err)
	}
	result := &resolvedTarget{session: session, url: infoURL, repositoryRoot: info.RepositoryRoot, workingCopy: database, workingInfo: info}
	return result, nil
}

func (target *resolvedTarget) resolveRevision(ctx context.Context, revision svn.Revision) (svn.Revnum, error) {
	if target.workingInfo != nil {
		return resolveWCRevision(ctx, target.session, target.workingInfo, revision)
	}
	return resolveRARevision(ctx, target.session, revision)
}

func (target *resolvedTarget) resolveLocation(ctx context.Context, originalURL string, options InfoOptions) error {
	revision, err := target.resolveRevision(ctx, options.Revision)
	if err != nil {
		return err
	}
	target.revision = revision
	peg, err := target.resolveRevision(ctx, options.PegRevision)
	if err != nil || peg == revision {
		return err
	}
	locations, err := target.session.GetLocations(ctx, "", peg, []svn.Revnum{revision})
	if err != nil {
		return errctx.Wrap("trace target history", err)
	}
	location, ok := locations[revision]
	if !ok {
		return errctx.Wrap("resolve target location", svn.NewError(svn.ErrClientUnrelatedResources, fmt.Sprintf("Unable to find repository location for '%s' in revision %d", originalURL, revision)))
	}
	target.url = joinRepositoryURL(target.repositoryRoot, location)
	return errctx.Wrap("reparent session to target location", target.session.Reparent(ctx, target.url))
}

// WorkingInfo reads local metadata without requiring repository access.
func (client *Client) WorkingInfo(ctx context.Context, target string) (*Info, error) {
	db, err := wc.Open(ctx, target, wc.Options{Callbacks: client.Callbacks})
	if err != nil {
		return nil, errctx.Wrap("open working copy for info", err)
	}
	defer func() { _ = db.Close() }()
	w, err := db.InfoIncludingConflicts(ctx, target)
	if err != nil {
		return nil, errctx.Wrap("read working-copy info", err)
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
	if !targetIsURL(base, runtime.GOOS) && revision.Kind == svn.RevisionUnspecified {
		return client.walkWorkingInfo(ctx, base, depth, includeExternals, visit)
	}
	return client.WalkTargets(ctx, target, revision, depth, func(name string) error {
		info, err := client.Info(ctx, name, InfoOptions{Revision: revision})
		if err != nil {
			return err
		}
		info.WorkingCopy = nil
		return visit(info)
	})
}

func (client *Client) walkWorkingInfo(ctx context.Context, base string, depth svn.Depth, includeExternals bool, visit func(*Info) error) error {
	db, err := wc.Open(ctx, base, wc.Options{Callbacks: client.Callbacks})
	if err != nil {
		return errctx.Wrap("open working copy for info walk", err)
	}
	defer func() { _ = db.Close() }()
	err = db.WalkInfo(ctx, base, depth, func(w *wc.Info) error {
		info, workingInfoErr := workingInfo(ctx, db, w)
		if workingInfoErr != nil {
			return workingInfoErr
		}
		return visit(info)
	})
	if err != nil || !includeExternals || depth != svn.DepthInfinity {
		return err //nolint:wrapcheck // WalkInfo propagates the visitor's exact stop error.
	}
	return client.walkExternalInfo(ctx, db, base, visit)
}

func (client *Client) walkExternalInfo(ctx context.Context, db *wc.Database, base string, visit func(*Info) error) error {
	absolute, err := filepath.Abs(base)
	if err != nil {
		return errctx.Wrap("make info target absolute", err)
	}
	externals, err := db.Externals(ctx)
	if err != nil {
		return errctx.Wrap("list working-copy externals", err)
	}
	for _, ext := range externals {
		if ext.Kind != svn.NodeDir {
			continue
		}
		local, err := db.ExternalPath(ext.LocalPath)
		if err != nil {
			return errctx.Wrap("locate external", err)
		}
		if !externalBelow(absolute, local) {
			continue
		}
		root, err := wc.FindRoot(ctx, local)
		if err != nil {
			return errctx.Wrap("find external working-copy root", err)
		}
		if root != local {
			continue
		}
		if err := client.WalkInfo(ctx, local+"@", svn.Revision{}, svn.DepthInfinity, true, visit); err != nil {
			return err
		}
	}
	return nil
}

func externalBelow(base, local string) bool {
	rel, err := filepath.Rel(base, local)
	return err == nil && filepath.IsLocal(rel) && rel != "."
}

func workingInfo(ctx context.Context, db *wc.Database, w *wc.Info) (*Info, error) {
	if w.Presence == wc.PresenceServerExcluded || w.Presence == wc.PresenceNotPresent && w.OperationDepth == 0 && w.Conflict == nil {
		return nil, errctx.Wrap("read working-copy info", svn.NewError(svn.ErrWCPathNotFound, fmt.Sprintf("The node '%s' was not found.", w.Path)))
	}
	if w.Presence == wc.PresenceNotPresent && w.OperationDepth > 0 {
		w.Kind = svn.NodeUnknown
		w.Depth = svn.DepthExclude
	}
	if w.Presence == wc.PresenceExcluded {
		w.Schedule = wc.ScheduleNormal
		w.Depth = svn.DepthExclude
	}
	var copyURL string
	if w.Schedule == wc.ScheduleAdd || w.Schedule == wc.ScheduleReplace {
		var err error
		copyURL, err = workingDestination(ctx, db, w)
		if err != nil {
			return nil, err
		}
	}
	return &Info{WorkingCopyRoot: db.RootPath(), WorkingCopyFormat: db.Format(), OptionalPristines: !db.StorePristine(), CopyFromURL: copyURL, Path: w.Path, URL: w.URL, RepositoryRoot: w.RepositoryRoot, RepositoryUUID: w.RepositoryUUID, Kind: w.Kind, Revision: w.Revision, Size: -1, ChangedRevision: w.ChangedRevision, ChangedDate: w.ChangedDate, ChangedAuthor: w.ChangedAuthor, Lock: w.Lock, WorkingCopy: w}, nil
}

func workingDestination(ctx context.Context, db *wc.Database, w *wc.Info) (string, error) {
	// The working URL follows the destination; NODES records the copy source.
	parent := w
	var err error
	for parent.OperationDepth > 0 {
		parent, err = db.Info(ctx, filepath.Dir(parent.Path))
		if err != nil {
			return "", errctx.Wrap("find working-copy destination parent", err)
		}
	}
	suffix := strings.TrimPrefix(strings.TrimPrefix(w.RelativePath, parent.RelativePath), "/")
	w.URL = strings.TrimSuffix(parent.URL, "/") + "/" + svnpath.URIEncode(suffix)
	w.RepositoryPath = svnpath.RelpathJoin(parent.RepositoryPath, suffix)
	w.Lock = nil
	if !w.Copied {
		return "", nil
	}
	if w.OperationDepth != strings.Count(w.RelativePath, "/")+1 {
		w.Schedule = wc.ScheduleNormal
		return "", nil
	}
	return joinRepositoryURL(w.RepositoryRoot, svnpath.URIEncode(w.CopyFromPath)), nil
}

// Info reads repository metadata for the node identified by the peg and operative revisions.
func (client *Client) Info(ctx context.Context, targetValue string, options InfoOptions) (*Info, error) {
	target, err := client.resolveTarget(ctx, targetValue, options)
	if err != nil {
		return nil, err
	}
	defer target.close()
	entry, err := target.session.Stat(ctx, target.path, target.revision)
	if err != nil {
		return nil, errctx.Wrap("stat repository target", err)
	}
	if entry == nil {
		return nil, errctx.Wrap("stat repository target", svn.NewError(svn.ErrFSNotFound, fmt.Sprintf("URL '%s' non-existent in revision %d", target.url, target.revision)))
	}
	uuid, err := target.session.UUID(ctx)
	if err != nil {
		return nil, errctx.Wrap("read repository UUID", err)
	}
	lock, err := target.revisionLock(ctx)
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

// Locks belong to HEAD; a historical URL can have been reused.
func (target *resolvedTarget) revisionLock(ctx context.Context) (*svn.Lock, error) {
	lock, err := target.session.GetLock(ctx, target.path)
	if err != nil || lock == nil {
		return nil, errctx.Wrap("read target lock", err)
	}
	head, err := target.session.LatestRevision(ctx)
	if err != nil {
		return nil, errctx.Wrap("find lock revision", err)
	}
	if head == target.revision {
		return lock, nil
	}
	locations, err := target.session.GetLocations(ctx, target.path, head, []svn.Revnum{target.revision})
	if err != nil && !errors.Is(err, svn.ErrFSNotFound) && !errors.Is(err, svn.ErrFSNotDirectory) {
		return nil, errctx.Wrap("trace locked path history", err)
	}
	if loc, ok := locations[target.revision]; !ok || joinRepositoryURL(target.repositoryRoot, svnpath.URIEncode(loc)) != target.url {
		return nil, nil
	}
	return lock, nil
}

func targetIsURL(value, goos string) bool {
	if svnpath.IsURL(value) {
		return true
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme == "" {
		return false
	}
	if goos == "windows" && len(value) >= 2 && value[1] == ':' && (value[0] >= 'A' && value[0] <= 'Z' || value[0] >= 'a' && value[0] <= 'z') {
		return false
	}
	return true
}

func joinRepositoryURL(root, repositoryPath string) string {
	name := strings.TrimPrefix(path.Clean("/"+repositoryPath), "/")
	if name == "" || name == "." {
		return strings.TrimSuffix(root, "/")
	}
	return strings.TrimSuffix(root, "/") + "/" + name
}

// DiffSource resolves an explicit old/new source and optional relative child.
func DiffSource(value, child string, revision svn.Revision, working bool) (DiffTarget, error) {
	base, peg, err := SplitPegTarget(value)
	if err != nil {
		return DiffTarget{}, err
	}
	remote := targetIsURL(base, runtime.GOOS)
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
