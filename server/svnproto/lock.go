package svnproto

import (
	"context"
	"errors"
	"fmt"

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
	return c.reply("w(l)", "success", lockItem(result).List)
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
	return c.reply("w()", "success")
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
	switch code {
	case svn.ErrFSNoUser:
		msg = fmt.Sprintf("No username is currently associated with filesystem '%s'", uuid)
	case svn.ErrFSOutOfDate:
		var detail *svn.Error
		if errors.As(err, &detail) && detail.Code == code {
			return detail
		}
		msg = fmt.Sprintf("Lock failed: newer version of '%s' exists", full)
	case svn.ErrFSNotFile:
		kind, e := c.session.CheckPath(ctx, name, svn.InvalidRevnum)
		if e != nil {
			return err
		}
		if kind == svn.NodeNone {
			code = svn.ErrFSNotFound
			if rev.IsValid() {
				code = svn.ErrFSOutOfDate
			}
			msg = fmt.Sprintf("Path '%s' doesn't exist in HEAD revision", full)
		} else {
			msg = fmt.Sprintf("'%s' is not a file in filesystem '%s'", full, uuid)
		}
	case svn.ErrFSBadLockToken:
		var svnErr *svn.Error
		if errors.As(err, &svnErr) {
			return err
		}
		fallthrough
	case svn.ErrFSNoSuchLock:
		code = svn.ErrFSNoSuchLock
		msg = fmt.Sprintf("No lock on path '%s' in filesystem '%s'", full, uuid)
	case svn.ErrFSPathAlreadyLocked, svn.ErrFSLockOwnerMismatch:
		l, e := c.session.GetLock(ctx, name)
		if e != nil || l == nil {
			return err
		}
		if code == svn.ErrFSPathAlreadyLocked {
			msg = fmt.Sprintf("Path '%s' is already locked by user '%s' in filesystem '%s'", full, l.Owner, uuid)
		} else {
			msg = fmt.Sprintf("User '%s' is trying to use a lock owned by '%s' in filesystem '%s'", c.user, l.Owner, uuid)
		}
	default:
		return err
	}
	return svn.NewError(code, msg)
}

// svnserve/serve.c: lock_many, unlock_many. Apply canonical targets once,
// then reply in request order, echoing the original spelling for unlock.
func lockMany(unlock bool) func(*connection, context.Context, []rasvn.Item) error {
	return func(c *connection, ctx context.Context, params []rasvn.Item) error {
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
		names := make([]string, len(requests))
		revisions := map[string]svn.Revnum{}
		tokens := map[string]string{}
		for i, item := range requests {
			if item.Kind != rasvn.ListKind {
				return svn.ErrRASvnMalformedData
			}
			var name, token string
			var rev svn.Revnum
			if unlock {
				err = rasvn.ParseTuple(item.List, "c(?c)", &name, &token)
			} else {
				err = rasvn.ParseTuple(item.List, "c(?r)", &name, &rev)
			}
			if err != nil {
				return err
			}
			name, err = readName(name)
			if err != nil {
				return err
			}
			names[i] = name
			if unlock {
				tokens[name] = token
			} else {
				revisions[name] = rev
			}
		}
		type result struct {
			lock *svn.Lock
			err  error
		}
		results := make(map[string]result, len(names))
		record := func(name string, lock *svn.Lock, err error) error { results[name] = result{lock, err}; return nil }
		if unlock {
			err = c.session.Unlock(ctx, tokens, force, record)
		} else {
			err = c.session.Lock(ctx, revisions, comment, force, record)
		}
		for i, name := range names {
			r, ok := results[name]
			original := string(requests[i].List[0].String)
			// Only ralocal's missing-result sentinel lacks a diagnostic of its own.
			code, _ := errors.AsType[svn.Code](r.err)
			if !ok || (!unlock && r.lock == nil && r.err == nil) || code == svn.ErrFSLockOperationFailed {
				r.err = svn.NewError(svn.ErrFSLockOperationFailed, fmt.Sprintf("No result for '%s'.", original))
			}
			var e error
			switch {
			case r.err != nil:
				e = c.failure(c.lockError(ctx, name, revisions[name], r.err))
			case unlock:
				e = c.reply("w(c)", "success", original)
			default:
				e = c.reply("wl", "success", lockItem(r.lock).List)
			}
			if e != nil {
				return e
			}
		}
		return c.done(c.lockError(ctx, "", svn.InvalidRevnum, err))
	}
}
