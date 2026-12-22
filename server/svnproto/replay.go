package svnproto

import (
	"context"

	"github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/svn"
)

// svnserve/serve.c: replay, replay_range.
func replay(revs bool) func(*connection, context.Context, []rasvn.Item) error {
	return func(c *connection, ctx context.Context, params []rasvn.Item) error {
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
		for rev := start; rev <= end; rev++ {
			if revs {
				props, err := c.session.RevProps(ctx, rev)
				if err != nil {
					return c.readFailure(err, rev, "")
				}
				if err = c.writer.WriteTuple("wl", "revprops", propItems(props)); err != nil {
					return err
				}
			}
			// serve.c: replay_one_revision. Only abort-edit gets an acknowledgement.
			editor := rasvn.NewCompressedEditor(c.writer, c.svndiff, c.compression, nil)
			if err = c.session.Replay(ctx, rev, low, send, editor); err != nil {
				if e := editor.AbortEdit(ctx); e != nil {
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
			if err = c.writer.WriteTuple("w()", "finish-replay"); err != nil {
				return err
			}
		}
		return c.reply("w()", "success")
	}
}
