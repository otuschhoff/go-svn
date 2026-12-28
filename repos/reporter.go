package repos

import (
	"context"
	"errors"
	"fmt"
	"path"
	"reflect"
	"strings"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/editcleanup"
	"github.com/otuschhoff/go-svn/svn"
)

// Ported from subversion/libsvn_repos/reporter.c (1.15.0): path_info_t
type pathInfo struct {
	name, link string
	rev        svn.Revnum
	depth      svn.Depth
	empty      bool
	token      string
}

const (
	// reportSourceRootCacheSize matches reporter.c's 4-slot source-root LRU.
	reportSourceRootCacheSize = 4
	// maxReportRevInfoCache bounds the per-report revision-metadata cache so
	// checkouts touching tens of thousands of historical revisions stay bounded.
	maxReportRevInfoCache = 4096
)

type reportRevInfo struct {
	rev    []byte
	date   []byte
	author []byte
}

// Report collects an ordered working-copy description, then drives an editor.
// Call FinishReport or AbortReport to release any temporary storage.
//
// Ported from subversion/libsvn_repos/reporter.c (1.15.0): report_baton_t
type Report struct {
	repo                              *Repository
	base, target, dest                string
	uuid                              []byte
	revision                          svn.Revnum
	editor                            delta.Editor
	text, ignore, copyfrom, switching bool
	depth                             svn.Depth
	authz                             func(context.Context, string) (bool, error)
	paths                             reportStream
	done                              bool
	root                              fs.Root
	sources                           [reportSourceRootCacheSize]fs.Root
	infos                             map[svn.Revnum]reportRevInfo
}

func isNilReportArg(v any) bool {
	if v == nil {
		return true
	}
	switch rv := reflect.ValueOf(v); rv.Kind() { //nolint:exhaustive // only nillable reflect.Kind values can hold a typed nil
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return rv.IsNil()
	default:
		return false
	}
}

func nonNilContext(ctx context.Context) context.Context {
	if isNilReportArg(ctx) {
		return context.Background()
	}
	return ctx
}

// BeginReport expects a single-component (or empty) target and repository paths, not URLs.
// An empty switchPath means update; "/" switches to the repository root.
//
// Ported from subversion/libsvn_repos/reporter.c (1.15.0): svn_repos_begin_report3
func (r *Repository) BeginReport(ctx context.Context, revision svn.Revnum, fsBase, target, switchPath string,
	editor delta.Editor, textDeltas bool, depth svn.Depth, ignoreAncestry, sendCopyfrom bool,
	authzRead func(ctx context.Context, path string) (bool, error),
) (*Report, error) {
	ctx = nonNilContext(ctx)
	if r == nil || r.fs == nil || isNilReportArg(editor) {
		return nil, svn.ErrIncorrectParams
	}
	if !revision.IsValid() {
		return nil, svn.NewError(svn.ErrFSNoSuchRevision, fmt.Sprintf("No such revision %d", revision))
	}
	if depth == svn.DepthExclude || depth < svn.DepthUnknown || depth > svn.DepthInfinity {
		return nil, svn.ErrReposBadArgs
	}
	// reporter.c:1563 requires s_operand (target) to be empty or a single path
	// component so path.Dir(dest) always names the edit anchor for authz checks.
	if clean(target) != target || strings.ContainsRune(target, 0) || strings.ContainsRune(target, '/') {
		return nil, svn.ErrFSPathSyntax
	}
	if invalidEditPath(fsBase) || invalidEditPath(switchPath) {
		return nil, svn.ErrFSPathSyntax
	}
	uuid, err := r.UUID(ctx)
	if err != nil {
		return nil, err
	}
	base := path.Join("/", fsBase)
	dest := path.Join(base, target)
	if switchPath != "" {
		dest = path.Join("/", switchPath)
	}
	return &Report{
		repo: r, base: base, target: target, dest: dest, uuid: []byte(uuid), revision: revision,
		editor: editor, text: textDeltas, depth: depth, ignore: ignoreAncestry, copyfrom: sendCopyfrom,
		switching: switchPath != "", authz: authzRead,
	}, nil
}

// SetPath records the working-copy revision, depth and lock token for name.
//
// Ported from subversion/libsvn_repos/reporter.c (1.15.0): svn_repos_set_path3
func (b *Report) SetPath(ctx context.Context, name string, rev svn.Revnum, depth svn.Depth, startEmpty bool, token string) error {
	if b == nil || b.done {
		return svn.ErrIncorrectParams
	}
	// Reject InvalidRevnum for non-excluded paths because DeletePath uses
	// InvalidRevnum (with DepthInfinity) as its tombstone in reportStream.
	// DepthExclude nodes have no base revision and legitimately pass InvalidRevnum.
	if !rev.IsValid() && depth != svn.DepthExclude {
		return svn.NewError(svn.ErrReposBadRevisionReport, fmt.Sprintf("invalid revision %d for path", rev))
	}
	return b.writePathInfo(ctx, pathInfo{name, "", rev, depth, startEmpty, token})
}

// LinkPath takes the linked repository path, not a working-copy URL.
//
// Ported from subversion/libsvn_repos/reporter.c (1.15.0): svn_repos_link_path3
func (b *Report) LinkPath(ctx context.Context, name, link string, rev svn.Revnum, depth svn.Depth, startEmpty bool, token string) error {
	if b == nil || b.done {
		return svn.ErrIncorrectParams
	}
	if depth == svn.DepthExclude {
		return svn.ErrReposBadArgs
	}
	if !rev.IsValid() {
		return svn.NewError(svn.ErrReposBadRevisionReport, fmt.Sprintf("invalid revision %d for linked path", rev))
	}
	if invalidEditPath(link) {
		return svn.ErrFSPathSyntax
	}
	return b.writePathInfo(ctx, pathInfo{name, path.Join("/", link), rev, depth, startEmpty, token})
}

// DeletePath reports that name is missing from the working copy.
//
// Ported from subversion/libsvn_repos/reporter.c (1.15.0): svn_repos_delete_path
func (b *Report) DeletePath(ctx context.Context, name string) error {
	return b.writePathInfo(ctx, pathInfo{name: name, rev: svn.InvalidRevnum, depth: svn.DepthInfinity})
}

// Ported from subversion/libsvn_repos/reporter.c (1.15.0): write_path_info
func (b *Report) writePathInfo(ctx context.Context, p pathInfo) error {
	if b == nil || b.done {
		return svn.ErrIncorrectParams
	}
	if err := nonNilContext(ctx).Err(); err != nil {
		return err
	}
	if p.depth < svn.DepthExclude || p.depth > svn.DepthInfinity {
		return svn.NewError(svn.ErrReposBadArgs, fmt.Sprintf("unsupported report depth %s", p.depth))
	}
	if clean(p.name) != p.name || strings.ContainsRune(p.name, 0) {
		return svn.ErrFSPathSyntax
	}
	p.name = path.Join(b.target, p.name)
	return b.paths.append(p)
}

// Ported from subversion/libsvn_repos/reporter.c (1.15.0): relevant, any_path_info
func (b *Report) relevant(prefix string) bool {
	if b.paths.lookahead == nil {
		return false
	}
	if prefix == "" {
		return true
	}
	name := b.paths.lookahead.name
	// Check prefix + "/" without allocating a concatenated string on this hot path.
	return len(name) > len(prefix) && name[len(prefix)] == '/' && strings.HasPrefix(name, prefix)
}

// Ported from subversion/libsvn_repos/reporter.c (1.15.0): fetch_path_info
func (b *Report) fetchPathInfo(prefix string) (string, *pathInfo, error) {
	info := b.paths.lookahead
	if info == nil {
		return "", nil, nil
	}
	rel := info.name
	if prefix != "" && len(rel) > len(prefix) && rel[len(prefix)] == '/' && strings.HasPrefix(rel, prefix) {
		rel = rel[len(prefix)+1:]
	}
	name, _, child := strings.Cut(rel, "/")
	if child {
		return name, nil, nil
	}
	return name, info, b.paths.advance()
}

// Ported from subversion/libsvn_repos/reporter.c (1.15.0): skip_path_info
func (b *Report) skipPathInfo(ctx context.Context, prefix string) error {
	for b.relevant(prefix) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := b.paths.advance(); err != nil {
			return err
		}
	}
	return nil
}

// Ported from subversion/libsvn_repos/reporter.c (1.15.0): get_source_root
func (b *Report) sourceRoot(ctx context.Context, rev svn.Revnum) (fs.Root, error) {
	for i, root := range b.sources {
		if root != nil && root.Revision() == rev {
			copy(b.sources[1:], b.sources[:i])
			b.sources[0] = root
			return root, nil
		}
	}
	root, err := b.repo.fs.RevisionRoot(ctx, rev)
	if err != nil {
		return nil, err
	}
	copy(b.sources[1:], b.sources[:])
	b.sources[0] = root
	return root, nil
}

// Ported from subversion/libsvn_repos/reporter.c (1.15.0): check_auth
func (b *Report) checkAuth(ctx context.Context, name string) (bool, error) {
	if b.authz == nil {
		return true, nil
	}
	return b.authz(ctx, name)
}

// AbortReport discards the report and releases its temporary storage.
//
// Ported from subversion/libsvn_repos/reporter.c (1.15.0): svn_repos_abort_report
func (b *Report) AbortReport(context.Context) error {
	if b == nil {
		return nil
	}
	b.done = true
	return b.paths.close()
}

// FinishReport drives the editor from the recorded paths and releases temporary storage.
//
// Ported from subversion/libsvn_repos/reporter.c (1.15.0): svn_repos_finish_report, finish_report
func (b *Report) FinishReport(ctx context.Context) (err error) {
	if b == nil || b.done {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	b.done = true
	defer func() {
		if closeErr := b.paths.close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = b.paths.rewind(); err != nil {
		return err
	}
	info := b.paths.lookahead
	if info == nil || info.name != b.target || info.link != "" || !info.rev.IsValid() {
		return svn.NewError(svn.ErrReposBadRevisionReport, "invalid top-level report")
	}
	rev := info.rev
	if err = b.paths.advance(); err != nil {
		return err
	}
	if next := b.paths.lookahead; next != nil && next.name == b.target {
		if b.target == "" {
			return svn.NewError(svn.ErrReposBadRevisionReport, "two top-level reports with no target")
		}
		if err = b.paths.advance(); err != nil {
			return err
		}
		if !next.rev.IsValid() {
			next.depth = info.depth
		}
		info = next
	}
	return b.editReport(ctx, rev, info)
}

func (b *Report) editReport(ctx context.Context, rev svn.Revnum, info *pathInfo) error {
	var err error
	b.root, err = b.repo.fs.RevisionRoot(ctx, b.revision)
	if err != nil {
		return err
	}
	if err = b.drive(ctx, rev, info); err != nil {
		if abort := editcleanup.Abort(ctx, b.editor); abort != nil {
			return errors.Join(err, abort)
		}
		return err
	}
	return b.editor.CloseEdit(ctx)
}

// fs.Root.CheckPath supplies fake_dirent's kind; compareNodes fetches IDs
// only when both entries exist and have the same kind.
// Ported from subversion/libsvn_repos/reporter.c (1.15.0): drive, fake_dirent
func (b *Report) drive(ctx context.Context, rev svn.Revnum, info *pathInfo) error {
	anchor := b.dest
	if b.target != "" {
		anchor = path.Dir(anchor)
	}
	allowed, err := b.checkAuth(ctx, anchor)
	if err != nil {
		return err
	}
	if !allowed {
		return svn.ErrAuthzRootUnreadable
	}
	src, err := b.sourceRoot(ctx, rev)
	if err != nil {
		return err
	}
	from := path.Join(b.base, b.target)
	sk, err := src.CheckPath(ctx, from)
	if err != nil {
		return err
	}
	tk, err := b.root.CheckPath(ctx, b.dest)
	if err != nil {
		return err
	}
	if info.rev.IsValid() && info.link == "" && sk == svn.NodeNone {
		from = ""
	}
	if err = b.validateRoot(sk, tk); err != nil {
		return err
	}
	if err = b.editor.SetTargetRevision(ctx, b.revision); err != nil {
		return err
	}
	dir, err := b.editor.OpenRoot(ctx, rev)
	if err != nil {
		return err
	}
	if dir == nil {
		return svn.NewError(svn.ErrIncorrectParams, "report editor returned nil root directory")
	}
	if b.target == "" {
		err = b.deltaDirs(ctx, dir, src, from, b.dest, "", info.empty, info.depth, b.depth, 0)
	} else {
		err = b.updateEntry(ctx, dir, src, from, sk, b.dest, tk, b.target, info, info.depth, b.depth, 0)
	}
	if err != nil {
		return err
	}
	return dir.Close(ctx)
}

// validateRoot enforces subversion/libsvn_repos/reporter.c:1395-1402 root
// target checks, preserving exact E160005 wire diagnostic wording expected by
// Apache Subversion 1.15.0 update_tests.py (#50) and diff_tests.py (#89).
func (b *Report) validateRoot(sk, tk svn.NodeKind) error {
	if b.target != "" {
		return nil
	}
	if tk == svn.NodeNone {
		return svn.NewError(svn.ErrFSPathSyntax, "Target path '"+b.dest+"' does not exist")
	}
	if sk != svn.NodeDir || tk != svn.NodeDir {
		return svn.NewError(svn.ErrFSPathSyntax, "Cannot replace a directory from within")
	}
	return nil
}
