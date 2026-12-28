package svnproto

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/svn"
)

func (c *connection) lockPath(ctx context.Context, name string, username bool) (string, error) {
	name, err := readName(name)
	if err != nil {
		return "", err
	}
	full, err := c.fullPath(name)
	if err != nil {
		return "", err
	}
	return name, c.mustHaveAccess(ctx, full, true, username)
}

// svnserve/serve.c: lock.
func (c *connection) lock(ctx context.Context, params []rasvn.Item) error {
	var name, comment string
	var steal bool
	var rev svn.Revnum
	if err := rasvn.ParseTuple(params, "c(?c)b(?r)", &name, &comment, &steal, &rev); err != nil {
		return err
	}
	name, err := c.lockPath(ctx, name, true)
	if err != nil {
		return err
	}
	var result *svn.Lock
	err = c.session.Lock(ctx, map[string]svn.Revnum{name: rev}, comment, steal, func(_ string, l *svn.Lock, err error) error { result = l; return err })
	if err != nil {
		return c.failure(c.lockError(ctx, name, rev, err))
	}
	if result == nil {
		return c.failure(svn.ErrFSLockOperationFailed)
	}
	return c.reply("w(l)", wireSuccess, lockItem(result).List)
}

// svnserve/serve.c: unlock.
func (c *connection) unlock(ctx context.Context, params []rasvn.Item) error {
	var name, token string
	var force bool
	if err := rasvn.ParseTuple(params, "c(?c)b", &name, &token, &force); err != nil {
		return err
	}
	name, err := c.lockPath(ctx, name, !force)
	if err != nil {
		return err
	}
	var targetErr error
	err = c.session.Unlock(ctx, map[string]string{name: token}, force, func(_ string, _ *svn.Lock, e error) error { targetErr = e; return nil })
	if err == nil {
		err = targetErr
	}
	if err != nil {
		return c.failure(c.lockError(ctx, name, svn.InvalidRevnum, err))
	}
	return c.reply("w()", wireSuccess)
}

// libsvn_fs_fs/lock.c and libsvn_fs_util: recover FSFS diagnostics from
// ralocal's portable errors. Use authorized session reads for extra details.
func (c *connection) lockError(ctx context.Context, name string, rev svn.Revnum, err error) error {
	if err == nil {
		return nil
	}
	code, ok := svn.ErrorCode(err)
	if !ok || code == svn.ErrRANotAuthorized {
		return err
	}
	full, e := c.fullPath(name)
	if e != nil {
		return err
	}
	uuid, e := c.session.UUID(ctx)
	if e != nil {
		return err
	}
	var msg string
	switch code { //nolint:exhaustive // Other errors already have the right text.
	case svn.ErrFSNoUser:
		msg = fmt.Sprintf("No username is currently associated with filesystem '%s'", uuid)
	case svn.ErrFSOutOfDate:
		if detail, ok := errors.AsType[*svn.Error](err); ok && detail != nil && detail.Code == code &&
			(strings.HasPrefix(detail.Message, "Lock failed:") || strings.HasPrefix(detail.Message, "Path '")) {
			return detail
		}
		msg = fmt.Sprintf("Lock failed: newer version of '%s' exists", full)
	case svn.ErrFSNotFile:
		return c.notFileError(ctx, name, full, uuid, rev, err)
	case svn.ErrFSBadLockToken, svn.ErrFSNoSuchLock:
		code = svn.ErrFSNoSuchLock
		msg = fmt.Sprintf("No lock on path '%s' in filesystem '%s'", full, uuid)
	case svn.ErrFSPathAlreadyLocked, svn.ErrFSLockOwnerMismatch:
		return c.lockedError(ctx, name, full, uuid, err)
	default:
		return err
	}
	return svn.NewError(code, msg)
}

func (c *connection) notFileError(ctx context.Context, name, full, uuid string, rev svn.Revnum, err error) error {
	kind, e := c.session.CheckPath(ctx, name, svn.InvalidRevnum)
	if e != nil {
		return err
	}
	if kind != svn.NodeNone {
		return svn.NewError(svn.ErrFSNotFile, fmt.Sprintf("'%s' is not a file in filesystem '%s'", full, uuid))
	}
	code := svn.ErrFSNotFound
	if rev.IsValid() {
		code = svn.ErrFSOutOfDate
	}
	return svn.NewError(code, fmt.Sprintf("Path '%s' doesn't exist in HEAD revision", full))
}

func (c *connection) lockedError(ctx context.Context, name, full, uuid string, err error) error {
	l, e := c.session.GetLock(ctx, name)
	if e != nil || l == nil {
		return err
	}
	if code, _ := svn.ErrorCode(err); code == svn.ErrFSPathAlreadyLocked {
		return svn.NewError(code, fmt.Sprintf("Path '%s' is already locked by user '%s' in filesystem '%s'", full, l.Owner, uuid))
	}
	return svn.NewError(svn.ErrFSLockOwnerMismatch, fmt.Sprintf("User '%s' is trying to use a lock owned by '%s' in filesystem '%s'", c.user, l.Owner, uuid))
}

// lockTargets holds the canonical targets of a lock-many or unlock-many command.
type lockTargets struct {
	names     []string // Canonical targets in request order.
	originals []string // Raw wire spellings in request order.
	revisions map[string]svn.Revnum
	tokens    map[string]string
}

func parseLockTargets(ctx context.Context, requests []rasvn.Item, unlock bool) (lockTargets, error) {
	targets := lockTargets{
		names:     make([]string, len(requests)),
		originals: make([]string, len(requests)),
	}
	if unlock {
		targets.tokens = make(map[string]string, len(requests))
	} else {
		targets.revisions = make(map[string]svn.Revnum, len(requests))
	}
	for i, item := range requests {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return lockTargets{}, ctxErr
		}
		if item.Kind != rasvn.ListKind {
			return lockTargets{}, svn.ErrRASvnMalformedData
		}
		var rawName, token string
		var rev svn.Revnum
		var err error
		if unlock {
			err = rasvn.ParseTuple(item.List, "c(?c)", &rawName, &token)
		} else {
			err = rasvn.ParseTuple(item.List, "c(?r)", &rawName, &rev)
		}
		if err != nil {
			return lockTargets{}, err
		}
		name, err := readName(rawName)
		if err != nil {
			return lockTargets{}, err
		}
		targets.originals[i] = rawName
		targets.names[i] = name
		if unlock {
			targets.tokens[name] = token
		} else {
			targets.revisions[name] = rev
		}
	}
	return targets, nil
}

type lockResult struct {
	lock *svn.Lock
	err  error
}

func (r lockResult) missing(unlock bool) bool {
	// Only ralocal's missing-result sentinel lacks a diagnostic of its own.
	code, _ := errors.AsType[svn.Code](r.err)
	return !unlock && r.lock == nil && r.err == nil || code == svn.ErrFSLockOperationFailed
}

// svnserve/serve.c: lock_many, unlock_many. Apply canonical targets once,
// then reply in request order, echoing the original spelling for unlock.
func (c *connection) lockMany(ctx context.Context, params []rasvn.Item, unlock bool) error {
	var comment string
	var force bool
	var requests []rasvn.Item
	var err error
	if unlock {
		err = rasvn.ParseTuple(params, "bl", &force, &requests)
	} else {
		err = rasvn.ParseTuple(params, "(?c)bl", &comment, &force, &requests)
	}
	if err != nil {
		return err
	}
	if err = c.mustHaveAccess(ctx, "", true, !unlock || !force); err != nil {
		return err
	}
	targets, err := parseLockTargets(ctx, requests, unlock)
	if err != nil {
		return err
	}
	results := make(map[string]lockResult, len(targets.names))
	record := func(name string, lock *svn.Lock, err error) error { results[name] = lockResult{lock, err}; return nil }
	if unlock {
		err = c.session.Unlock(ctx, targets.tokens, force, record)
	} else {
		err = c.session.Lock(ctx, targets.revisions, comment, force, record)
	}
	for i, name := range targets.names {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		r, ok := results[name]
		original := targets.originals[i]
		if !ok || r.missing(unlock) {
			r.err = svn.NewError(svn.ErrFSLockOperationFailed, fmt.Sprintf("No result for '%s'.", original))
		}
		r.err = c.lockError(ctx, name, targets.revisions[name], r.err)
		if e := c.replyLock(original, r, unlock); e != nil {
			return e
		}
	}
	return c.done(c.lockError(ctx, "", svn.InvalidRevnum, err))
}

func (c *connection) replyLock(name string, r lockResult, unlock bool) error {
	switch {
	case r.err != nil:
		return c.failure(r.err)
	case unlock:
		return c.reply("w(c)", wireSuccess, name)
	default:
		return c.reply("wl", wireSuccess, lockItem(r.lock).List)
	}
}
