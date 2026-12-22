package rasvn

import (
	"compress/zlib"
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/svn"
)

// NewEditor encodes ra_svn editor commands on w using svndiff version 0, 1 or 2.
// Target revisions and non-nil copy sources require non-negative revisions.
// Before each command, a non-nil pending callback can report a peer failure.
// In that case the editor sends abort-edit once and returns the failure.
// The caller is responsible for reading the peer's final response.
func NewEditor(w *Writer, svndiffVersion int, pending func() error) delta.Editor {
	return newEditor(w, svndiffVersion, pending)
}

func newEditor(w *Writer, svndiffVersion int, pending func() error) *wireEditor {
	return &wireEditor{w: w, svndiffVersion: svndiffVersion, pending: pending, compression: zlib.DefaultCompression}
}

// NewCompressedEditor is NewEditor with an explicit svndiff1 zlib level.
func NewCompressedEditor(w *Writer, version, level int, pending func() error) delta.Editor {
	editor := newEditor(w, version, pending)
	editor.compression = level
	return editor
}

type wireEditor struct {
	w                           *Writer
	svndiffVersion, compression int
	pending                     func() error
	interruptOnCancel           func(context.Context) (func(), error)
	onEarlyAbort                func()
	mu                          sync.Mutex
	nextToken                   uint64
	done                        bool
}

func (editor *wireEditor) CloseEdit(ctx context.Context) error {
	return editor.send(ctx, "close-edit")
}

func (editor *wireEditor) AbortEdit(ctx context.Context) error {
	return editor.send(ctx, "abort-edit")
}

func (editor *wireEditor) send(ctx context.Context, command string, parameters ...Item) error {
	editor.mu.Lock()
	defer editor.mu.Unlock()
	if editor.done {
		if command == "abort-edit" {
			return nil
		}
		return fmt.Errorf("%w: commit editor is already complete", svn.ErrIncorrectParams)
	}
	if editor.pending != nil {
		if err := editor.pending(); err != nil {
			editor.done = true
			_ = editor.writeCommand("abort-edit")
			if editor.onEarlyAbort != nil {
				editor.onEarlyAbort()
			}
			return err
		}
	}
	if editor.interruptOnCancel != nil {
		stop, err := editor.interruptOnCancel(ctx)
		if err != nil {
			return err
		}
		defer stop()
	} else if err := ctx.Err(); err != nil {
		return err
	}
	editor.done = command == "close-edit" || command == "abort-edit"
	return normalizeContextError(ctx, editor.writeCommand(command, parameters...))
}

func (editor *wireEditor) writeCommand(command string, parameters ...Item) error {
	return editor.w.write(List(Word(command), List(parameters...)))
}

type wireDir struct {
	editor *wireEditor
	token  string
}

type wireFile struct {
	editor *wireEditor
	token  string
}

type wireDelta struct {
	file    *wireFile
	handler delta.WindowHandler
	ctx     context.Context
	closed  bool
}

type deltaChunkWriter struct {
	ctx  context.Context
	file *wireFile
}

func (editor *wireEditor) SetTargetRevision(ctx context.Context, revision svn.Revnum) error {
	if revision < 0 {
		return svn.NewError(svn.ErrIncorrectParams, "invalid target revision")
	}
	return editor.send(ctx, "target-rev", Number(uint64(revision)))
}

func (editor *wireEditor) OpenRoot(ctx context.Context, revision svn.Revnum) (delta.DirEditor, error) {
	token := editor.token("d")
	if err := editor.send(ctx, "open-root", optionalRevision(revision), String([]byte(token))); err != nil {
		return nil, err
	}
	return &wireDir{editor: editor, token: token}, nil
}

func (editor *wireEditor) token(prefix string) string {
	editor.mu.Lock()
	defer editor.mu.Unlock()
	token := fmt.Sprintf("%s%d", prefix, editor.nextToken)
	editor.nextToken++
	return token
}

func (directory *wireDir) DeleteEntry(ctx context.Context, path string, revision svn.Revnum) error {
	return directory.editor.send(ctx, "delete-entry", String([]byte(path)), optionalRevision(revision), String([]byte(directory.token)))
}

func (directory *wireDir) AddDirectory(ctx context.Context, path string, source *delta.CopySource) (delta.DirEditor, error) {
	copySource, err := copySourceItem(source)
	if err != nil {
		return nil, err
	}
	token := directory.editor.token("d")
	if err = directory.editor.send(ctx, "add-dir", String([]byte(path)), String([]byte(directory.token)), String([]byte(token)), copySource); err != nil {
		return nil, err
	}
	return &wireDir{editor: directory.editor, token: token}, nil
}

func (directory *wireDir) OpenDirectory(ctx context.Context, path string, revision svn.Revnum) (delta.DirEditor, error) {
	token := directory.editor.token("d")
	if err := directory.editor.send(ctx, "open-dir", String([]byte(path)), String([]byte(directory.token)), String([]byte(token)), optionalRevision(revision)); err != nil {
		return nil, err
	}
	return &wireDir{editor: directory.editor, token: token}, nil
}

func (directory *wireDir) ChangeProp(ctx context.Context, name string, value []byte) error {
	return directory.editor.send(ctx, "change-dir-prop", String([]byte(directory.token)), String([]byte(name)), optionalBytes(value))
}

func (directory *wireDir) AbsentDirectory(ctx context.Context, path string) error {
	return directory.editor.send(ctx, "absent-dir", String([]byte(path)), String([]byte(directory.token)))
}

func (directory *wireDir) AddFile(ctx context.Context, path string, source *delta.CopySource) (delta.FileEditor, error) {
	copySource, err := copySourceItem(source)
	if err != nil {
		return nil, err
	}
	token := directory.editor.token("c")
	if err = directory.editor.send(ctx, "add-file", String([]byte(path)), String([]byte(directory.token)), String([]byte(token)), copySource); err != nil {
		return nil, err
	}
	return &wireFile{editor: directory.editor, token: token}, nil
}

func (directory *wireDir) OpenFile(ctx context.Context, path string, revision svn.Revnum) (delta.FileEditor, error) {
	token := directory.editor.token("c")
	if err := directory.editor.send(ctx, "open-file", String([]byte(path)), String([]byte(directory.token)), String([]byte(token)), optionalRevision(revision)); err != nil {
		return nil, err
	}
	return &wireFile{editor: directory.editor, token: token}, nil
}

func (directory *wireDir) AbsentFile(ctx context.Context, path string) error {
	return directory.editor.send(ctx, "absent-file", String([]byte(path)), String([]byte(directory.token)))
}

func (directory *wireDir) Close(ctx context.Context) error {
	return directory.editor.send(ctx, "close-dir", String([]byte(directory.token)))
}

func (file *wireFile) ApplyTextDelta(ctx context.Context, base *svn.Checksum) (delta.WindowHandler, error) {
	if err := file.editor.send(ctx, "apply-textdelta", String([]byte(file.token)), optionalChecksumItem(base)); err != nil {
		return nil, err
	}
	handler := delta.NewSvndiffWriter(deltaChunkWriter{ctx: ctx, file: file}, file.editor.svndiffVersion, file.editor.compression)
	return &wireDelta{file: file, handler: handler, ctx: ctx}, nil
}

func (file *wireFile) ChangeProp(ctx context.Context, name string, value []byte) error {
	return file.editor.send(ctx, "change-file-prop", String([]byte(file.token)), String([]byte(name)), optionalBytes(value))
}

func (file *wireFile) Close(ctx context.Context, checksum *svn.Checksum) error {
	return file.editor.send(ctx, "close-file", String([]byte(file.token)), optionalChecksumItem(checksum))
}

func (writer deltaChunkWriter) Write(data []byte) (int, error) {
	if err := writer.file.editor.send(writer.ctx, "textdelta-chunk", String([]byte(writer.file.token)), String(data)); err != nil {
		return 0, err
	}
	return len(data), nil
}

var (
	errTextDeltaClosed        = errors.New("text delta is closed")
	errTextDeltaAlreadyClosed = errors.New("text delta is already closed")
)

func (deltaStream *wireDelta) Window(window *delta.Window) error {
	if deltaStream.closed {
		return errTextDeltaClosed
	}
	return deltaError(deltaStream.handler.Window(window))
}

// The pipelined peer can reject an earlier edit during any svndiff write.
func deltaError(err error) error {
	var peer *svn.Error
	if errors.As(err, &peer) {
		return peer
	}
	return err
}

func (deltaStream *wireDelta) Close() error {
	if deltaStream.closed {
		return errTextDeltaAlreadyClosed
	}
	deltaStream.closed = true
	if err := deltaStream.handler.Close(); err != nil {
		return deltaError(err)
	}
	return deltaStream.file.editor.send(deltaStream.ctx, "textdelta-end", String([]byte(deltaStream.file.token)))
}

func copySourceItem(source *delta.CopySource) (Item, error) {
	if source == nil {
		return List(), nil
	}
	revision := source.Rev
	if revision < 0 {
		return Item{}, svn.NewError(svn.ErrIncorrectParams, "invalid copy source revision")
	}
	return List(String([]byte(source.Path)), Number(uint64(revision))), nil
}

func optionalBytes(value []byte) Item {
	if value == nil {
		return List()
	}
	return List(String(value))
}

func optionalChecksumItem(checksum *svn.Checksum) Item {
	if checksum == nil {
		return List()
	}
	return List(String([]byte(checksum.Hex())))
}
