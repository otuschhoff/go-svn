package client

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	"github.com/otuschhoff/go-svn/wc"
)

// LockOptions controls Client.Lock.
type LockOptions struct {
	Comment string
	Force   bool
}

var errLockReturnedNone = errors.New("lock operation returned no lock")

// Lock locks a file in the repository and records the lock in the working copy, if any.
func (client *Client) Lock(ctx context.Context, targetValue string, options LockOptions) (*svn.Lock, error) {
	target, err := client.resolveTarget(ctx, targetValue, InfoOptions{})
	if err != nil {
		return nil, err
	}
	defer target.close()
	if target.workingInfo != nil && target.workingInfo.Kind != svn.NodeFile {
		return nil, svn.NewError(svn.ErrWCNotFile, fmt.Sprintf("The node '%s' is not a file", target.workingInfo.Path))
	}
	if err = target.reopenWritable(ctx); err != nil {
		return nil, err
	}
	var result *svn.Lock
	err = target.session.Lock(ctx, map[string]svn.Revnum{target.path: target.revision}, options.Comment, options.Force, func(_ string, lock *svn.Lock, lockErr error) error {
		result = lock
		return lockErr
	})
	if err != nil && (result == nil || !errors.Is(err, svn.ErrReposPostLockHookFailed)) {
		return nil, err
	}
	if result == nil {
		return nil, errLockReturnedNone
	}
	if target.workingCopy != nil {
		if recordErr := target.workingCopy.RecordLock(ctx, target.workingInfo.RepositoryPath, result); recordErr != nil {
			return nil, recordErr
		}
		if permErr := setNeedsLockWritable(target.workingInfo, true); permErr != nil && !errors.Is(permErr, os.ErrNotExist) {
			return result, permErr
		}
	}
	client.notify(notify.Notify{Action: notify.ActionLocked, Path: targetValue, Lock: result})
	return result, err
}

func (target *resolvedTarget) reopenWritable(ctx context.Context) error {
	if target.workingCopy == nil {
		return nil
	}
	_ = target.workingCopy.Close()
	var err error
	target.workingCopy, err = wc.Open(ctx, target.workingInfo.Path, wc.Options{Writable: true})
	return err
}

// Unlock releases the lock of a file. With force it also breaks the lock of another user.
func (client *Client) Unlock(ctx context.Context, targetValue string, force bool) error {
	target, err := client.resolveTarget(ctx, targetValue, InfoOptions{})
	if err != nil {
		return err
	}
	defer target.close()
	if err = target.reopenWritable(ctx); err != nil {
		return err
	}
	token, err := unlockToken(ctx, target, targetValue, force)
	if err != nil {
		return err
	}
	err = target.session.Unlock(ctx, map[string]string{target.path: token}, force, func(_ string, _ *svn.Lock, unlockErr error) error { return unlockErr })
	if err != nil && !errors.Is(err, svn.ErrReposPostUnlockHookFailed) {
		return err
	}
	if target.workingCopy != nil {
		if removeErr := target.workingCopy.RemoveLock(ctx, target.workingInfo.RepositoryPath); removeErr != nil {
			return removeErr
		}
		if permErr := setNeedsLockWritable(target.workingInfo, false); permErr != nil && !errors.Is(permErr, os.ErrNotExist) {
			return permErr
		}
	}
	client.notify(notify.Notify{Action: notify.ActionUnlocked, Path: targetValue})
	return err
}

// unlockToken returns the token recorded in the working copy or, for a URL, in the repository.
// Breaking a lock takes no token: the recorded one may be stale.
func unlockToken(ctx context.Context, target *resolvedTarget, targetValue string, force bool) (string, error) {
	if force {
		return "", nil
	}
	if target.workingInfo != nil {
		if lock := target.workingInfo.Lock; lock != nil && lock.Token != "" {
			return lock.Token, nil
		}
		return "", svn.NewError(svn.ErrClientMissingLockToken, fmt.Sprintf("'%s' is not locked in this working copy", targetValue))
	}
	lock, err := target.session.GetLock(ctx, target.path)
	if err != nil {
		return "", err
	}
	if lock == nil {
		return "", svn.NewError(svn.ErrRANotLocked, targetValue)
	}
	return lock.Token, nil
}

const (
	ownerWriteBit os.FileMode = 0o200
	allWriteBits  os.FileMode = 0o222
)

func setNeedsLockWritable(info *wc.Info, writable bool) error {
	if info == nil || info.Kind != svn.NodeFile || len(info.WorkingProperties[props.NeedsLock]) == 0 {
		return nil
	}
	stat, err := os.Lstat(info.Path)
	if err != nil {
		return fmt.Errorf("inspect locked file: %w", err)
	}
	if !stat.Mode().IsRegular() {
		return svn.ErrNodeUnexpectedKind
	}
	mode := stat.Mode()
	if writable {
		mode |= ownerWriteBit
	} else {
		mode &^= allWriteBits
	}
	if err = os.Chmod(info.Path, mode); err != nil {
		return fmt.Errorf("set locked file mode: %w", err)
	}
	return nil
}

// RelocatePrefix rewrites repository URLs, never the path within a repository.
func (client *Client) RelocatePrefix(ctx context.Context, target, from, to string, ignoreExternals bool) error {
	db, err := wc.Open(ctx, target, wc.Options{})
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	info, err := db.Info(ctx, target)
	if err != nil {
		return err
	}
	if info.RelativePath != "" {
		return svn.NewError(svn.ErrWCInvalidRelocation, "Cannot relocate a path that is not the root of a working copy")
	}
	if from == "" {
		from = info.URL
	}
	if !strings.HasPrefix(info.URL, from) {
		return svn.NewError(svn.ErrWCInvalidRelocation, fmt.Sprintf("'%s' is not a prefix of '%s'", from, info.URL))
	}
	suffix := strings.TrimPrefix(info.URL, info.RepositoryRoot)
	next := strings.TrimSuffix(to+strings.TrimPrefix(info.URL, from), "/")
	if !strings.HasSuffix(next, suffix) {
		return svn.NewError(svn.ErrWCInvalidRelocation, fmt.Sprintf("Invalid relocation destination: '%s' (does not point to target)", next))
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
		return err
	}
	for _, ext := range externals {
		if ext.Kind != svn.NodeDir || !filepath.IsLocal(ext.LocalPath) {
			continue
		}
		p, err := db.ExternalPath(ext.LocalPath)
		if err != nil {
			return err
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

// Relocate changes the repository root URL that the working copy records.
func (client *Client) Relocate(ctx context.Context, targetPath, repositoryRoot string) error {
	database, err := wc.Open(ctx, targetPath, wc.Options{Writable: true})
	if err != nil {
		return err
	}
	defer func() { _ = database.Close() }()
	session, _, err := ra.Open(ctx, repositoryRoot, client.Callbacks)
	if err != nil {
		return err
	}
	defer func() { _ = session.Close() }()
	uuid, err := session.UUID(ctx)
	if err != nil {
		return err
	}
	root, err := session.RepositoryRoot(ctx)
	if err != nil {
		return err
	}
	expected := repositoryRoot
	if u := redirectedURL(session); u != "" {
		expected = u
	}
	if strings.TrimSuffix(expected, "/") != root && (!strings.HasPrefix(repositoryRoot, "file://localhost/") || strings.Replace(repositoryRoot, "file://localhost/", "file:///", 1) != root) {
		return svn.NewError(svn.ErrClientInvalidRelocation, fmt.Sprintf("'%s' is not the root of the repository", repositoryRoot))
	}
	if uuid != database.RepositoryUUID() {
		return svn.NewError(svn.ErrClientInvalidRelocation, fmt.Sprintf("repository UUID %s does not match working copy UUID %s", uuid, database.RepositoryUUID()))
	}
	return database.Relocate(ctx, repositoryRoot)
}
