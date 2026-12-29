package delta

import (
	"context"

	"github.com/otuschhoff/go-svn/svn"
)

func nonNilContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// Cancel checks ctx and each operation's context before forwarding the edit.
// Window callbacks check ctx alone, and AbortEdit always reaches editor (so
// rollback/cleanup runs even after ctx cancellation, intentionally refining
// Apache Subversion 1.15.0 libsvn_delta/cancel.c:abort_edit).
func Cancel(ctx context.Context, editor Editor) Editor {
	ctx = nonNilContext(ctx)
	if editor == nil {
		editor = Noop()
	}
	return &cancelEditor{ctx: ctx, editor: editor}
}

type cancelEditor struct {
	ctx    context.Context
	editor Editor
}
type cancelDir struct {
	ctx    context.Context
	editor DirEditor
}
type cancelFile struct {
	ctx    context.Context
	editor FileEditor
}
type cancelWindows struct {
	ctx     context.Context
	handler WindowHandler
}

func checkContexts(fixed, current context.Context) error {
	if fixed != nil {
		if err := fixed.Err(); err != nil {
			return err
		}
	}
	if current != nil {
		return current.Err()
	}
	return nil
}

func (wrapper *cancelEditor) SetTargetRevision(ctx context.Context, rev svn.Revnum) error {
	if wrapper == nil || wrapper.editor == nil {
		return nil
	}
	if err := checkContexts(wrapper.ctx, ctx); err != nil {
		return err
	}
	return wrapper.editor.SetTargetRevision(nonNilContext(ctx), rev)
}

func (wrapper *cancelEditor) OpenRoot(ctx context.Context, rev svn.Revnum) (DirEditor, error) {
	if wrapper == nil || wrapper.editor == nil {
		return noopDir{}, nil
	}
	if err := checkContexts(wrapper.ctx, ctx); err != nil {
		return nil, err
	}
	child, err := wrapper.editor.OpenRoot(nonNilContext(ctx), rev)
	if err != nil || child == nil {
		return nil, err
	}
	return &cancelDir{ctx: wrapper.ctx, editor: child}, nil
}

func (wrapper *cancelEditor) CloseEdit(ctx context.Context) error {
	if wrapper == nil || wrapper.editor == nil {
		return nil
	}
	if err := checkContexts(wrapper.ctx, ctx); err != nil {
		return err
	}
	return wrapper.editor.CloseEdit(nonNilContext(ctx))
}

func (wrapper *cancelEditor) AbortEdit(ctx context.Context) error {
	if wrapper == nil || wrapper.editor == nil {
		return nil
	}
	return wrapper.editor.AbortEdit(nonNilContext(ctx))
}

func (wrapper *cancelDir) DeleteEntry(ctx context.Context, path string, rev svn.Revnum) error {
	if wrapper == nil || wrapper.editor == nil {
		return nil
	}
	if err := checkContexts(wrapper.ctx, ctx); err != nil {
		return err
	}
	return wrapper.editor.DeleteEntry(nonNilContext(ctx), path, rev)
}

func (wrapper *cancelDir) AddDirectory(ctx context.Context, path string, source *CopySource) (DirEditor, error) {
	if wrapper == nil || wrapper.editor == nil {
		return noopDir{}, nil
	}
	if err := checkContexts(wrapper.ctx, ctx); err != nil {
		return nil, err
	}
	child, err := wrapper.editor.AddDirectory(nonNilContext(ctx), path, source)
	if err != nil || child == nil {
		return nil, err
	}
	return &cancelDir{ctx: wrapper.ctx, editor: child}, nil
}

func (wrapper *cancelDir) OpenDirectory(ctx context.Context, path string, rev svn.Revnum) (DirEditor, error) {
	if wrapper == nil || wrapper.editor == nil {
		return noopDir{}, nil
	}
	if err := checkContexts(wrapper.ctx, ctx); err != nil {
		return nil, err
	}
	child, err := wrapper.editor.OpenDirectory(nonNilContext(ctx), path, rev)
	if err != nil || child == nil {
		return nil, err
	}
	return &cancelDir{ctx: wrapper.ctx, editor: child}, nil
}

func (wrapper *cancelDir) ChangeProp(ctx context.Context, name string, value []byte) error {
	if wrapper == nil || wrapper.editor == nil {
		return nil
	}
	if err := checkContexts(wrapper.ctx, ctx); err != nil {
		return err
	}
	return wrapper.editor.ChangeProp(nonNilContext(ctx), name, value)
}

func (wrapper *cancelDir) AbsentDirectory(ctx context.Context, path string) error {
	if wrapper == nil || wrapper.editor == nil {
		return nil
	}
	if err := checkContexts(wrapper.ctx, ctx); err != nil {
		return err
	}
	return wrapper.editor.AbsentDirectory(nonNilContext(ctx), path)
}

func (wrapper *cancelDir) AddFile(ctx context.Context, path string, source *CopySource) (FileEditor, error) {
	if wrapper == nil || wrapper.editor == nil {
		return noopFile{}, nil
	}
	if err := checkContexts(wrapper.ctx, ctx); err != nil {
		return nil, err
	}
	child, err := wrapper.editor.AddFile(nonNilContext(ctx), path, source)
	if err != nil || child == nil {
		return nil, err
	}
	return &cancelFile{ctx: wrapper.ctx, editor: child}, nil
}

func (wrapper *cancelDir) OpenFile(ctx context.Context, path string, rev svn.Revnum) (FileEditor, error) {
	if wrapper == nil || wrapper.editor == nil {
		return noopFile{}, nil
	}
	if err := checkContexts(wrapper.ctx, ctx); err != nil {
		return nil, err
	}
	child, err := wrapper.editor.OpenFile(nonNilContext(ctx), path, rev)
	if err != nil || child == nil {
		return nil, err
	}
	return &cancelFile{ctx: wrapper.ctx, editor: child}, nil
}

func (wrapper *cancelDir) AbsentFile(ctx context.Context, path string) error {
	if wrapper == nil || wrapper.editor == nil {
		return nil
	}
	if err := checkContexts(wrapper.ctx, ctx); err != nil {
		return err
	}
	return wrapper.editor.AbsentFile(nonNilContext(ctx), path)
}

func (wrapper *cancelDir) Close(ctx context.Context) error {
	if wrapper == nil || wrapper.editor == nil {
		return nil
	}
	if err := checkContexts(wrapper.ctx, ctx); err != nil {
		return err
	}
	return wrapper.editor.Close(nonNilContext(ctx))
}

func (wrapper *cancelFile) ApplyTextDelta(ctx context.Context, checksum *svn.Checksum) (WindowHandler, error) {
	if wrapper == nil || wrapper.editor == nil {
		return nil, nil
	}
	if err := checkContexts(wrapper.ctx, ctx); err != nil {
		return nil, err
	}
	handler, err := wrapper.editor.ApplyTextDelta(nonNilContext(ctx), checksum)
	// Preserve (nil, nil): a FileEditor may return a nil WindowHandler when it
	// ignores text-delta windows (svn_delta_editor_t.apply_textdelta).
	if err != nil || handler == nil {
		return nil, err
	}
	return &cancelWindows{ctx: wrapper.ctx, handler: handler}, nil
}

func (wrapper *cancelFile) ChangeProp(ctx context.Context, name string, value []byte) error {
	if wrapper == nil || wrapper.editor == nil {
		return nil
	}
	if err := checkContexts(wrapper.ctx, ctx); err != nil {
		return err
	}
	return wrapper.editor.ChangeProp(nonNilContext(ctx), name, value)
}

func (wrapper *cancelFile) Close(ctx context.Context, checksum *svn.Checksum) error {
	if wrapper == nil || wrapper.editor == nil {
		return nil
	}
	if err := checkContexts(wrapper.ctx, ctx); err != nil {
		return err
	}
	return wrapper.editor.Close(nonNilContext(ctx), checksum)
}

func (wrapper *cancelWindows) Window(window *Window) error {
	if wrapper == nil || wrapper.handler == nil {
		return nil
	}
	if wrapper.ctx != nil {
		if err := wrapper.ctx.Err(); err != nil {
			return err
		}
	}
	return wrapper.handler.Window(window)
}

func (wrapper *cancelWindows) Close() error {
	if wrapper == nil || wrapper.handler == nil {
		return nil
	}
	if wrapper.ctx != nil {
		if err := wrapper.ctx.Err(); err != nil {
			return err
		}
	}
	return wrapper.handler.Close()
}
