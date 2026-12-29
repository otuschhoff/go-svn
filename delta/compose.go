package delta

import (
	"context"
	"errors"

	"github.com/otuschhoff/go-svn/svn"
)

// Compose forwards edits to each non-nil editor in order. Opening a child stops
// at the first failure; operations that return only an error join all failures.
func Compose(editors ...Editor) Editor {
	nonNilCount := 0
	var single Editor
	for _, editor := range editors {
		if editor != nil {
			nonNilCount++
			single = editor
		}
	}
	switch nonNilCount {
	case 0:
		return Noop()
	case 1:
		return single
	default:
		filtered := make([]Editor, 0, nonNilCount)
		for _, editor := range editors {
			if editor != nil {
				filtered = append(filtered, editor)
			}
		}
		return &composedEditor{editors: filtered}
	}
}

func withoutCancel(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return context.WithoutCancel(ctx)
}

type (
	composedEditor  struct{ editors []Editor }
	composedDir     struct{ editors []DirEditor }
	composedFile    struct{ editors []FileEditor }
	composedWindows struct{ handlers []WindowHandler }
)

func (editor *composedEditor) SetTargetRevision(ctx context.Context, revision svn.Revnum) error {
	if editor == nil {
		return nil
	}
	ctx = nonNilContext(ctx)
	var result error
	for _, child := range editor.editors {
		result = errors.Join(result, child.SetTargetRevision(ctx, revision))
	}
	return result
}

func (editor *composedEditor) OpenRoot(ctx context.Context, revision svn.Revnum) (DirEditor, error) {
	if editor == nil {
		return noopDir{}, nil
	}
	ctx = nonNilContext(ctx)
	children := make([]DirEditor, 0, len(editor.editors))
	for i, child := range editor.editors {
		opened, err := child.OpenRoot(ctx, revision)
		if err != nil {
			abortCtx := withoutCancel(ctx)
			for _, prev := range children {
				_ = prev.Close(abortCtx)
			}
			for _, prev := range editor.editors[:i] {
				_ = prev.AbortEdit(abortCtx)
			}
			return nil, err
		}
		if opened != nil {
			children = append(children, opened)
		}
	}
	if len(children) == 0 {
		return noopDir{}, nil
	}
	return &composedDir{editors: children}, nil
}

func (editor *composedEditor) CloseEdit(ctx context.Context) error {
	if editor == nil {
		return nil
	}
	ctx = nonNilContext(ctx)
	var result error
	for _, child := range editor.editors {
		result = errors.Join(result, child.CloseEdit(ctx))
	}
	return result
}

func (editor *composedEditor) AbortEdit(ctx context.Context) error {
	if editor == nil {
		return nil
	}
	ctx = nonNilContext(ctx)
	var result error
	for _, child := range editor.editors {
		result = errors.Join(result, child.AbortEdit(ctx))
	}
	return result
}

func (directory *composedDir) DeleteEntry(ctx context.Context, path string, revision svn.Revnum) error {
	if directory == nil {
		return nil
	}
	ctx = nonNilContext(ctx)
	var result error
	for _, child := range directory.editors {
		result = errors.Join(result, child.DeleteEntry(ctx, path, revision))
	}
	return result
}

func (directory *composedDir) AddDirectory(ctx context.Context, path string, source *CopySource) (DirEditor, error) {
	ctx = nonNilContext(ctx)
	return directory.openDirs(ctx, func(child DirEditor) (DirEditor, error) { return child.AddDirectory(ctx, path, source) })
}

func (directory *composedDir) OpenDirectory(ctx context.Context, path string, revision svn.Revnum) (DirEditor, error) {
	ctx = nonNilContext(ctx)
	return directory.openDirs(ctx, func(child DirEditor) (DirEditor, error) { return child.OpenDirectory(ctx, path, revision) })
}

func (directory *composedDir) openDirs(ctx context.Context, open func(DirEditor) (DirEditor, error)) (DirEditor, error) {
	if directory == nil {
		return noopDir{}, nil
	}
	children := make([]DirEditor, 0, len(directory.editors))
	for _, child := range directory.editors {
		opened, err := open(child)
		if err != nil {
			closeCtx := withoutCancel(ctx)
			for _, prev := range children {
				_ = prev.Close(closeCtx)
			}
			return nil, err
		}
		if opened != nil {
			children = append(children, opened)
		}
	}
	if len(children) == 0 {
		return noopDir{}, nil
	}
	return &composedDir{editors: children}, nil
}

func (directory *composedDir) ChangeProp(ctx context.Context, name string, value []byte) error {
	if directory == nil {
		return nil
	}
	ctx = nonNilContext(ctx)
	var result error
	for _, child := range directory.editors {
		result = errors.Join(result, child.ChangeProp(ctx, name, value))
	}
	return result
}

func (directory *composedDir) AbsentDirectory(ctx context.Context, path string) error {
	if directory == nil {
		return nil
	}
	ctx = nonNilContext(ctx)
	var result error
	for _, child := range directory.editors {
		result = errors.Join(result, child.AbsentDirectory(ctx, path))
	}
	return result
}

func (directory *composedDir) AddFile(ctx context.Context, path string, source *CopySource) (FileEditor, error) {
	ctx = nonNilContext(ctx)
	return directory.openFiles(ctx, func(child DirEditor) (FileEditor, error) { return child.AddFile(ctx, path, source) })
}

func (directory *composedDir) OpenFile(ctx context.Context, path string, revision svn.Revnum) (FileEditor, error) {
	ctx = nonNilContext(ctx)
	return directory.openFiles(ctx, func(child DirEditor) (FileEditor, error) { return child.OpenFile(ctx, path, revision) })
}

func (directory *composedDir) openFiles(ctx context.Context, open func(DirEditor) (FileEditor, error)) (FileEditor, error) {
	if directory == nil {
		return noopFile{}, nil
	}
	children := make([]FileEditor, 0, len(directory.editors))
	for _, child := range directory.editors {
		opened, err := open(child)
		if err != nil {
			closeCtx := withoutCancel(ctx)
			for _, prev := range children {
				_ = prev.Close(closeCtx, nil)
			}
			return nil, err
		}
		if opened != nil {
			children = append(children, opened)
		}
	}
	if len(children) == 0 {
		return noopFile{}, nil
	}
	return &composedFile{editors: children}, nil
}

func (directory *composedDir) AbsentFile(ctx context.Context, path string) error {
	if directory == nil {
		return nil
	}
	ctx = nonNilContext(ctx)
	var result error
	for _, child := range directory.editors {
		result = errors.Join(result, child.AbsentFile(ctx, path))
	}
	return result
}

func (directory *composedDir) Close(ctx context.Context) error {
	if directory == nil {
		return nil
	}
	ctx = nonNilContext(ctx)
	var result error
	for _, child := range directory.editors {
		result = errors.Join(result, child.Close(ctx))
	}
	return result
}

func (file *composedFile) ApplyTextDelta(ctx context.Context, checksum *svn.Checksum) (WindowHandler, error) {
	if file == nil {
		return nil, nil
	}
	ctx = nonNilContext(ctx)
	handlers := make([]WindowHandler, 0, len(file.editors))
	for _, child := range file.editors {
		handler, err := child.ApplyTextDelta(ctx, checksum)
		if err != nil {
			for _, prev := range handlers {
				_ = prev.Close()
			}
			return nil, err
		}
		if handler != nil {
			handlers = append(handlers, handler)
		}
	}
	if len(handlers) == 0 {
		return nil, nil
	}
	return &composedWindows{handlers: handlers}, nil
}

func (file *composedFile) ChangeProp(ctx context.Context, name string, value []byte) error {
	if file == nil {
		return nil
	}
	ctx = nonNilContext(ctx)
	var result error
	for _, child := range file.editors {
		result = errors.Join(result, child.ChangeProp(ctx, name, value))
	}
	return result
}

func (file *composedFile) Close(ctx context.Context, checksum *svn.Checksum) error {
	if file == nil {
		return nil
	}
	ctx = nonNilContext(ctx)
	var result error
	for _, child := range file.editors {
		result = errors.Join(result, child.Close(ctx, checksum))
	}
	return result
}

func (windows *composedWindows) Window(window *Window) error {
	var result error
	for _, child := range windows.handlers {
		result = errors.Join(result, child.Window(window))
	}
	return result
}

func (windows *composedWindows) Close() error {
	var result error
	for _, child := range windows.handlers {
		result = errors.Join(result, child.Close())
	}
	return result
}
