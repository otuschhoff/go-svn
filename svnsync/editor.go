package svnsync

import (
	"bytes"
	"context"
	"strings"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

// subversion/svnsync/sync.c (1.15.0): svnsync_get_sync_editor. Embedded
// editors forward target, delete, absent, close-node and abort unchanged.
type editor struct {
	delta.Editor
	*operation
	base                   svn.Revnum
	opened, data, adjusted bool
}
type dir struct {
	delta.DirEditor
	e *editor
}
type file struct {
	delta.FileEditor
	e *editor
}

func (e *editor) OpenRoot(ctx context.Context, r svn.Revnum) (delta.DirEditor, error) {
	d, err := e.Editor.OpenRoot(ctx, r)
	if err != nil {
		return nil, errctx.Wrap("open destination root", err)
	}
	e.opened = true
	return &dir{d, e}, nil
}

// add_directory, add_file: partial replay already expands copies from outside
// the subtree. In-tree paths remain repository-relative, not session-relative.
func (e *editor) copyFrom(src *delta.CopySource) *delta.CopySource {
	if src == nil || !strings.HasPrefix(src.Path, "/") {
		return src
	}
	return &delta.CopySource{Path: strings.TrimSuffix(e.Destination.URL(), "/") + svnpath.URIEncode(src.Path), Rev: src.Rev}
}

func (d *dir) AddDirectory(ctx context.Context, n string, s *delta.CopySource) (delta.DirEditor, error) {
	child, err := d.DirEditor.AddDirectory(ctx, n, d.e.copyFrom(s))
	if err != nil {
		return nil, errctx.Wrap("add destination directory", err)
	}
	return &dir{child, d.e}, nil
}

func (d *dir) OpenDirectory(ctx context.Context, n string, r svn.Revnum) (delta.DirEditor, error) {
	child, err := d.DirEditor.OpenDirectory(ctx, n, r)
	if err != nil {
		return nil, errctx.Wrap("open destination directory", err)
	}
	return &dir{child, d.e}, nil
}

func (d *dir) AddFile(ctx context.Context, n string, s *delta.CopySource) (delta.FileEditor, error) {
	child, err := d.DirEditor.AddFile(ctx, n, d.e.copyFrom(s))
	if err != nil {
		return nil, errctx.Wrap("add destination file", err)
	}
	return &file{child, d.e}, nil
}

func (d *dir) OpenFile(ctx context.Context, n string, r svn.Revnum) (delta.FileEditor, error) {
	child, err := d.DirEditor.OpenFile(ctx, n, r)
	if err != nil {
		return nil, errctx.Wrap("open destination file", err)
	}
	return &file{child, d.e}, nil
}

func (f *file) ApplyTextDelta(ctx context.Context, base *svn.Checksum) (delta.WindowHandler, error) {
	if !f.e.data {
		f.e.notify("Transmitting file data ")
		f.e.data = true
	}
	f.e.notify(".")
	windows, err := f.FileEditor.ApplyTextDelta(ctx, base)
	return windows, errctx.Wrap("start destination text delta", err)
}

func (f *file) ChangeProp(ctx context.Context, k string, v []byte) error {
	return f.e.change(ctx, k, v, f.FileEditor.ChangeProp)
}

func (d *dir) ChangeProp(ctx context.Context, k string, v []byte) error {
	return d.e.change(ctx, k, v, d.DirEditor.ChangeProp)
}

func (e *editor) change(ctx context.Context, k string, v []byte, send func(context.Context, string, []byte) error) error {
	if !svn.IsRegularProp(k) {
		return nil
	}
	if !svn.IsSVNProp(k) || v == nil {
		return send(ctx, k, v)
	}
	v, err := e.normalize(v, &e.normalizedNode)
	if err != nil {
		return err
	}
	if k == "svn:mergeinfo" {
		old := v
		v, err = removeR0(v)
		if err != nil {
			return err
		}
		e.adjusted = e.adjusted || !bytes.Equal(v, old)
	}
	return send(ctx, k, v)
}

func (e *editor) CloseEdit(ctx context.Context) error {
	if !e.opened {
		d, err := e.Editor.OpenRoot(ctx, e.base)
		if err != nil {
			return errctx.Wrap("open root for empty replay", err)
		}
		if err = d.Close(ctx); err != nil {
			return errctx.Wrap("close root for empty replay", err)
		}
	}
	if e.data {
		e.notify("\n")
	}
	if e.adjusted {
		e.notify("NOTE: Adjusted Subversion mergeinfo in this revision.\n")
	}
	return e.Editor.CloseEdit(ctx) //nolint:wrapcheck // Forward the destination commit callback error unchanged.
}
