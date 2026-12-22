// Package ralocal implements Subversion repository access for file URLs and open local repositories.
package ralocal

import (
	"context"
	"errors"
	"maps"
	"path"
	"slices"

	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/mergeinfo"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

// AuthzFunc reports whether the session user has access to an absolute canonical
// fs path such as "/" or "/trunk/a". write=false asks for read access; recursive
// asks for access on path and everything below it. An empty path asks whether
// the user has access anywhere in the repository.
type AuthzFunc func(ctx context.Context, path string, write, recursive bool) (bool, error)

// SetAuthz restricts the session; nil (the default) disables checks. Call it
// before using the session. These checks cover reads, history, revprops,
// reports, replay, commits and locks.
func (session *Session) SetAuthz(fn AuthzFunc) { session.authz = fn }

// Ported from subversion/svnserve/serve.c (1.15.0): authz_check_access_cb_func.
func (session *Session) authzRead() func(context.Context, string) (bool, error) {
	if session.authz == nil {
		return nil
	}
	return session.canRead
}

func (session *Session) canRead(ctx context.Context, absolute string) (bool, error) {
	if session.authz == nil {
		return true, nil
	}
	return session.authz(ctx, absolute, false, false)
}

// Ported from subversion/svnserve/serve.c (1.15.0): lookup_access, must_have_access.
// Unlike libsvn_repos callbacks, command-level lookup errors count as denials.
func (session *Session) lookupRead(ctx context.Context, fullPath string) bool {
	ok, err := session.canRead(ctx, "/"+fullPath)
	return err == nil && ok
}

func (session *Session) lookupWrite(ctx context.Context, absolute string) bool {
	if session.authz == nil {
		return true
	}
	ok, err := session.authz(ctx, absolute, true, false)
	return err == nil && ok
}

func (session *Session) requireWrite(ctx context.Context, needsUsername bool) error {
	if err := session.getUsername(ctx); err != nil {
		return err
	}
	if session.authz != nil && (!session.lookupWrite(ctx, "") || needsUsername && session.repository.Username() == "") {
		return svn.ErrRANotAuthorized
	}
	return nil
}

// Ported from svnserve/serve.c: lock_many, unlock_many. Even single-target
// RA calls use the batch protocol. Only authorized paths reach hooks and FS.
func changeLocks[T any](ctx context.Context, session *Session, targets map[string]T, needsUsername bool, callback ra.LockCallback, apply func(map[string]T, ra.LockCallback) error) error {
	if err := session.requireWrite(ctx, needsUsername); err != nil {
		return err
	}
	if session.authz == nil {
		return apply(targets, callback)
	}
	type result struct {
		lock *svn.Lock
		err  error
	}
	results := make(map[string]result, len(targets))
	allowed := make(map[string]T, len(targets))
	for name, value := range targets {
		if session.lookupWrite(ctx, "/"+session.join(name)) {
			allowed[name] = value
		} else {
			results[name] = result{err: svn.ErrRANotAuthorized}
		}
	}
	err := apply(allowed, func(name string, lock *svn.Lock, err error) error {
		results[name] = result{lock, err}
		return nil
	})
	for _, name := range slices.Sorted(maps.Keys(targets)) {
		r, ok := results[name]
		if !ok {
			r.err = svn.ErrFSLockOperationFailed
		}
		itemErr := r.err
		if callback != nil {
			itemErr = callback(name, r.lock, r.err)
		}
		if itemErr != nil {
			return errors.Join(itemErr, err)
		}
	}
	return err
}

func (session *Session) readRoot(ctx context.Context, fullPath string, revision svn.Revnum) (fs.Root, svn.Revnum, error) {
	if !session.lookupRead(ctx, fullPath) {
		return nil, svn.InvalidRevnum, svn.ErrRANotAuthorized
	}
	root, resolved, err := session.repository.Root(ctx, revision)
	return root, resolved, errctx.Wrap("open revision for reading", err)
}

// GetInheritedProps returns properties of readable ancestors, starting at the repository root.
//
// Ported from subversion/libsvn_ra_local/ra_plugin.c (1.15.0): svn_ra_local__get_inherited_props.
// Ported from subversion/svnserve/serve.c (1.15.0): get_inherited_props.
// Ported from subversion/libsvn_repos/fs-wrap.c (1.15.0): svn_repos_fs_get_inherited_props.
func (session *Session) GetInheritedProps(ctx context.Context, name string, revision svn.Revnum) ([]ra.InheritedProps, error) {
	fullPath := session.join(name)
	root, _, err := session.readRoot(ctx, fullPath, revision)
	if err != nil {
		return nil, err
	}
	kind, err := root.CheckPath(ctx, fullPath)
	if err != nil {
		return nil, errctx.Wrap("check inherited property target", err)
	}
	if kind == svn.NodeNone {
		return nil, &svn.Error{Code: svn.ErrFSNotFound, Message: name}
	}
	result := make([]ra.InheritedProps, 0)
	for parent := "/" + fullPath; parent != "/"; {
		parent = path.Dir(parent)
		allowed, err := session.canRead(ctx, parent)
		if err != nil {
			return nil, err
		}
		if !allowed {
			continue
		}
		props, err := root.NodeProps(ctx, parent[1:])
		if err != nil {
			return nil, errctx.Wrap("read ancestor properties", err)
		}
		if len(props) != 0 {
			result = append(result, ra.InheritedProps{Path: parent[1:], Props: props})
		}
	}
	slices.Reverse(result)
	return result, nil
}

// GetMergeinfo returns merge tracking information for readable targets relative to this session.
//
// Ported from subversion/libsvn_ra_local/ra_plugin.c (1.15.0): svn_ra_local__get_mergeinfo.
// Ported from subversion/libsvn_repos/fs-wrap.c (1.15.0): svn_repos_fs_get_mergeinfo2.
// Ported from subversion/svnserve/serve.c (1.15.0): get_mergeinfo, mergeinfo_receiver.
func (session *Session) GetMergeinfo(ctx context.Context, paths []string, revision svn.Revnum, inheritance mergeinfo.Inheritance, descendants bool) (map[string]mergeinfo.Mergeinfo, error) {
	fullPaths := session.paths(paths)
	resolved, err := session.repository.ResolveRevision(ctx, revision)
	if err != nil {
		return nil, errctx.Wrap("resolve mergeinfo revision", err)
	}
	// Apache filters only requested targets, not returned sources or descendants.
	readable := fullPaths[:0]
	for _, target := range fullPaths {
		allowed, canReadErr := session.canRead(ctx, "/"+target)
		if canReadErr != nil {
			return nil, canReadErr
		}
		if allowed {
			readable = append(readable, target)
		}
	}
	catalog, err := session.repository.GetMergeinfo(ctx, readable, resolved, inheritance, descendants)
	if err != nil || session.base == "" {
		return catalog, errctx.Wrap("read mergeinfo", err)
	}
	result := make(map[string]mergeinfo.Mergeinfo, len(catalog))
	for target, info := range catalog {
		if relative, ok := svnpath.RelpathSkipAncestor(session.base, target); ok {
			result[relative] = info
		}
	}
	return result, nil
}

// GetLock returns the lock on a readable path, or nil if it is not locked.
//
// Ported from subversion/svnserve/serve.c (1.15.0): get_lock.
func (session *Session) GetLock(ctx context.Context, name string) (*svn.Lock, error) {
	fullPath := session.join(name)
	if !session.lookupRead(ctx, fullPath) {
		return nil, svn.ErrRANotAuthorized
	}
	lock, err := session.repository.GetLock(ctx, fullPath)
	return lock, errctx.Wrap("read repository lock", err)
}

// GetLocks returns locks on readable paths within the requested depth.
//
// Ported from subversion/libsvn_repos/fs-wrap.c (1.15.0): svn_repos_fs_get_locks2, get_locks_callback.
func (session *Session) GetLocks(ctx context.Context, name string, depth svn.Depth) (map[string]*svn.Lock, error) {
	locks, err := session.repository.GetLocks(ctx, session.join(name), depth)
	if err != nil || session.authz == nil {
		return locks, errctx.Wrap("list repository locks", err)
	}
	for target := range locks {
		allowed, err := session.authz(ctx, target, false, false)
		if err != nil {
			return nil, err
		}
		if !allowed {
			delete(locks, target)
		}
	}
	return locks, nil
}
