package svnproto

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
)

// svnserve/serve.c (1.15.0): change_rev_prop, change_rev_prop2, do_change_rev_prop.
func changeRevProp(atomic bool) func(*connection, context.Context, []rasvn.Item) error {
	return func(c *connection, ctx context.Context, params []rasvn.Item) error {
		return c.changeRevProp(ctx, params, atomic)
	}
}

func (c *connection) changeRevProp(ctx context.Context, params []rasvn.Item, atomic bool) error {
	var rev svn.Revnum
	var name string
	// ParseTuple resets missing strings to nil. Preserve present empty values.
	value, previous := []byte{}, []byte{}
	dontCare := true
	if atomic {
		if err := rasvn.ParseTuple(params, "rc(?s)(b?s)", &rev, &name, &value, &dontCare, &previous); err != nil {
			return err
		}
		if dontCare && previous != nil {
			return c.failure(svn.NewError(svn.ErrIncorrectParams, "'previous-value' and 'dont-care' cannot both be set in 'change-rev-prop2' request"))
		}
	} else if err := rasvn.ParseTuple(params, "rc?s", &rev, &name, &value); err != nil {
		return err
	}
	if err := c.mustHaveAccess(ctx, "", true, false); err != nil {
		return err
	}
	if err := repos.ValidateWriteProp(name, value); err != nil {
		return c.failure(err)
	}
	if err := c.session.ChangeRevProp(ctx, rev, name, value, previous, dontCare); err != nil {
		if errors.Is(err, svn.ErrFSPropBasevalueMismatch) {
			err = svn.NewError(svn.ErrFSPropBasevalueMismatch, fmt.Sprintf("revprop '%s' has unexpected value in filesystem", name))
		}
		return c.failure(readError(err, rev, ""))
	}
	return c.reply("w()", "success")
}

// serve.c: add_lock_tokens. ralocal checks write access on each full path.
func commitTokens(items []rasvn.Item) (map[string]string, error) {
	tokens := make(map[string]string, len(items))
	for _, item := range items {
		if item.Kind != rasvn.ListKind {
			return nil, svn.NewError(svn.ErrRASvnMalformedData, "Lock tokens aren't a list of lists")
		}
		if len(item.List) < 1 || item.List[0].Kind != rasvn.StringKind {
			return nil, svn.NewError(svn.ErrRASvnMalformedData, "Lock path isn't a string")
		}
		if len(item.List) < 2 || item.List[1].Kind != rasvn.StringKind {
			return nil, svn.NewError(svn.ErrRASvnMalformedData, "Lock token isn't a string")
		}
		name, err := readName(string(item.List[0].String))
		if err != nil {
			return nil, err
		}
		tokens[name] = string(item.List[1].String)
	}
	return tokens, nil
}

// serve.c: commit. The table replaces (rather than supplements) the legacy log.
func commitProps(log string, items []rasvn.Item) (svn.Props, error) {
	if items == nil {
		return svn.Props{props.Log: []byte(log)}, repos.ValidateWriteProp(props.Log, []byte(log))
	}
	revProps := make(svn.Props, len(items))
	for _, item := range items {
		if item.Kind != rasvn.ListKind {
			return nil, svn.ErrRASvnMalformedData
		}
		var name string
		value := []byte{}
		if err := rasvn.ParseTuple(item.List, "cs", &name, &value); err != nil {
			return nil, err
		}
		// SetUser supplies the author. CommitTxn removes svn:txn-* after pre-commit.
		if name != revPropAuthor {
			if err := repos.ValidateWriteProp(name, value); err != nil {
				return nil, err
			}
			revProps[name] = value
		}
	}
	return revProps, nil
}

type commitRequest struct {
	log       string
	locks     []rasvn.Item
	keepLocks bool
	revProps  []rasvn.Item // nil when a legacy client sent only a log message.
}

func parseCommit(params []rasvn.Item) (commitRequest, error) {
	req := commitRequest{keepLocks: true}
	if len(params) == 1 {
		return req, rasvn.ParseTuple(params, "c", &req.log)
	}
	err := rasvn.ParseTuple(params, "clb?l", &req.log, &req.locks, &req.keepLocks, &req.revProps)
	if len(params) >= 4 && req.revProps == nil {
		req.revProps = []rasvn.Item{}
	}
	return req, err
}

func (c *connection) commit(ctx context.Context, params []rasvn.Item) error {
	req, err := parseCommit(params)
	if err != nil {
		return err
	}
	if err = c.mustHaveAccess(ctx, "", true, len(req.locks) != 0); err != nil {
		return err
	}
	tokens, err := commitTokens(req.locks)
	if err != nil {
		return c.failure(err)
	}
	props, err := commitProps(req.log, req.revProps)
	if err != nil {
		return c.failure(err)
	}
	// commit_done. Keep locks in FSFS until unlock_paths runs the hooks.
	var info *ra.CommitInfo
	editor, err := c.session.GetCommitEditor(ctx, props, tokens, true, func(result *ra.CommitInfo) error {
		info = result
		return nil
	})
	if err != nil {
		return c.failure(err)
	}
	if err = c.reply("w()", "success"); err != nil {
		_ = editor.AbortEdit(context.WithoutCancel(ctx))
		return err
	}
	// DriveEditor writes the close/abort status or the editor failure itself.
	drive := &commitEditor{Editor: editor}
	if err = rasvn.DriveEditor(ctx, c.reader, c.writer, drive, false); err != nil {
		c.commandCode = failureCode(err)
		if drive.closeFailed {
			return c.readAbort()
		}
		return transportError(err)
	}
	if info == nil {
		return nil
	}
	if err = c.trivialAuthRequest(); err != nil {
		return err
	}
	if !req.keepLocks && len(tokens) != 0 {
		_ = c.session.Unlock(context.WithoutCancel(ctx), tokens, false, func(string, *svn.Lock, error) error { return nil })
	}
	return c.replyCommit(info)
}

// readAbort reads the abort-edit that acknowledges a rejected close-edit. DriveEditor drains
// only errors during the edit.
func (c *connection) readAbort() error {
	var cmd string
	var args []rasvn.Item
	if err := c.read("wl", &cmd, &args); err != nil {
		return err
	}
	if cmd != "abort-edit" {
		return svn.ErrRASvnMalformedData
	}
	return nil
}

// transportError drops editor errors, which are already sent and drained. Transport or framing
// errors instead terminate the connection.
func transportError(err error) error {
	code, ok := svn.ErrorCode(err)
	if !ok {
		return err
	}
	switch code { //nolint:exhaustive // All other codes come from the editor.
	case svn.ErrRASvnMalformedData, svn.ErrRASvnConnectionClosed, svn.ErrRASvnRequestSize, svn.ErrRASvnResponseSize:
		return err
	}
	return nil
}

func (c *connection) replyCommit(info *ra.CommitInfo) error {
	var date, author, post *string
	if !info.Date.IsZero() {
		s := svn.FormatDate(info.Date)
		date = &s
	}
	if info.Author != "" {
		author = &info.Author
	}
	if info.PostCommitError != "" {
		post = &info.PostCommitError
	}
	return c.reply("r(?c)(?c)(?c)", info.Revision, date, author, post)
}

type commitEditor struct {
	delta.Editor
	closeFailed bool
}

func (e commitEditor) OpenRoot(ctx context.Context, rev svn.Revnum) (delta.DirEditor, error) {
	d, err := e.Editor.OpenRoot(ctx, rev)
	return commitDir{d}, err
}

func (e commitEditor) AbortEdit(ctx context.Context) error {
	return e.Editor.AbortEdit(context.WithoutCancel(ctx))
}

func (e *commitEditor) CloseEdit(ctx context.Context) error {
	err := e.Editor.CloseEdit(ctx)
	e.closeFailed = err != nil
	return err
}

// libsvn_repos/commit.c: out_of_date, check_authz. Translate before
// DriveEditor writes the failure, including errors on nested batons.
func editError(err error, kind string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, svn.ErrFSOutOfDate) {
		return staleError(err, kind)
	}
	if errors.Is(err, svn.ErrAuthzUnwritable) {
		return svn.NewError(svn.ErrAuthzUnwritable, "Access denied")
	}
	if errors.Is(err, svn.ErrAuthzUnreadable) {
		return svn.NewError(svn.ErrAuthzUnreadable, "Access denied")
	}
	return err
}

func staleError(err error, kind string) error {
	path := strings.TrimPrefix(err.Error(), svn.ErrFSOutOfDate.Error()+": ")
	if stale, ok := errors.AsType[*repos.StaleNodeError](err); ok {
		path = stale.Path
		switch stale.Kind { //nolint:exhaustive // Other kinds keep the label of the edited node.
		case svn.NodeDir:
			kind = "Directory "
		case svn.NodeFile:
			kind = "File "
		}
	}
	return svn.NewError(svn.ErrFSTxnOutOfDate, fmt.Sprintf("%s'%s' is out of date", kind, path))
}

type (
	commitDir        struct{ delta.DirEditor }
	commitFileEditor struct{ delta.FileEditor }
)

func (d commitDir) AddDirectory(ctx context.Context, name string, src *delta.CopySource) (delta.DirEditor, error) {
	name, err := readName(name)
	if err != nil {
		return nil, err
	}
	child, err := d.DirEditor.AddDirectory(ctx, name, src)
	return commitDir{child}, editError(err, "Directory ")
}

func (d commitDir) OpenDirectory(ctx context.Context, name string, rev svn.Revnum) (delta.DirEditor, error) {
	name, err := readName(name)
	if err != nil {
		return nil, err
	}
	child, err := d.DirEditor.OpenDirectory(ctx, name, rev)
	return commitDir{child}, editError(err, "Directory ")
}

func (d commitDir) AddFile(ctx context.Context, name string, src *delta.CopySource) (delta.FileEditor, error) {
	name, err := readName(name)
	if err != nil {
		return nil, err
	}
	file, err := d.DirEditor.AddFile(ctx, name, src)
	return commitFileEditor{file}, editError(err, "File ")
}

func (d commitDir) OpenFile(ctx context.Context, name string, rev svn.Revnum) (delta.FileEditor, error) {
	name, err := readName(name)
	if err != nil {
		return nil, err
	}
	file, err := d.DirEditor.OpenFile(ctx, name, rev)
	return commitFileEditor{file}, editError(err, "File ")
}

func (d commitDir) DeleteEntry(ctx context.Context, name string, rev svn.Revnum) error {
	name, err := readName(name)
	if err != nil {
		return err
	}
	return editError(d.DirEditor.DeleteEntry(ctx, name, rev), "")
}

func (d commitDir) ChangeProp(ctx context.Context, name string, value []byte) error {
	if err := repos.ValidateWriteProp(name, value); err != nil {
		return err
	}
	return editError(d.DirEditor.ChangeProp(ctx, name, value), "Directory ")
}

func (f commitFileEditor) ChangeProp(ctx context.Context, name string, value []byte) error {
	if err := repos.ValidateWriteProp(name, value); err != nil {
		return err
	}
	return editError(f.FileEditor.ChangeProp(ctx, name, value), "File ")
}

func (f commitFileEditor) ApplyTextDelta(ctx context.Context, base *svn.Checksum) (delta.WindowHandler, error) {
	h, err := f.FileEditor.ApplyTextDelta(ctx, base)
	return h, editError(err, "File ")
}
