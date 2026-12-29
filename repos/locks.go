package repos

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/fsaccess"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	minPrintableASCII byte = 0x20
	asciiDEL          byte = 0x7f
	opaqueLockScheme       = "opaquelocktoken:"
	lockActionLock         = "lock"
	lockActionUnlock       = "unlock"
	hookFlagFalse          = "0"
	hookFlagTrue           = "1"
)

// libsvn_fs/fs-loader.c: svn_fs_lock_many. Printable ASCII is XML-safe.
func validateLockToken(token string) error {
	if !strings.HasPrefix(token, opaqueLockScheme) {
		return svn.NewError(svn.ErrFSBadLockToken, fmt.Sprintf("lock token URI '%s' has bad scheme; expected 'opaquelocktoken'", token))
	}
	for i := 0; i < len(token); i++ {
		if token[i] < minPrintableASCII || token[i] >= asciiDEL {
			return svn.NewError(svn.ErrFSBadLockToken, fmt.Sprintf("lock token '%s' is not ASCII or is a control character at byte %d", token, i))
		}
	}
	return nil
}

type lockTarget struct {
	name, path, token string
	revision          svn.Revnum
}

// Lock acquires a file lock, replacing an existing lock only if steal is true.
func (repository *Repository) Lock(ctx context.Context, nodePath, token, owner, comment string, expiration time.Time, steal bool) (*svn.Lock, error) {
	if repository == nil || repository.fs == nil {
		return nil, svn.ErrIncorrectParams
	}
	if invalidEditPath(nodePath) {
		return nil, svn.ErrFSPathSyntax
	}
	var lock *svn.Lock
	target := lockTarget{path: cleanCommitPath(nodePath), token: token, revision: svn.InvalidRevnum}
	err := repository.changeLocks(nonNilCoreCtx(ctx), []lockTarget{target}, owner, comment, expiration, false, steal, false, func(_ string, l *svn.Lock, err error) error { lock = l; return err })
	return lock, err
}

// Unlock releases the file lock identified by token, or breaks it when requested.
func (repository *Repository) Unlock(ctx context.Context, nodePath, token string, breakLock bool) error {
	if repository == nil || repository.fs == nil {
		return svn.ErrIncorrectParams
	}
	if invalidEditPath(nodePath) {
		return svn.ErrFSPathSyntax
	}
	target := lockTarget{path: cleanCommitPath(nodePath), token: token}
	return repository.changeLocks(nonNilCoreCtx(ctx), []lockTarget{target}, "", "", time.Time{}, true, breakLock, false, nil)
}

// LockMany locks files relative to base. WithUser overrides owner. The callback
// receives per-path results before the single post-lock hook runs.
func (repository *Repository) LockMany(ctx context.Context, base string, revisions map[string]svn.Revnum, owner, comment string, steal bool, callback ra.LockCallback) error {
	if repository == nil || repository.fs == nil {
		return svn.ErrIncorrectParams
	}
	if invalidEditPath(base) {
		return svn.ErrFSPathSyntax
	}
	ctx = nonNilCoreCtx(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	var nameStack [stackMapKeySlots]string
	names := sortedMapKeys(revisions, &nameStack)
	targets := make([]lockTarget, 0, len(names))
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		if invalidEditPath(name) {
			return svn.ErrFSPathSyntax
		}
		targets = append(targets, lockTarget{name, path.Join("/", base, name), fsaccess.NewLockToken(), revisions[name]})
	}
	return repository.changeLocks(ctx, targets, owner, comment, time.Time{}, false, steal, true, callback)
}

// UnlockMany unlocks paths relative to base, reporting post-unlock failure
// separately from the per-path callback results.
func (repository *Repository) UnlockMany(ctx context.Context, base string, tokens map[string]string, breakLock bool, callback ra.LockCallback) error {
	if repository == nil || repository.fs == nil {
		return svn.ErrIncorrectParams
	}
	if invalidEditPath(base) {
		return svn.ErrFSPathSyntax
	}
	ctx = nonNilCoreCtx(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	var nameStack [stackMapKeySlots]string
	names := sortedMapKeys(tokens, &nameStack)
	targets := make([]lockTarget, 0, len(names))
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		if invalidEditPath(name) {
			return svn.ErrFSPathSyntax
		}
		targets = append(targets, lockTarget{name: name, path: path.Join("/", base, name), token: tokens[name]})
	}
	return repository.changeLocks(ctx, targets, "", "", time.Time{}, true, breakLock, false, callback)
}

// Ported from libsvn_repos/fs-wrap.c: svn_repos_fs_{lock,unlock}_many.
func (repository *Repository) changeLocks(ctx context.Context, targets []lockTarget, user, comment string, expiration time.Time, unlock, force, checkRevision bool, callback ra.LockCallback) error {
	if repository == nil || repository.fs == nil {
		return svn.ErrIncorrectParams
	}
	if repository.user != nil {
		user = *repository.user
		ctx = fsaccess.WithUser(ctx, user)
	}
	if user == "" && (!unlock || (repository.user != nil && !force)) {
		return svn.ErrFSNoUser
	}
	action, flag := lockActionLock, hookFlagFalse
	if unlock {
		action = lockActionUnlock
	}
	if force {
		flag = hookFlagTrue
	}
	batch := lockBatch{repo: repository, user: user, comment: comment, action: action, unlock: unlock, callback: callback}
	ready := batch.prepare(ctx, targets, flag)
	// FSFS checks the username even for breaks, after pre-unlock hooks.
	if unlock && len(ready) > 0 && repository.user != nil && user == "" {
		if batch.callbackErr != nil {
			return errors.Join(svn.ErrFSNoUser, batch.callbackErr)
		}
		return svn.ErrFSNoUser
	}
	paths := batch.apply(ctx, ready, expiration, force, checkRevision)
	if len(paths) == 0 {
		return batch.callbackErr
	}
	return batch.postHook(ctx, paths)
}

// The first callback error stops reporting, but not hooks or filesystem changes.
type lockBatch struct {
	repo                  *Repository
	user, comment, action string
	unlock                bool
	callback              ra.LockCallback
	callbackErr           error
}

func (batch *lockBatch) report(name string, lock *svn.Lock, err error) {
	if batch.callbackErr != nil {
		return
	}
	if batch.callback != nil {
		batch.callbackErr = batch.callback(name, lock, err)
	} else {
		batch.callbackErr = err
	}
}

func (batch *lockBatch) prepare(ctx context.Context, targets []lockTarget, flag string) []lockTarget {
	ready := targets[:0]
	for _, target := range targets {
		if err := ctx.Err(); err != nil {
			batch.report(target.name, nil, err)
			continue
		}
		arg := batch.comment
		if batch.unlock {
			arg = target.token
		}
		output, err := batch.repo.RunHook(ctx, "pre-"+batch.action, []string{batch.repo.path, target.path, batch.user, arg, flag}, nil)
		if err != nil {
			batch.report(target.name, nil, err)
			continue
		}
		if !batch.unlock {
			// hooks.c returns buf->data as a C string without trimming whitespace.
			if token, _, _ := strings.Cut(output, "\x00"); token != "" {
				if tokenErr := validateLockToken(token); tokenErr != nil {
					batch.report(target.name, nil, tokenErr)
					continue
				}
				target.token = token
			}
		}
		ready = append(ready, target)
	}
	return ready
}

func (batch *lockBatch) apply(ctx context.Context, ready []lockTarget, expiration time.Time, force, checkRevision bool) []byte {
	if len(ready) == 0 {
		return nil
	}
	if bl, ok := batch.repo.fs.(fs.BatchLocker); ok && len(ready) > 1 {
		return batch.applyCoalesced(ctx, bl, ready, expiration, force, checkRevision)
	}
	var paths []byte
	for _, target := range ready {
		if err := ctx.Err(); err != nil {
			batch.report(target.name, nil, err)
			continue
		}
		lock, err := batch.applyTarget(ctx, target, expiration, force, checkRevision)
		if err == nil {
			paths = append(paths, target.path...)
			paths = append(paths, '\n')
		}
		batch.report(target.name, lock, err)
	}
	return paths
}

func (batch *lockBatch) applyCoalesced(ctx context.Context, bl fs.BatchLocker, ready []lockTarget, expiration time.Time, force, checkRevision bool) []byte {
	var paths []byte
	if batch.unlock {
		ut := make([]fs.BatchUnlockTarget, len(ready))
		for i, t := range ready {
			ut[i] = fs.BatchUnlockTarget{Path: t.path, Token: t.token}
		}
		errs, fatalErr := bl.UnlockBatch(ctx, ut, force)
		if fatalErr != nil {
			for _, t := range ready {
				batch.report(t.name, nil, fatalErr)
			}
			return nil
		}
		for i, t := range ready {
			if errs[i] == nil {
				paths = append(paths, t.path...)
				paths = append(paths, '\n')
			}
			batch.report(t.name, nil, errs[i])
		}
		return paths
	}
	inherited, _ := fsaccess.GetLockTarget(ctx)
	lt := make([]fs.BatchLockTarget, len(ready))
	for i, t := range ready {
		lt[i] = fs.BatchLockTarget{
			Path:          t.path,
			Token:         t.token,
			Revision:      t.revision,
			CheckRevision: checkRevision,
			DAVComment:    inherited.DAVComment,
		}
	}
	results, fatalErr := bl.LockBatch(ctx, lt, batch.user, batch.comment, expiration, force)
	if fatalErr != nil {
		for _, t := range ready {
			batch.report(t.name, nil, fatalErr)
		}
		return nil
	}
	for i, t := range ready {
		if results[i].Err == nil {
			paths = append(paths, t.path...)
			paths = append(paths, '\n')
		}
		batch.report(t.name, results[i].Lock, results[i].Err)
	}
	return paths
}

func (batch *lockBatch) applyTarget(ctx context.Context, target lockTarget, expiration time.Time, force, checkRevision bool) (*svn.Lock, error) {
	if batch.unlock {
		return nil, batch.repo.fs.Unlock(ctx, target.path, target.token, force)
	}
	if checkRevision {
		ctx = fsaccess.WithLockTarget(ctx, fsaccess.LockTarget{Revision: target.revision})
	}
	return batch.repo.fs.Lock(ctx, target.path, target.token, batch.user, batch.comment, expiration, force)
}

func (batch *lockBatch) postHook(ctx context.Context, paths []byte) error {
	postCtx, cancelPost := postHookContext(ctx)
	defer cancelPost()
	_, err := batch.repo.RunHook(postCtx, "post-"+batch.action, []string{batch.repo.path, batch.user}, paths)
	if err == nil {
		return batch.callbackErr
	}
	if batch.unlock {
		err = svn.Wrap(svn.ErrReposPostUnlockHookFailed, "Unlock succeeded, but post-unlock hook failed", err)
	} else {
		err = svn.Wrap(svn.ErrReposPostLockHookFailed, "Locking succeeded, but post-lock hook failed", err)
	}
	if batch.callbackErr != nil {
		return errors.Join(err, batch.callbackErr)
	}
	return err
}
