package svnproto

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
)

// svnserve/serve.c (1.15.0): change_rev_prop, change_rev_prop2, do_change_rev_prop.
func changeRevProp(atomic bool) func(*connection, context.Context, []rasvn.Item) error {
	return func(c *connection, ctx context.Context, params []rasvn.Item) error {
		var rev svn.Revnum
		var name string
		// ParseTuple resets missing strings to nil. Preserve present empty values.
		value, previous := []byte{}, []byte{}
		dontCare := true
		var err error
		if atomic {
			err = rasvn.ParseTuple(params, "rc(?s)(b?s)", &rev, &name, &value, &dontCare, &previous)
		} else {
			err = rasvn.ParseTuple(params, "rc?s", &rev, &name, &value)
		}
		if err != nil {
			return errctx.Wrap("parse change-rev-prop", err)
		}
		if atomic && dontCare && previous != nil {
			return c.failure(svn.NewError(svn.ErrIncorrectParams, "'previous-value' and 'dont-care' cannot both be set in 'change-rev-prop2' request"))
		}
		return c.changeRevProp(ctx, rev, name, value, previous, dontCare)
	}
}

func (c *connection) changeRevProp(ctx context.Context, rev svn.Revnum, name string, value, previous []byte, dontCare bool) error {
	if err := c.mustHaveAccess(ctx, "", true, false); err != nil {
		return err
	}
	if err := repos.ValidateWriteProp(name, value); err != nil {
		return c.failure(err)
	}
	err := c.session.ChangeRevProp(ctx, rev, name, value, previous, dontCare)
	if err == nil {
		return c.reply("w()", "success")
	}
	if errors.Is(err, svn.ErrFSPropBasevalueMismatch) {
		err = svn.NewError(svn.ErrFSPropBasevalueMismatch, fmt.Sprintf("revprop '%s' has unexpected value in filesystem", name))
	}
	return c.failure(readError(err, rev, ""))
}

// serve.c: add_lock_tokens. ralocal checks write access on each full path.
func commitTokens(items []rasvn.Item) (map[string]string, error) {
	tokens := make(map[string]string, len(items))
	for _, item := range items {
		if item.Kind != rasvn.ListKind {
			return nil, &svn.Error{Code: svn.ErrRASvnMalformedData, Message: "Lock tokens aren't a list of lists"}
		}
		if len(item.List) < 1 || item.List[0].Kind != rasvn.StringKind {
			return nil, &svn.Error{Code: svn.ErrRASvnMalformedData, Message: "Lock path isn't a string"}
		}
		if len(item.List) < 2 || item.List[1].Kind != rasvn.StringKind {
			return nil, &svn.Error{Code: svn.ErrRASvnMalformedData, Message: "Lock token isn't a string"}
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
		return svn.Props{"svn:log": []byte(log)}, errctx.Wrap("validate commit log", repos.ValidateWriteProp("svn:log", []byte(log)))
	}
	props := make(svn.Props, len(items))
	for _, item := range items {
		if item.Kind != rasvn.ListKind {
			return nil, svn.ErrRASvnMalformedData
		}
		var name string
		value := []byte{}
		if err := rasvn.ParseTuple(item.List, "cs", &name, &value); err != nil {
			return nil, errctx.Wrap("parse commit property", err)
		}
		// SetUser supplies the author. CommitTxn removes svn:txn-* after pre-commit.
		if name != "svn:author" {
			if err := repos.ValidateWriteProp(name, value); err != nil {
				return nil, errctx.Wrap("validate commit property", err)
			}
			props[name] = value
		}
	}
	return props, nil
}

func (c *connection) commit(ctx context.Context, params []rasvn.Item) error {
	var log string
	var locks, table []rasvn.Item
	keep := true
	var err error
	if len(params) == 1 {
		err = rasvn.ParseTuple(params, "c", &log)
	} else {
		err = rasvn.ParseTuple(params, "clb?l", &log, &locks, &keep, &table)
	}
	if err != nil {
		return errctx.Wrap("parse commit", err)
	}
	if err = c.mustHaveAccess(ctx, "", true, len(locks) != 0); err != nil {
		return err
	}
	tokens, err := commitTokens(locks)
	if err != nil {
		return c.failure(err)
	}
	if len(params) >= 4 && table == nil {
		table = []rasvn.Item{}
	}
	props, err := commitProps(log, table)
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
	if err := c.reply("w()", "success"); err != nil {
		_ = editor.AbortEdit(context.WithoutCancel(ctx))
		return err
	}
	// DriveEditor writes the close/abort status or the editor failure itself.
	drive := &commitEditor{Editor: editor}
	if err := rasvn.DriveEditor(ctx, c.reader, c.writer, drive, false); err != nil {
		return c.commitDriveError(err, drive.closeFailed)
	}
	if info == nil {
		return nil
	}
	if err := c.trivialAuthRequest(); err != nil {
		return err
	}
	if !keep && len(tokens) != 0 {
		_ = c.session.Unlock(ctx, tokens, false, func(string, *svn.Lock, error) error { return nil })
	}
	return c.commitInfo(info)
}

func (c *connection) commitDriveError(err error, closeFailed bool) error {
	c.commandCode = failureCode(err)
	if closeFailed {
		// DriveEditor drains errors during the edit, but not a rejected
		// close-edit. The sender still acknowledges it with abort-edit.
		var cmd string
		var args []rasvn.Item
		if readErr := c.read("wl", &cmd, &args); readErr != nil {
			return readErr
		}
		if cmd != "abort-edit" {
			return svn.ErrRASvnMalformedData
		}
		return nil
	}
	// Editor errors are already sent and drained. Transport or framing
	// errors instead terminate the connection.
	code, ok := svn.ErrorCode(err)
	if !ok {
		return err
	}
	switch code { //nolint:exhaustive // only connection and framing failures end a drained editor drive
	case svn.ErrRASvnMalformedData, svn.ErrRASvnConnectionClosed, svn.ErrRASvnRequestSize, svn.ErrRASvnResponseSize:
		return err
	}
	return nil
}

func (c *connection) commitInfo(info *ra.CommitInfo) error {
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
	return commitDir{d}, errctx.Wrap("open commit root", err)
}

func (e commitEditor) AbortEdit(ctx context.Context) error {
	return errctx.Wrap("abort commit", e.Editor.AbortEdit(context.WithoutCancel(ctx)))
}

func (e *commitEditor) CloseEdit(ctx context.Context) error {
	err := e.Editor.CloseEdit(ctx)
	e.closeFailed = err != nil
	return errctx.Wrap("close commit", err)
}

// libsvn_repos/commit.c: out_of_date, check_authz. Translate before
// DriveEditor writes the failure, including errors on nested batons.
func editError(err error, kind string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, svn.ErrFSOutOfDate) {
		var path string
		if stale, ok := errors.AsType[*repos.StaleNodeError](err); ok {
			path = stale.Path
			switch stale.Kind {
			case svn.NodeDir:
				kind = "Directory "
			case svn.NodeFile:
				kind = "File "
			case svn.NodeNone, svn.NodeUnknown, svn.NodeSymlink:
				// Keep the operation's kind when FSFS cannot refine it.
			}
		} else {
			path = strings.TrimPrefix(err.Error(), svn.ErrFSOutOfDate.Error()+": ")
		}
		return &svn.Error{Code: svn.ErrFSTxnOutOfDate, Message: fmt.Sprintf("%s'%s' is out of date", kind, path)}
	}
	if errors.Is(err, svn.ErrAuthzUnwritable) {
		return fmt.Errorf("%w", svn.NewError(svn.ErrAuthzUnwritable, "Access denied"))
	}
	if errors.Is(err, svn.ErrAuthzUnreadable) {
		return fmt.Errorf("%w", svn.NewError(svn.ErrAuthzUnreadable, "Access denied"))
	}
	return err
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
		return errctx.Wrap("validate directory property", err)
	}
	return editError(d.DirEditor.ChangeProp(ctx, name, value), "Directory ")
}

func (f commitFileEditor) ChangeProp(ctx context.Context, name string, value []byte) error {
	if err := repos.ValidateWriteProp(name, value); err != nil {
		return errctx.Wrap("validate file property", err)
	}
	return editError(f.FileEditor.ChangeProp(ctx, name, value), "File ")
}

func (f commitFileEditor) ApplyTextDelta(ctx context.Context, base *svn.Checksum) (delta.WindowHandler, error) {
	h, err := f.FileEditor.ApplyTextDelta(ctx, base)
	return h, editError(err, "File ")
}
