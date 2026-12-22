package client

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	"github.com/otuschhoff/go-svn/wc"
)

// LockOptions supplies a lock comment and allows stealing an existing lock with Force.
type LockOptions struct {
	Comment string
	Force   bool
}

func (target *resolvedTarget) reopenForLock(ctx context.Context) error {
	if target.workingCopy == nil {
		return nil
	}
	_ = target.workingCopy.Close()
	var err error
	target.workingCopy, err = wc.Open(ctx, target.workingInfo.Path, wc.Options{Writable: true})
	return errctx.Wrap("open working copy for lock update", err)
}

// Lock acquires a repository lock and records its token for a working copy target.
func (client *Client) Lock(ctx context.Context, targetValue string, options LockOptions) (*svn.Lock, error) {
	target, err := client.resolveTarget(ctx, targetValue, InfoOptions{})
	if err != nil {
		return nil, err
	}
	defer target.close()
	if target.workingInfo != nil && target.workingInfo.Kind != svn.NodeFile {
		return nil, errctx.Wrap("validate lock target", svn.NewError(svn.ErrWCNotFile, fmt.Sprintf("The node '%s' is not a file", target.workingInfo.Path)))
	}
	if err = target.reopenForLock(ctx); err != nil {
		return nil, err
	}
	var result *svn.Lock
	err = target.session.Lock(ctx, map[string]svn.Revnum{target.path: target.revision}, options.Comment, options.Force, func(_ string, lock *svn.Lock, lockErr error) error {
		result = lock
		return lockErr
	})
	if err != nil && (result == nil || !errors.Is(err, svn.ErrReposPostLockHookFailed)) {
		return nil, errctx.Wrap("lock repository path", err)
	}
	if result == nil {
		return nil, fmt.Errorf("lock operation returned no lock")
	}
	if target.workingCopy != nil {
		if recordErr := target.workingCopy.RecordLock(ctx, target.workingInfo.RepositoryPath, result); recordErr != nil {
			return nil, errctx.Wrap("record working copy lock", recordErr)
		}
		if permErr := setNeedsLockWritable(target.workingInfo, true); permErr != nil && !errors.Is(permErr, os.ErrNotExist) {
			return result, permErr
		}
	}
	client.notify(notify.Notify{Action: notify.ActionLocked, Path: targetValue, Lock: result})
	return result, errctx.Wrap("post-lock hook", err)
}

// Unlock releases a lock, breaking it without a matching token when force is set.
func (client *Client) Unlock(ctx context.Context, targetValue string, force bool) error {
	target, err := client.resolveTarget(ctx, targetValue, InfoOptions{})
	if err != nil {
		return err
	}
	defer target.close()
	if err = target.reopenForLock(ctx); err != nil {
		return err
	}
	token, err := target.unlockToken(ctx, targetValue, force)
	if err != nil {
		return err
	}
	err = target.session.Unlock(ctx, map[string]string{target.path: token}, force, func(_ string, _ *svn.Lock, unlockErr error) error { return unlockErr })
	if err != nil && !errors.Is(err, svn.ErrReposPostUnlockHookFailed) {
		return errctx.Wrap("unlock repository path", err)
	}
	if target.workingCopy != nil {
		if removeErr := target.workingCopy.RemoveLock(ctx, target.workingInfo.RepositoryPath); removeErr != nil {
			return errctx.Wrap("remove working copy lock", removeErr)
		}
		if permErr := setNeedsLockWritable(target.workingInfo, false); permErr != nil && !errors.Is(permErr, os.ErrNotExist) {
			return permErr
		}
	}
	client.notify(notify.Notify{Action: notify.ActionUnlocked, Path: targetValue})
	return errctx.Wrap("post-unlock hook", err)
}

func (target *resolvedTarget) unlockToken(ctx context.Context, targetValue string, force bool) (string, error) {
	info := target.workingInfo
	if info != nil && info.Lock != nil && info.Lock.Token != "" {
		return info.Lock.Token, nil
	}
	if force {
		return "", nil
	}
	if info != nil {
		return "", errctx.Wrap("find working copy lock token", svn.NewError(svn.ErrClientMissingLockToken, fmt.Sprintf("'%s' is not locked in this working copy", targetValue)))
	}
	lock, err := target.session.GetLock(ctx, target.path)
	if err != nil {
		return "", errctx.Wrap("get repository lock", err)
	}
	if lock == nil {
		return "", fmt.Errorf("%w: %s", svn.ErrRANotLocked, targetValue)
	}
	return lock.Token, nil
}

func setNeedsLockWritable(info *wc.Info, writable bool) error {
	if info == nil || info.Kind != svn.NodeFile || len(info.WorkingProperties["svn:needs-lock"]) == 0 {
		return nil
	}
	stat, err := os.Lstat(info.Path)
	if err != nil {
		return errctx.Wrap("inspect needs-lock file", err)
	}
	if !stat.Mode().IsRegular() {
		return svn.ErrNodeUnexpectedKind
	}
	mode := stat.Mode()
	if writable {
		mode |= 0o200
	} else {
		mode &^= 0o222
	}
	return errctx.Wrap("update needs-lock permissions", os.Chmod(info.Path, mode))
}

// RelocatePrefix rewrites repository URLs, never the path within a repository.
func (client *Client) RelocatePrefix(ctx context.Context, target, from, to string, ignoreExternals bool) error {
	db, err := wc.Open(ctx, target, wc.Options{})
	if err != nil {
		return errctx.Wrap("open relocation target", err)
	}
	defer func() { _ = db.Close() }()
	info, err := db.Info(ctx, target)
	if err != nil {
		return errctx.Wrap("read relocation target", err)
	}
	if info.RelativePath != "" {
		return errctx.Wrap("validate relocation", svn.NewError(svn.ErrWCInvalidRelocation, "Cannot relocate a path that is not the root of a working copy"))
	}
	if from == "" {
		from = info.URL
	}
	if !strings.HasPrefix(info.URL, from) {
		return errctx.Wrap("validate relocation", svn.NewError(svn.ErrWCInvalidRelocation, fmt.Sprintf("'%s' is not a prefix of '%s'", from, info.URL)))
	}
	suffix := strings.TrimPrefix(info.URL, info.RepositoryRoot)
	next := strings.TrimSuffix(to+strings.TrimPrefix(info.URL, from), "/")
	if !strings.HasSuffix(next, suffix) {
		return errctx.Wrap("validate relocation", svn.NewError(svn.ErrWCInvalidRelocation, fmt.Sprintf("Invalid relocation destination: '%s' (does not point to target)", next)))
	}
	root := strings.TrimSuffix(next, suffix)
	if err := client.Relocate(ctx, target, root); err != nil {
		return err
	}
	if ignoreExternals {
		return nil
	}
	return client.relocateExternals(ctx, db, info.RepositoryRoot, root)
}

func (client *Client) relocateExternals(ctx context.Context, db *wc.Database, oldRoot, root string) error {
	externals, err := db.Externals(ctx)
	if err != nil {
		return errctx.Wrap("list relocation externals", err)
	}
	for _, ext := range externals {
		if ext.Kind != svn.NodeDir || !filepath.IsLocal(ext.LocalPath) {
			continue
		}
		p, err := db.ExternalPath(ext.LocalPath)
		if err != nil {
			return errctx.Wrap("resolve external path", err)
		}
		child, err := wc.Open(ctx, p, wc.Options{})
		if err != nil {
			continue
		}
		childRoot := child.RepositoryRoot()
		match := p != db.RootPath() && child.RootPath() == p && child.RepositoryUUID() == db.RepositoryUUID() && childRoot == oldRoot
		_ = child.Close()
		if match {
			if err := client.RelocatePrefix(ctx, p, childRoot, root, false); err != nil {
				return err
			}
		}
	}
	return nil
}

// Relocate switches a working copy to a new repository root with the same UUID.
func (client *Client) Relocate(ctx context.Context, targetPath, repositoryRoot string) error {
	database, err := wc.Open(ctx, targetPath, wc.Options{Writable: true})
	if err != nil {
		return errctx.Wrap("open working copy for relocation", err)
	}
	defer func() { _ = database.Close() }()
	session, _, err := ra.Open(ctx, repositoryRoot, client.Callbacks)
	if err != nil {
		return errctx.Wrap("open relocation repository", err)
	}
	defer func() { _ = session.Close() }()
	uuid, err := session.UUID(ctx)
	if err != nil {
		return errctx.Wrap("read relocation repository UUID", err)
	}
	root, err := session.RepositoryRoot(ctx)
	if err != nil {
		return errctx.Wrap("read relocation repository root", err)
	}
	expected := repositoryRoot
	if u := redirectedURL(session); u != "" {
		expected = u
	}
	if strings.TrimSuffix(expected, "/") != root && (!strings.HasPrefix(repositoryRoot, "file://localhost/") || strings.Replace(repositoryRoot, "file://localhost/", "file:///", 1) != root) {
		return errctx.Wrap("validate relocation", svn.NewError(svn.ErrClientInvalidRelocation, fmt.Sprintf("'%s' is not the root of the repository", repositoryRoot)))
	}
	if uuid != database.RepositoryUUID() {
		return fmt.Errorf("%w: repository UUID %s does not match working copy UUID %s", svn.ErrClientInvalidRelocation, uuid, database.RepositoryUUID())
	}
	return errctx.Wrap("relocate working copy", database.Relocate(ctx, repositoryRoot))
}
