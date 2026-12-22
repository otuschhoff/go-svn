package repos

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/internal/fsaccess"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

// libsvn_fs/fs-loader.c: svn_fs_lock_many. Printable ASCII is XML-safe.
func validateLockToken(token string) error {
	if !strings.HasPrefix(token, "opaquelocktoken:") {
		return fmt.Errorf("%w: lock token URI '%s' has bad scheme; expected 'opaquelocktoken'", svn.ErrFSBadLockToken, token)
	}
	for i := 0; i < len(token); i++ {
		if token[i] < 32 || token[i] >= 127 {
			return fmt.Errorf("%w: lock token '%s' is not ASCII or is a control character at byte %d", svn.ErrFSBadLockToken, token, i)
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
	var lock *svn.Lock
	target := lockTarget{path: "/" + strings.TrimPrefix(nodePath, "/"), token: token, revision: svn.InvalidRevnum}
	err := repository.changeLocks(ctx, []lockTarget{target}, owner, comment, expiration, false, steal, false, func(_ string, l *svn.Lock, err error) error { lock = l; return err })
	return lock, err
}

// Unlock releases the file lock identified by token, or breaks it when requested.
func (repository *Repository) Unlock(ctx context.Context, nodePath, token string, breakLock bool) error {
	target := lockTarget{path: "/" + strings.TrimPrefix(nodePath, "/"), token: token}
	return repository.changeLocks(ctx, []lockTarget{target}, "", "", time.Time{}, true, breakLock, false, nil)
}

// LockMany locks files relative to base. WithUser overrides owner. The callback
// receives per-path results before the single post-lock hook runs.
func (repository *Repository) LockMany(ctx context.Context, base string, revisions map[string]svn.Revnum, owner, comment string, steal bool, callback ra.LockCallback) error {
	targets := make([]lockTarget, 0, len(revisions))
	for _, name := range slices.Sorted(maps.Keys(revisions)) {
		if invalidEditPath(base) || invalidEditPath(name) {
			return svn.ErrFSPathSyntax
		}
		targets = append(targets, lockTarget{name, path.Join("/", base, name), fsaccess.NewLockToken(), revisions[name]})
	}
	return repository.changeLocks(ctx, targets, owner, comment, time.Time{}, false, steal, true, callback)
}

// UnlockMany unlocks paths relative to base, reporting post-unlock failure
// separately from the per-path callback results.
func (repository *Repository) UnlockMany(ctx context.Context, base string, tokens map[string]string, breakLock bool, callback ra.LockCallback) error {
	targets := make([]lockTarget, 0, len(tokens))
	for _, name := range slices.Sorted(maps.Keys(tokens)) {
		if invalidEditPath(base) || invalidEditPath(name) {
			return svn.ErrFSPathSyntax
		}
		targets = append(targets, lockTarget{name: name, path: path.Join("/", base, name), token: tokens[name]})
	}
	return repository.changeLocks(ctx, targets, "", "", time.Time{}, true, breakLock, false, callback)
}

// Ported from libsvn_repos/fs-wrap.c: svn_repos_fs_{lock,unlock}_many.
func (repository *Repository) changeLocks(ctx context.Context, targets []lockTarget, user, comment string, expiration time.Time, unlock, force, checkRevision bool, callback ra.LockCallback) error {
	if repository.user != nil {
		user = *repository.user
		ctx = fsaccess.WithUser(ctx, user)
	}
	if user == "" && (!unlock || (repository.user != nil && !force)) {
		return svn.ErrFSNoUser
	}
	action, flag := "lock", "0"
	if unlock {
		action = "unlock"
	}
	if force {
		flag = "1"
	}
	batch := lockBatch{Repository: repository, user: user, comment: comment, action: action, unlock: unlock, callback: callback}
	ready := batch.prepare(ctx, targets, flag)
	// FSFS checks the username even for breaks, after pre-unlock hooks.
	if unlock && len(ready) > 0 && repository.user != nil && user == "" {
		if batch.callbackErr != nil {
			return errors.Join(svn.ErrFSNoUser, batch.callbackErr)
		}
		return svn.ErrFSNoUser
	}
	paths := batch.apply(ctx, ready, expiration, force, checkRevision)
	if paths == "" {
		return batch.callbackErr
	}
	return batch.postHook(ctx, paths)
}

// The first callback error stops reporting, but not hooks or filesystem changes.
type lockBatch struct {
	*Repository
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
		arg := batch.comment
		if batch.unlock {
			arg = target.token
		}
		output, err := batch.RunHook(ctx, "pre-"+batch.action, []string{batch.path, target.path, batch.user, arg, flag}, nil)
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

func (batch *lockBatch) apply(ctx context.Context, ready []lockTarget, expiration time.Time, force, checkRevision bool) string {
	var paths strings.Builder
	for _, target := range ready {
		var lock *svn.Lock
		var err error
		if batch.unlock {
			err = batch.fs.Unlock(ctx, target.path, target.token, force)
		} else {
			if checkRevision {
				err = batch.checkLockTarget(ctx, target)
			}
			if err == nil {
				lock, err = batch.fs.Lock(ctx, target.path, target.token, batch.user, batch.comment, expiration, force)
			}
		}
		if err == nil {
			paths.WriteString(target.path)
			paths.WriteByte('\n')
		}
		batch.report(target.name, lock, err)
	}
	return paths.String()
}

func (batch *lockBatch) postHook(ctx context.Context, paths string) error {
	postCtx, cancelPost := postHookContext(ctx)
	defer cancelPost()
	_, err := batch.RunHook(postCtx, "post-"+batch.action, []string{batch.path, batch.user}, []byte(paths))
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

func (repository *Repository) checkLockTarget(ctx context.Context, target lockTarget) error {
	root, _, err := repository.Root(ctx, svn.InvalidRevnum)
	if err != nil {
		return err
	}
	kind, err := root.CheckPath(ctx, target.path)
	if err != nil {
		return errctx.Wrap("check lock target", err)
	}
	if kind != svn.NodeFile {
		return fmt.Errorf("%w: %s", svn.ErrFSNotFile, target.name)
	}
	if target.revision.IsValid() {
		created, err := root.NodeCreatedRevision(ctx, target.path)
		if err != nil {
			return errctx.Wrap("read lock target revision", err)
		}
		if created > target.revision {
			return fmt.Errorf("%w: %s", svn.ErrFSOutOfDate, target.name)
		}
	}
	return nil
}
