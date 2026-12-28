package repos

import (
	"context"
	"path"
	"strings"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

type replaySource struct {
	root fs.Root
	name string
}

type replayCopy struct {
	dest   string
	source replaySource // zero for a plain add inside a copy
}

type replay struct {
	repo           *Repository
	root, previous fs.Root
	base           string
	low            svn.Revnum
	authz          func(context.Context, string) (bool, error)
	changes        map[string]fs.PathChange
	copies         []replayCopy
}

// Replay drives editor from a revision's changed paths, without closing the edit.
// Editor paths are repository-relative; authzRead receives absolute FS paths.
// A nil authzRead permits all reads.
//
// Ported from subversion/libsvn_repos/replay.c (1.15.0): svn_repos_replay2.
func (r *Repository) Replay(ctx context.Context, root fs.Root, basePath string, lowWaterMark svn.Revnum, sendDeltas bool, editor delta.Editor, authzRead func(context.Context, string) (bool, error)) error {
	if r == nil || r.fs == nil || isNilReportArg(root) || isNilReportArg(editor) || !root.Revision().IsValid() {
		return svn.ErrIncorrectParams
	}
	if invalidEditPath(basePath) {
		return svn.ErrFSPathSyntax
	}
	ctx = nonNilContext(ctx)
	rev := root.Revision()
	if rev == 0 {
		return editor.SetTargetRevision(ctx, 0)
	}
	b := replay{repo: r, root: root, base: strings.TrimPrefix(basePath, "/"), low: max(0, lowWaterMark), authz: authzRead}
	paths, err := b.relevantChanges(ctx)
	if err != nil {
		return err
	}
	if sendDeltas {
		b.previous, err = r.fs.RevisionRoot(ctx, rev-1)
		if err != nil {
			return err
		}
	}
	if err = editor.SetTargetRevision(ctx, rev); err != nil {
		return err
	}
	return b.driveRoot(ctx, editor, paths)
}

func (b *replay) driveRoot(ctx context.Context, editor delta.Editor, paths []string) error {
	// libsvn_delta/path_driver.c: svn_delta_path_driver3, _step, _finish.
	// Go's PathDriver takes an already open root and only non-root paths.
	change, changed := b.changes[""]
	if !changed && len(paths) == 0 {
		return nil
	}
	if changed && change.Kind != fs.ChangeModify {
		return svn.ErrFSAlreadyExists
	}
	dir, err := editor.OpenRoot(ctx, svn.InvalidRevnum)
	if err != nil {
		return err
	}
	if dir == nil {
		return svn.NewError(svn.ErrIncorrectParams, "replay editor returned nil root directory")
	}
	if change.PropsModified {
		if err = b.props(ctx, replaySource{b.previous, "/"}, "/", dir.ChangeProp); err != nil {
			return err
		}
	}
	if err = delta.PathDriver(ctx, dir, paths, svn.InvalidRevnum, b.drive); err != nil {
		return err
	}
	return dir.Close(ctx)
}

func (b *replay) readable(ctx context.Context, name string) (bool, error) {
	if b.authz == nil {
		return true, nil
	}
	if !strings.HasPrefix(name, "/") {
		name = "/" + name
	}
	return b.authz(ctx, name)
}

// Ported from subversion/libsvn_repos/replay.c (1.15.0): get_relevant_changes.
func (b *replay) relevantChanges(ctx context.Context) ([]string, error) {
	changes, err := b.root.PathsChanged(ctx)
	if err != nil {
		return nil, err
	}
	// Reserve the full revision size only for unfiltered whole-repository
	// replays; subtree or authz-filtered replays may retain few or no entries.
	capHint := 0
	if b.base == "" && b.authz == nil {
		capHint = len(changes)
	}
	b.changes = make(map[string]fs.PathChange, capHint)
	paths := make([]string, 0, capHint)
	for name, change := range changes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		name = strings.TrimPrefix(name, "/")
		ok, err := b.readable(ctx, name)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		// Include changes to ancestors as well as descendants of the session path.
		if !svnpath.RelpathIsAncestor(b.base, name) && !svnpath.RelpathIsAncestor(name, b.base) {
			continue
		}
		b.changes[name] = change
		if name != "" {
			paths = append(paths, name)
		}
	}
	return paths, nil
}

// Ported from subversion/libsvn_repos/replay.c (1.15.0): fill_copyfrom and
// path_driver_cb_func's base-path and low-water checks. FSFS parseChanges
// already resolves the copyfrom line for every fs.PathChange.
func (b *replay) copyFrom(ctx context.Context, c fs.PathChange) (replaySource, *delta.CopySource, error) {
	if c.CopyFromPath == "" {
		return replaySource{}, nil, nil
	}
	root, err := b.repo.fs.RevisionRoot(ctx, c.CopyFromRev)
	if err != nil {
		return replaySource{}, nil, err
	}
	src := replaySource{root, c.CopyFromPath}
	if ok, err := b.readable(ctx, src.name); err != nil || !ok {
		return src, nil, err
	}
	if c.CopyFromRev < b.low || !svnpath.RelpathIsAncestor(b.base, strings.TrimPrefix(src.name, "/")) {
		return src, nil, nil
	}
	return src, &delta.CopySource{Path: src.name, Rev: c.CopyFromRev}, nil
}

// Ported from subversion/libsvn_repos/replay.c (1.15.0): path_driver_cb_func, was_readable.
func (b *replay) drive(ctx context.Context, parent delta.DirEditor, name string) (delta.DirEditor, error) {
	c, ok := b.changes[name]
	if !ok {
		return nil, nil // already handled by addSubdir
	}
	to := "/" + name
	src := b.sourceFor(name, to)
	if c.Kind == fs.ChangeDelete || c.Kind == fs.ChangeReplace {
		if err := b.deleteEntry(ctx, parent, name, src); err != nil || c.Kind == fs.ChangeDelete {
			return nil, err
		}
	}
	var err error
	if c.NodeKind == svn.NodeUnknown {
		c.NodeKind, err = b.root.CheckPath(ctx, to)
		if err != nil {
			return nil, err
		}
	}
	if c.NodeKind != svn.NodeDir && c.NodeKind != svn.NodeFile {
		return nil, svn.NewError(svn.ErrFSNotFound, to)
	}
	return b.editNode(ctx, parent, name, to, c, src)
}

// Drop completed copies and resolve the source relative to the innermost one.
func (b *replay) sourceFor(name, to string) replaySource {
	src := replaySource{b.previous, to}
	for len(b.copies) > 0 {
		top := b.copies[len(b.copies)-1]
		if suffix, ok := svnpath.RelpathSkipAncestor(top.dest, name); ok {
			src = top.source
			if src.root != nil {
				src.name = path.Join(src.name, suffix)
			}
			break
		}
		b.copies = b.copies[:len(b.copies)-1]
	}
	return src
}

// A deletion under a copy must have been readable at the source (#4121).
func (b *replay) deleteEntry(ctx context.Context, parent delta.DirEditor, name string, src replaySource) error {
	if ok, err := b.readable(ctx, src.name); err != nil || !ok {
		return err
	}
	return parent.DeleteEntry(ctx, name, svn.InvalidRevnum)
}

func (b *replay) editNode(ctx context.Context, parent delta.DirEditor, name, to string, c fs.PathChange, src replaySource) (delta.DirEditor, error) {
	var err error
	add := c.Kind == fs.ChangeAdd || c.Kind == fs.ChangeReplace
	var copyFrom *delta.CopySource
	var expanded replaySource
	if add {
		src, copyFrom, err = b.copyFrom(ctx, c)
		if err != nil {
			return nil, err
		}
		if src.root != nil && copyFrom == nil {
			expanded, src = src, replaySource{}
			c.PropsModified, c.TextModified = true, true
		}
	}
	if c.NodeKind == svn.NodeDir {
		return b.editDirectory(ctx, parent, name, to, src, expanded, copyFrom, add, c.PropsModified)
	}
	var file delta.FileEditor
	if add {
		file, err = parent.AddFile(ctx, name, copyFrom)
	} else {
		file, err = parent.OpenFile(ctx, name, svn.InvalidRevnum)
	}
	if err != nil {
		return nil, err
	}
	if file == nil {
		return nil, svn.NewError(svn.ErrIncorrectParams, "replay editor returned nil file")
	}
	if c.PropsModified {
		if err = b.props(ctx, src, to, file.ChangeProp); err != nil {
			return nil, err
		}
	}
	return nil, b.finishFile(ctx, file, src, to, c.TextModified, b.previous != nil)
}

func (b *replay) editDirectory(ctx context.Context, parent delta.DirEditor, name, to string, src, expanded replaySource, copyFrom *delta.CopySource, add, propsModified bool) (delta.DirEditor, error) {
	var err error
	var dir delta.DirEditor
	switch {
	case expanded.root != nil:
		dir, err = b.addSubdir(ctx, parent, name, expanded, 0)
	case add:
		dir, err = parent.AddDirectory(ctx, name, copyFrom)
	default:
		dir, err = parent.OpenDirectory(ctx, name, svn.InvalidRevnum)
	}
	if err != nil {
		return nil, err
	}
	if dir == nil {
		return nil, svn.NewError(svn.ErrIncorrectParams, "replay editor returned nil directory")
	}
	if add && (copyFrom != nil || len(b.copies) > 0) {
		b.copies = append(b.copies, replayCopy{name, src})
	}
	if propsModified {
		err = b.props(ctx, src, to, dir.ChangeProp)
	}
	return dir, err
}

// Ported from subversion/libsvn_repos/replay.c (1.15.0): path_driver_cb_func.
func (b *replay) props(ctx context.Context, src replaySource, to string, change func(context.Context, string, []byte) error) error {
	if b.previous == nil {
		return change(ctx, "", nil)
	}
	return sendPropDiffs(ctx, src.root, src.name, b.root, to, change)
}

// Ported from subversion/libsvn_repos/replay.c (1.15.0): path_driver_cb_func, add_subdir.
func (b *replay) finishFile(ctx context.Context, file delta.FileEditor, src replaySource, to string, modified, send bool) error {
	var base *svn.Checksum
	var err error
	if modified && send && src.root != nil {
		base, err = src.root.FileChecksum(ctx, src.name, svn.ChecksumMD5)
		if err != nil {
			return err
		}
	}
	if modified {
		if err = sendTextDelta(ctx, file, base, src.root, src.name, b.root, to, send); err != nil {
			return err
		}
	}
	sum, err := b.root.FileChecksum(ctx, to, svn.ChecksumMD5)
	if err != nil {
		return err
	}
	return file.Close(ctx, sum)
}

// Ported from subversion/libsvn_repos/replay.c (1.15.0): add_subdir.
// Enumerate the source so new nested copies remain for the path driver.
// This expansion sends full properties and texts even in notification mode.
func (b *replay) addSubdir(ctx context.Context, parent delta.DirEditor, name string, src replaySource, depth int) (delta.DirEditor, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if depth > maxReposTreeDepth {
		return nil, svn.NewError(svn.ErrFSCorrupt, "replay directory nesting exceeds maximum depth")
	}
	dir, err := parent.AddDirectory(ctx, name, nil)
	if err != nil {
		return nil, err
	}
	if dir == nil {
		return nil, svn.NewError(svn.ErrIncorrectParams, "replay editor returned nil directory")
	}
	if err = sendPropDiffs(ctx, nil, "", b.root, "/"+name, dir.ChangeProp); err != nil {
		return nil, err
	}
	kinds, err := reportEntries(ctx, src.root, src.name)
	if err != nil {
		return nil, err
	}
	for _, key := range reportKeys(kinds) {
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		if err = b.addChild(ctx, dir, name+"/"+key, kinds[key].Kind, src, key, depth+1); err != nil {
			return nil, err
		}
	}
	return dir, nil
}

func (b *replay) addChild(ctx context.Context, dir delta.DirEditor, child string, kind svn.NodeKind, src replaySource, key string, depth int) error {
	c := b.changes[child]
	delete(b.changes, child)
	if c.Kind == fs.ChangeDelete {
		return nil
	}
	to := "/" + child
	if ok, err := b.readable(ctx, to); err != nil || !ok {
		return err
	}
	if kind == svn.NodeFile {
		file, err := dir.AddFile(ctx, child, nil)
		if err != nil {
			return err
		}
		if file == nil {
			return svn.NewError(svn.ErrIncorrectParams, "replay editor returned nil file")
		}
		if err = sendPropDiffs(ctx, nil, "", b.root, to, file.ChangeProp); err != nil {
			return err
		}
		return b.finishFile(ctx, file, replaySource{}, to, true, true)
	}
	return b.addChildDir(ctx, dir, child, c, src, key, depth)
}

func (b *replay) addChildDir(ctx context.Context, dir delta.DirEditor, child string, c fs.PathChange, src replaySource, key string, depth int) error {
	var sub delta.DirEditor
	var err error
	switch {
	case c.Kind == fs.ChangeReplace && c.CopyFromPath == "":
		sub, err = dir.AddDirectory(ctx, child, nil)
	case c.Kind == fs.ChangeReplace:
		root, rootErr := b.repo.fs.RevisionRoot(ctx, c.CopyFromRev)
		if rootErr != nil {
			return rootErr
		}
		sub, err = b.addSubdir(ctx, dir, child, replaySource{root, c.CopyFromPath}, depth)
	default:
		sub, err = b.addSubdir(ctx, dir, child, replaySource{src.root, path.Join(src.name, key)}, depth)
	}
	if err != nil {
		return err
	}
	if sub == nil {
		return svn.NewError(svn.ErrIncorrectParams, "replay editor returned nil directory")
	}
	return sub.Close(ctx)
}
