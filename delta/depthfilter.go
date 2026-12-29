package delta

import (
	"context"
	"strings"

	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

// DepthFilter limits edits to the requested depth relative to target,
// keeping ancestor directories open so the editor can reach target.
func DepthFilter(editor Editor, depth svn.Depth, target string) Editor {
	if editor == nil {
		editor = Noop()
	}
	return &depthEditor{Editor: editor, depth: depth, target: svnpath.RelpathCanonicalize(target)}
}

type depthEditor struct {
	Editor
	depth  svn.Depth
	target string
}

type depthDir struct {
	DirEditor
	depth   svn.Depth
	target  string
	dirPath string
}

func (wrapper *depthEditor) SetTargetRevision(ctx context.Context, rev svn.Revnum) error {
	if wrapper == nil || wrapper.Editor == nil {
		return nil
	}
	return wrapper.Editor.SetTargetRevision(nonNilContext(ctx), rev)
}

func (wrapper *depthEditor) OpenRoot(ctx context.Context, rev svn.Revnum) (DirEditor, error) {
	if wrapper == nil || wrapper.Editor == nil {
		return noopDir{}, nil
	}
	ctx = nonNilContext(ctx)
	child, err := wrapper.Editor.OpenRoot(ctx, rev)
	if err != nil {
		return nil, err
	}
	if child == nil {
		return noopDir{}, nil
	}
	return &depthDir{DirEditor: child, depth: wrapper.depth, target: wrapper.target}, nil
}

func (wrapper *depthEditor) CloseEdit(ctx context.Context) error {
	if wrapper == nil || wrapper.Editor == nil {
		return nil
	}
	return wrapper.Editor.CloseEdit(nonNilContext(ctx))
}

func (wrapper *depthEditor) AbortEdit(ctx context.Context) error {
	if wrapper == nil || wrapper.Editor == nil {
		return nil
	}
	return wrapper.Editor.AbortEdit(nonNilContext(ctx))
}

func (wrapper *depthDir) allowsAllUnscoped() bool {
	return wrapper.target == "" && (wrapper.depth == svn.DepthInfinity || wrapper.depth == svn.DepthUnknown)
}

func (wrapper *depthDir) inTargetScope() bool {
	if !allowsDirectory(wrapper.depth, 0) {
		return false
	}
	return wrapper.target == "" || svnpath.RelpathIsAncestor(wrapper.target, wrapper.dirPath)
}

func (wrapper *depthDir) DeleteEntry(ctx context.Context, path string, rev svn.Revnum) error {
	if wrapper == nil || wrapper.DirEditor == nil {
		return nil
	}
	if !wrapper.allowsAllUnscoped() && !allowsFile(wrapper.depth, relativeLevel(wrapper.target, path)) {
		return nil
	}
	return wrapper.DirEditor.DeleteEntry(nonNilContext(ctx), path, rev)
}

func (wrapper *depthDir) AddDirectory(ctx context.Context, path string, source *CopySource) (DirEditor, error) {
	if wrapper == nil || wrapper.DirEditor == nil {
		return noopDir{}, nil
	}
	ctx = nonNilContext(ctx)
	return wrapper.directory(path, func() (DirEditor, error) { return wrapper.DirEditor.AddDirectory(ctx, path, source) })
}

func (wrapper *depthDir) OpenDirectory(ctx context.Context, path string, rev svn.Revnum) (DirEditor, error) {
	if wrapper == nil || wrapper.DirEditor == nil {
		return noopDir{}, nil
	}
	ctx = nonNilContext(ctx)
	return wrapper.directory(path, func() (DirEditor, error) { return wrapper.DirEditor.OpenDirectory(ctx, path, rev) })
}

func (wrapper *depthDir) directory(path string, open func() (DirEditor, error)) (DirEditor, error) {
	var canonPath string
	if wrapper.allowsAllUnscoped() {
		canonPath = path
	} else {
		canonPath = svnpath.RelpathCanonicalize(path)
		if !allowsDirectory(wrapper.depth, relativeLevelCanonical(wrapper.target, canonPath)) {
			return noopDir{}, nil
		}
	}
	child, err := open()
	if err != nil {
		return nil, err
	}
	if child == nil {
		return noopDir{}, nil
	}
	return &depthDir{DirEditor: child, depth: wrapper.depth, target: wrapper.target, dirPath: canonPath}, nil
}

func (wrapper *depthDir) ChangeProp(ctx context.Context, name string, value []byte) error {
	if wrapper == nil || wrapper.DirEditor == nil || !wrapper.inTargetScope() {
		return nil
	}
	return wrapper.DirEditor.ChangeProp(nonNilContext(ctx), name, value)
}

func (wrapper *depthDir) AbsentDirectory(ctx context.Context, path string) error {
	if wrapper == nil || wrapper.DirEditor == nil || !wrapper.allowsAbsent(path) {
		return nil
	}
	return wrapper.DirEditor.AbsentDirectory(nonNilContext(ctx), path)
}

func (wrapper *depthDir) AddFile(ctx context.Context, path string, source *CopySource) (FileEditor, error) {
	if wrapper == nil || wrapper.DirEditor == nil {
		return noopFile{}, nil
	}
	ctx = nonNilContext(ctx)
	return wrapper.file(path, func() (FileEditor, error) { return wrapper.DirEditor.AddFile(ctx, path, source) })
}

func (wrapper *depthDir) OpenFile(ctx context.Context, path string, rev svn.Revnum) (FileEditor, error) {
	if wrapper == nil || wrapper.DirEditor == nil {
		return noopFile{}, nil
	}
	ctx = nonNilContext(ctx)
	return wrapper.file(path, func() (FileEditor, error) { return wrapper.DirEditor.OpenFile(ctx, path, rev) })
}

func (wrapper *depthDir) file(path string, open func() (FileEditor, error)) (FileEditor, error) {
	if !wrapper.allowsAllUnscoped() && !allowsFile(wrapper.depth, relativeLevel(wrapper.target, path)) {
		return noopFile{}, nil
	}
	child, err := open()
	if err != nil {
		return nil, err
	}
	if child == nil {
		return noopFile{}, nil
	}
	return depthFile{FileEditor: child}, nil
}

type depthFile struct {
	FileEditor
}

func (wrapper depthFile) ChangeProp(ctx context.Context, name string, value []byte) error {
	if wrapper.FileEditor == nil {
		return nil
	}
	return wrapper.FileEditor.ChangeProp(nonNilContext(ctx), name, value)
}

func (wrapper depthFile) ApplyTextDelta(ctx context.Context, base *svn.Checksum) (WindowHandler, error) {
	if wrapper.FileEditor == nil {
		return nil, nil
	}
	return wrapper.FileEditor.ApplyTextDelta(nonNilContext(ctx), base)
}

func (wrapper depthFile) Close(ctx context.Context, checksum *svn.Checksum) error {
	if wrapper.FileEditor == nil {
		return nil
	}
	return wrapper.FileEditor.Close(nonNilContext(ctx), checksum)
}

func (wrapper *depthDir) AbsentFile(ctx context.Context, path string) error {
	if wrapper == nil || wrapper.DirEditor == nil || !wrapper.allowsAbsent(path) {
		return nil
	}
	return wrapper.DirEditor.AbsentFile(nonNilContext(ctx), path)
}

func (wrapper *depthDir) Close(ctx context.Context) error {
	if wrapper == nil || wrapper.DirEditor == nil {
		return nil
	}
	return wrapper.DirEditor.Close(nonNilContext(ctx))
}

// allowsAbsent mirrors Apache Subversion 1.15.0
// subversion/libsvn_delta/depth_filter_editor.c:348-377: absent entries on an
// included directory are forwarded (even under DepthEmpty), while DepthExclude
// and out-of-target ancestor siblings are suppressed.
func (wrapper *depthDir) allowsAbsent(path string) bool {
	if !allowsDirectory(wrapper.depth, 0) {
		return false
	}
	if wrapper.target == "" || svnpath.RelpathIsAncestor(wrapper.target, wrapper.dirPath) {
		return true
	}
	return svnpath.RelpathCanonicalize(path) == wrapper.target
}

func relativeLevel(target, path string) int {
	return relativeLevelCanonical(target, svnpath.RelpathCanonicalize(path))
}

func relativeLevelCanonical(target, path string) int {
	if target != "" {
		remaining, ok := svnpath.RelpathSkipAncestor(target, path)
		if !ok {
			if _, ancestor := svnpath.RelpathSkipAncestor(path, target); ancestor {
				return 0
			}
			return -1
		}
		path = remaining
	}
	if path == "" {
		return 0
	}
	return strings.Count(path, "/") + 1
}

func allowsDirectory(depth svn.Depth, level int) bool {
	if level < 0 {
		return false
	}
	switch depth {
	case svn.DepthInfinity, svn.DepthUnknown:
		return true
	case svn.DepthImmediates:
		return level <= 1
	case svn.DepthEmpty, svn.DepthFiles:
		return level == 0
	case svn.DepthExclude:
		return false
	default:
		return false
	}
}

func allowsFile(depth svn.Depth, level int) bool {
	if level < 0 {
		return false
	}
	switch depth {
	case svn.DepthInfinity, svn.DepthUnknown:
		return true
	case svn.DepthFiles, svn.DepthImmediates:
		return level <= 1
	case svn.DepthEmpty:
		return level == 0
	case svn.DepthExclude:
		return false
	default:
		return false
	}
}
