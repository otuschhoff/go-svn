package repos

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/errctx"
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

// Report collects an ordered working-copy description, then drives an editor.
// Call FinishReport or AbortReport to release any temporary storage.
//
// Ported from subversion/libsvn_repos/reporter.c (1.15.0): report_baton_t
type Report struct {
	repo                              *Repository
	base, target, dest, uuid          string
	revision                          svn.Revnum
	editor                            delta.Editor
	text, ignore, copyfrom, switching bool
	depth                             svn.Depth
	authz                             func(context.Context, string) (bool, error)
	paths                             reportStream
	done                              bool
	root                              fs.Root
	sources                           [4]fs.Root
	infos                             map[svn.Revnum]svn.Props
}

// BeginReport expects a relative target and repository paths, not URLs.
// An empty switchPath means update; "/" switches to the repository root.
//
// Ported from subversion/libsvn_repos/reporter.c (1.15.0): svn_repos_begin_report3
func (r *Repository) BeginReport(ctx context.Context, revision svn.Revnum, fsBase, target, switchPath string,
	editor delta.Editor, textDeltas bool, depth svn.Depth, ignoreAncestry, sendCopyfrom bool,
	authzRead func(ctx context.Context, path string) (bool, error),
) (*Report, error) {
	if editor == nil {
		return nil, svn.ErrIncorrectParams
	}
	if depth == svn.DepthExclude || depth < svn.DepthUnknown || depth > svn.DepthInfinity {
		return nil, svn.ErrReposBadArgs
	}
	if clean(target) != target || strings.ContainsRune(target, 0) {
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
		repo: r, base: base, target: target, dest: dest, uuid: uuid, revision: revision,
		editor: editor, text: textDeltas, depth: depth, ignore: ignoreAncestry, copyfrom: sendCopyfrom,
		switching: switchPath != "", authz: authzRead, infos: make(map[svn.Revnum]svn.Props),
	}, nil
}

// SetPath records the working-copy revision, depth and lock token for name.
//
// Ported from subversion/libsvn_repos/reporter.c (1.15.0): svn_repos_set_path3
func (b *Report) SetPath(ctx context.Context, name string, rev svn.Revnum, depth svn.Depth, startEmpty bool, token string) error {
	return b.writePathInfo(ctx, pathInfo{name, "", rev, depth, startEmpty, token})
}

// LinkPath takes the linked repository path, not a working-copy URL.
//
// Ported from subversion/libsvn_repos/reporter.c (1.15.0): svn_repos_link_path3
func (b *Report) LinkPath(ctx context.Context, name, link string, rev svn.Revnum, depth svn.Depth, startEmpty bool, token string) error {
	if depth == svn.DepthExclude {
		return svn.ErrReposBadArgs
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
	if err := ctx.Err(); err != nil {
		return errctx.Wrap("record report path", err)
	}
	if b.done {
		return svn.ErrIncorrectParams
	}
	if p.depth < svn.DepthExclude || p.depth > svn.DepthInfinity {
		return fmt.Errorf("%w: unsupported report depth %s", svn.ErrReposBadArgs, p.depth)
	}
	if clean(p.name) != p.name || strings.ContainsRune(p.name, 0) {
		return svn.ErrFSPathSyntax
	}
	p.name = path.Join(b.target, p.name)
	return b.paths.append(p)
}

// Ported from subversion/libsvn_repos/reporter.c (1.15.0): relevant, any_path_info
func (b *Report) relevant(prefix string) bool {
	return b.paths.lookahead != nil && (prefix == "" || strings.HasPrefix(b.paths.lookahead.name, prefix+"/"))
}

// Ported from subversion/libsvn_repos/reporter.c (1.15.0): fetch_path_info
func (b *Report) fetchPathInfo(prefix string) (string, *pathInfo, error) {
	info := b.paths.lookahead
	rel := strings.TrimPrefix(info.name, prefix+"/")
	name, _, child := strings.Cut(rel, "/")
	if child {
		return name, nil, nil
	}
	return name, info, b.paths.advance()
}

// Ported from subversion/libsvn_repos/reporter.c (1.15.0): skip_path_info
func (b *Report) skipPathInfo(prefix string) error {
	for b.relevant(prefix) {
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
		return nil, errctx.Wrap("open report source revision", err)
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
	b.done = true
	return b.paths.close()
}

// FinishReport drives the editor from the recorded paths and releases temporary storage.
//
// Ported from subversion/libsvn_repos/reporter.c (1.15.0): svn_repos_finish_report, finish_report
func (b *Report) FinishReport(ctx context.Context) (err error) {
	if b.done {
		return svn.ErrIncorrectParams
	}
	b.done = true
	defer func() {
		if closeErr := b.paths.close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()
	rev, info, err := b.topLevel()
	if err != nil {
		return err
	}
	b.root, err = b.repo.fs.RevisionRoot(ctx, b.revision)
	if err != nil {
		return errctx.Wrap("open report target revision", err)
	}
	if err = b.drive(ctx, rev, info); err != nil {
		if abort := b.editor.AbortEdit(ctx); abort != nil {
			return errors.Join(err, abort)
		}
		return err
	}
	return b.editor.CloseEdit(ctx) //nolint:wrapcheck // FinishReport returns the editor's final result verbatim.
}

// A second description of a nonempty target overrides the first, but the
// first revision is still the base for opening the editor root.
func (b *Report) topLevel() (svn.Revnum, *pathInfo, error) {
	if err := b.paths.rewind(); err != nil {
		return 0, nil, err
	}
	info := b.paths.lookahead
	if info == nil || info.name != b.target || info.link != "" || !info.rev.IsValid() {
		return 0, nil, fmt.Errorf("%w: invalid top-level report", svn.ErrReposBadRevisionReport)
	}
	rev := info.rev
	if err := b.paths.advance(); err != nil {
		return 0, nil, err
	}
	if next := b.paths.lookahead; next != nil && next.name == b.target {
		if b.target == "" {
			return 0, nil, fmt.Errorf("%w: two top-level reports with no target", svn.ErrReposBadRevisionReport)
		}
		if err := b.paths.advance(); err != nil {
			return 0, nil, err
		}
		if !next.rev.IsValid() {
			next.depth = info.depth
		}
		info = next
	}
	return rev, info, nil
}

func (b *Report) authorizeAnchor(ctx context.Context) error {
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
	return nil
}

// fs.Root.CheckPath supplies fake_dirent's kind; compareNodes fetches IDs
// only when both entries exist and have the same kind.
// Ported from subversion/libsvn_repos/reporter.c (1.15.0): drive, fake_dirent
func (b *Report) drive(ctx context.Context, rev svn.Revnum, info *pathInfo) error {
	if err := b.authorizeAnchor(ctx); err != nil {
		return err
	}
	src, err := b.sourceRoot(ctx, rev)
	if err != nil {
		return err
	}
	from := path.Join(b.base, b.target)
	sk, err := src.CheckPath(ctx, from)
	if err != nil {
		return errctx.Wrap("check report source", err)
	}
	tk, err := b.root.CheckPath(ctx, b.dest)
	if err != nil {
		return errctx.Wrap("check report target", err)
	}
	if info.rev.IsValid() && info.link == "" && sk == svn.NodeNone {
		from = ""
	}
	if err = b.validateRoot(sk, tk); err != nil {
		return err
	}
	if err = b.editor.SetTargetRevision(ctx, b.revision); err != nil {
		return err //nolint:wrapcheck // Preserve a rejection from the target-revision callback.
	}
	dir, err := b.editor.OpenRoot(ctx, rev)
	if err != nil {
		return err //nolint:wrapcheck // The editor owns the error returned while opening the root.
	}
	entry := reportEntry{
		src: src, from: from, to: b.dest, name: b.target,
		sourceKind: sk, targetKind: tk, wc: info.depth, requested: b.depth,
	}
	if b.target == "" {
		err = b.deltaDirs(ctx, dir, &entry, info.empty)
	} else {
		err = b.updateEntry(ctx, dir, &entry, info)
	}
	if err != nil {
		return err
	}
	return dir.Close(ctx) //nolint:wrapcheck // Return the root editor callback error unchanged to FinishReport.
}

func (b *Report) validateRoot(sk, tk svn.NodeKind) error {
	if b.target != "" {
		return nil
	}
	if tk == svn.NodeNone {
		return fmt.Errorf("%w: target %q does not exist", svn.ErrFSPathSyntax, b.dest)
	}
	if sk != svn.NodeDir || tk != svn.NodeDir {
		return fmt.Errorf("%w: cannot replace a directory from within", svn.ErrFSPathSyntax)
	}
	return nil
}
