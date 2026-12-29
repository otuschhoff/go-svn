package delta

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/otuschhoff/go-svn/svn"
)

const hexDigits = "0123456789abcdef"

// sanitizeTraceToken escapes ASCII control characters (0x00..0x1f and 0x7f)
// so untrusted paths or property names cannot inject newlines, carriage
// returns, or terminal escape sequences into line-oriented trace output,
// returning normal printable strings unchanged with zero allocations.
func sanitizeTraceToken(s string) string {
	firstCtl := -1
	for i := range len(s) {
		if s[i] < 0x20 || s[i] == 0x7f {
			firstCtl = i
			break
		}
	}
	if firstCtl < 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 4)
	b.WriteString(s[:firstCtl])
	for i := firstCtl; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c == 0x7f {
			b.WriteByte('\\')
			b.WriteByte('x')
			b.WriteByte(hexDigits[c>>4])
			b.WriteByte(hexDigits[c&0x0f])
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

// Trace logs each operation to writer before forwarding it to editor.
// Control characters in paths and property names are hex-escaped to prevent
// line/ANSI log injection, and logging failures do not affect the edit.
func Trace(writer io.Writer, editor Editor) Editor {
	if writer == nil {
		writer = io.Discard
	}
	if editor == nil {
		editor = Noop()
	}
	return &traceEditor{trace: &traceWriter{writer: writer}, editor: editor}
}

type traceWriter struct {
	sync.Mutex
	writer io.Writer
}

func (trace *traceWriter) log(format string, args ...any) {
	if trace == nil || trace.writer == nil {
		return
	}
	trace.Lock()
	defer trace.Unlock()
	_, _ = fmt.Fprintf(trace.writer, format, args...)
}

type traceEditor struct {
	trace  *traceWriter
	editor Editor
}
type traceDir struct {
	trace  *traceWriter
	editor DirEditor
}
type traceFile struct {
	trace  *traceWriter
	editor FileEditor
}
type traceWindows struct {
	trace   *traceWriter
	handler WindowHandler
}

func (wrapper *traceEditor) SetTargetRevision(ctx context.Context, rev svn.Revnum) error {
	if wrapper == nil || wrapper.editor == nil {
		return nil
	}
	wrapper.trace.log("set-target-revision %d\n", rev)
	return wrapper.editor.SetTargetRevision(nonNilContext(ctx), rev)
}

func (wrapper *traceEditor) OpenRoot(ctx context.Context, rev svn.Revnum) (DirEditor, error) {
	if wrapper == nil || wrapper.editor == nil {
		return noopDir{}, nil
	}
	wrapper.trace.log("open-root %d\n", rev)
	child, err := wrapper.editor.OpenRoot(nonNilContext(ctx), rev)
	if err != nil || child == nil {
		return nil, err
	}
	return &traceDir{trace: wrapper.trace, editor: child}, nil
}

func (wrapper *traceEditor) CloseEdit(ctx context.Context) error {
	if wrapper == nil || wrapper.editor == nil {
		return nil
	}
	wrapper.trace.log("close-edit\n")
	return wrapper.editor.CloseEdit(nonNilContext(ctx))
}

func (wrapper *traceEditor) AbortEdit(ctx context.Context) error {
	if wrapper == nil || wrapper.editor == nil {
		return nil
	}
	wrapper.trace.log("abort-edit\n")
	return wrapper.editor.AbortEdit(nonNilContext(ctx))
}

func (wrapper *traceDir) DeleteEntry(ctx context.Context, path string, rev svn.Revnum) error {
	if wrapper == nil || wrapper.editor == nil {
		return nil
	}
	wrapper.trace.log("delete-entry %s %d\n", sanitizeTraceToken(path), rev)
	return wrapper.editor.DeleteEntry(nonNilContext(ctx), path, rev)
}

func (wrapper *traceDir) AddDirectory(ctx context.Context, path string, source *CopySource) (DirEditor, error) {
	if wrapper == nil || wrapper.editor == nil {
		return noopDir{}, nil
	}
	wrapper.trace.log("add-directory %s\n", sanitizeTraceToken(path))
	child, err := wrapper.editor.AddDirectory(nonNilContext(ctx), path, source)
	if err != nil || child == nil {
		return nil, err
	}
	return &traceDir{trace: wrapper.trace, editor: child}, nil
}

func (wrapper *traceDir) OpenDirectory(ctx context.Context, path string, rev svn.Revnum) (DirEditor, error) {
	if wrapper == nil || wrapper.editor == nil {
		return noopDir{}, nil
	}
	wrapper.trace.log("open-directory %s %d\n", sanitizeTraceToken(path), rev)
	child, err := wrapper.editor.OpenDirectory(nonNilContext(ctx), path, rev)
	if err != nil || child == nil {
		return nil, err
	}
	return &traceDir{trace: wrapper.trace, editor: child}, nil
}

func (wrapper *traceDir) ChangeProp(ctx context.Context, name string, value []byte) error {
	if wrapper == nil || wrapper.editor == nil {
		return nil
	}
	wrapper.trace.log("change-dir-prop %s %d\n", sanitizeTraceToken(name), len(value))
	return wrapper.editor.ChangeProp(nonNilContext(ctx), name, value)
}

func (wrapper *traceDir) AbsentDirectory(ctx context.Context, path string) error {
	if wrapper == nil || wrapper.editor == nil {
		return nil
	}
	wrapper.trace.log("absent-directory %s\n", sanitizeTraceToken(path))
	return wrapper.editor.AbsentDirectory(nonNilContext(ctx), path)
}

func (wrapper *traceDir) AddFile(ctx context.Context, path string, source *CopySource) (FileEditor, error) {
	if wrapper == nil || wrapper.editor == nil {
		return noopFile{}, nil
	}
	wrapper.trace.log("add-file %s\n", sanitizeTraceToken(path))
	child, err := wrapper.editor.AddFile(nonNilContext(ctx), path, source)
	if err != nil || child == nil {
		return nil, err
	}
	return &traceFile{trace: wrapper.trace, editor: child}, nil
}

func (wrapper *traceDir) OpenFile(ctx context.Context, path string, rev svn.Revnum) (FileEditor, error) {
	if wrapper == nil || wrapper.editor == nil {
		return noopFile{}, nil
	}
	wrapper.trace.log("open-file %s %d\n", sanitizeTraceToken(path), rev)
	child, err := wrapper.editor.OpenFile(nonNilContext(ctx), path, rev)
	if err != nil || child == nil {
		return nil, err
	}
	return &traceFile{trace: wrapper.trace, editor: child}, nil
}

func (wrapper *traceDir) AbsentFile(ctx context.Context, path string) error {
	if wrapper == nil || wrapper.editor == nil {
		return nil
	}
	wrapper.trace.log("absent-file %s\n", sanitizeTraceToken(path))
	return wrapper.editor.AbsentFile(nonNilContext(ctx), path)
}

func (wrapper *traceDir) Close(ctx context.Context) error {
	if wrapper == nil || wrapper.editor == nil {
		return nil
	}
	wrapper.trace.log("close-directory\n")
	return wrapper.editor.Close(nonNilContext(ctx))
}

func (wrapper *traceFile) ApplyTextDelta(ctx context.Context, checksum *svn.Checksum) (WindowHandler, error) {
	if wrapper == nil || wrapper.editor == nil {
		return nil, nil
	}
	wrapper.trace.log("apply-text-delta\n")
	handler, err := wrapper.editor.ApplyTextDelta(nonNilContext(ctx), checksum)
	if err != nil || handler == nil {
		return nil, err
	}
	return &traceWindows{trace: wrapper.trace, handler: handler}, nil
}

func (wrapper *traceFile) ChangeProp(ctx context.Context, name string, value []byte) error {
	if wrapper == nil || wrapper.editor == nil {
		return nil
	}
	wrapper.trace.log("change-file-prop %s %d\n", sanitizeTraceToken(name), len(value))
	return wrapper.editor.ChangeProp(nonNilContext(ctx), name, value)
}

func (wrapper *traceFile) Close(ctx context.Context, checksum *svn.Checksum) error {
	if wrapper == nil || wrapper.editor == nil {
		return nil
	}
	wrapper.trace.log("close-file\n")
	return wrapper.editor.Close(nonNilContext(ctx), checksum)
}

func (wrapper *traceWindows) Window(window *Window) error {
	if wrapper == nil || wrapper.handler == nil {
		return nil
	}
	if window == nil {
		wrapper.trace.log("window nil\n")
	} else {
		wrapper.trace.log("window %d\n", window.TargetLength)
	}
	return wrapper.handler.Window(window)
}

func (wrapper *traceWindows) Close() error {
	if wrapper == nil || wrapper.handler == nil {
		return nil
	}
	wrapper.trace.log("close-windows\n")
	return wrapper.handler.Close()
}
