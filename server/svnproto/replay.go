package svnproto

import (
	"context"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/editcleanup"
	"github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/svn"
)

// svnserve/serve.c: replay, replay_range.
func (c *connection) replay(ctx context.Context, params []rasvn.Item, revs bool) error {
	var start, end, low svn.Revnum
	var send bool
	var err error
	if revs {
		err = rasvn.ParseTuple(params, "rrrb", &start, &end, &low, &send)
	} else {
		err = rasvn.ParseTuple(params, "rrb", &start, &low, &send)
		end = start
	}
	if err != nil {
		return err
	}
	if err = c.trivialAuthRequest(); err != nil {
		return err
	}
	// Match svnserve/serve.c:replay_range: an empty range (start > end) succeeds with 0 replays.
	if start <= end {
		for rev := start; ; rev++ {
			if err = ctx.Err(); err != nil {
				return err
			}
			if ok, err := c.replayRevision(ctx, rev, low, send, revs); err != nil || !ok {
				return err
			}
			if rev == end {
				break
			}
		}
	}
	return c.reply("w()", wireSuccess)
}

// replayRevision reports false after telling the client about a repository failure, which ends
// the command but not the connection.
func (c *connection) replayRevision(ctx context.Context, rev, low svn.Revnum, send, revProps bool) (bool, error) {
	if revProps {
		props, err := c.session.RevProps(ctx, rev)
		if err != nil {
			return false, c.readFailure(err, rev, "")
		}
		if err = c.writer.WriteTuple("wl", wireRevProps, propItems(props)); err != nil {
			return false, err
		}
	}
	// serve.c: replay_one_revision. Only abort-edit gets an acknowledgement.
	editor := rasvn.NewCompressedEditor(c.writer, c.svndiff, c.compression, nil)
	if err := c.session.Replay(ctx, rev, low, send, editor); err != nil {
		return false, c.abortReplay(ctx, editor, rev, err)
	}
	return true, c.writer.WriteTuple("w()", wireFinishReplay)
}

func (c *connection) abortReplay(ctx context.Context, editor delta.Editor, rev svn.Revnum, err error) error {
	if e := editcleanup.Abort(ctx, editor); e != nil {
		return e
	}
	if e := c.writer.Flush(); e != nil {
		return e
	}
	// serve.c:3491 clears abort_edit errors, but marshal.c:1960
	// still terminates a connection that exceeded its I/O budget.
	if e := (&editPeer{c: c}).readStatus(); requestLimitExceeded(e) {
		return e
	}
	return c.readFailure(err, rev, "")
}
