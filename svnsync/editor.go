package svnsync

import (
	"bytes"
	"context"
	"strings"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

// subversion/svnsync/sync.c (1.15.0): svnsync_get_sync_editor. Embedded
// editors forward target, delete, absent, close-node and abort unchanged.
type editor struct {
	delta.Editor
	*operation
	dstRoot                string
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
	if err != nil || d == nil {
		return nil, err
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
	if e.dstRoot == "" && e.Destination != nil {
		e.dstRoot = strings.TrimSuffix(e.Destination.URL(), "/")
	}
	return &delta.CopySource{Path: e.dstRoot + svnpath.URIEncode(src.Path), Rev: src.Rev}
}

func (d *dir) AddDirectory(ctx context.Context, n string, s *delta.CopySource) (delta.DirEditor, error) {
	child, err := d.DirEditor.AddDirectory(ctx, n, d.e.copyFrom(s))
	if err != nil || child == nil {
		return nil, err
	}
	return &dir{child, d.e}, nil
}

func (d *dir) OpenDirectory(ctx context.Context, n string, r svn.Revnum) (delta.DirEditor, error) {
	child, err := d.DirEditor.OpenDirectory(ctx, n, r)
	if err != nil || child == nil {
		return nil, err
	}
	return &dir{child, d.e}, nil
}

func (d *dir) AddFile(ctx context.Context, n string, s *delta.CopySource) (delta.FileEditor, error) {
	child, err := d.DirEditor.AddFile(ctx, n, d.e.copyFrom(s))
	if err != nil || child == nil {
		return nil, err
	}
	return &file{child, d.e}, nil
}

func (d *dir) OpenFile(ctx context.Context, n string, r svn.Revnum) (delta.FileEditor, error) {
	child, err := d.DirEditor.OpenFile(ctx, n, r)
	if err != nil || child == nil {
		return nil, err
	}
	return &file{child, d.e}, nil
}

func (f *file) ApplyTextDelta(ctx context.Context, base *svn.Checksum) (delta.WindowHandler, error) {
	if !f.e.data {
		f.e.notify("Transmitting file data ")
		f.e.data = true
	}
	f.e.notify(".")
	return f.FileEditor.ApplyTextDelta(ctx, base)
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
	normalized, err := e.normalize(v, &e.normalizedNode)
	if err != nil {
		return err
	}
	if k != props.Mergeinfo {
		return send(ctx, k, normalized)
	}
	adjusted, err := removeR0(normalized)
	if err != nil {
		return err
	}
	e.adjusted = e.adjusted || !bytes.Equal(adjusted, normalized)
	return send(ctx, k, adjusted)
}

func (e *editor) CloseEdit(ctx context.Context) error {
	if !e.opened {
		d, err := e.Editor.OpenRoot(ctx, e.base)
		if err == nil && d != nil {
			err = d.Close(ctx)
		}
		if err != nil {
			return err
		}
	}
	if e.data {
		e.notify("\n")
	}
	if e.adjusted {
		e.notify("NOTE: Adjusted Subversion mergeinfo in this revision.\n")
	}
	return e.Editor.CloseEdit(ctx)
}
