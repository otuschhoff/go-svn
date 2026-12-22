package delta

import (
	"context"
	"strings"

	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

// DepthFilter limits edits to the requested depth relative to target,
// keeping ancestor directories open so the editor can reach target.
func DepthFilter(editor Editor, depth svn.Depth, target string) Editor {
	return &depthEditor{Editor: editor, depth: depth, target: svnpath.RelpathCanonicalize(target)}
}

type depthEditor struct {
	Editor
	depth  svn.Depth
	target string
}
type depthDir struct {
	DirEditor
	depth  svn.Depth
	target string
}

func (wrapper *depthEditor) OpenRoot(ctx context.Context, rev svn.Revnum) (DirEditor, error) {
	child, err := wrapper.Editor.OpenRoot(ctx, rev)
	if err != nil {
		return nil, errctx.Wrap("open depth filter root", err)
	}
	return &depthDir{DirEditor: child, depth: wrapper.depth, target: wrapper.target}, nil
}

func (wrapper *depthDir) DeleteEntry(ctx context.Context, path string, rev svn.Revnum) error {
	if !allowsUnknown(wrapper.depth, relativeLevel(wrapper.target, path)) {
		return nil
	}
	return errctx.Wrap("delete filtered entry", wrapper.DirEditor.DeleteEntry(ctx, path, rev))
}

func (wrapper *depthDir) AddDirectory(ctx context.Context, path string, source *CopySource) (DirEditor, error) {
	return wrapper.directory(ctx, path, func() (DirEditor, error) { return wrapper.DirEditor.AddDirectory(ctx, path, source) })
}

func (wrapper *depthDir) OpenDirectory(ctx context.Context, path string, rev svn.Revnum) (DirEditor, error) {
	return wrapper.directory(ctx, path, func() (DirEditor, error) { return wrapper.DirEditor.OpenDirectory(ctx, path, rev) })
}

func (wrapper *depthDir) directory(_ context.Context, path string, open func() (DirEditor, error)) (DirEditor, error) {
	if !allowsDirectory(wrapper.depth, relativeLevel(wrapper.target, path)) {
		return noopDir{}, nil
	}
	child, err := open()
	if err != nil {
		return nil, err
	}
	return &depthDir{DirEditor: child, depth: wrapper.depth, target: wrapper.target}, nil
}

func (wrapper *depthDir) AddFile(ctx context.Context, path string, source *CopySource) (FileEditor, error) {
	return wrapper.file(ctx, path, func() (FileEditor, error) { return wrapper.DirEditor.AddFile(ctx, path, source) })
}

func (wrapper *depthDir) OpenFile(ctx context.Context, path string, rev svn.Revnum) (FileEditor, error) {
	return wrapper.file(ctx, path, func() (FileEditor, error) { return wrapper.DirEditor.OpenFile(ctx, path, rev) })
}

func (wrapper *depthDir) file(_ context.Context, path string, open func() (FileEditor, error)) (FileEditor, error) {
	if !allowsFile(wrapper.depth, relativeLevel(wrapper.target, path)) {
		return noopFile{}, nil
	}
	return open()
}

func relativeLevel(target, path string) int {
	path = svnpath.RelpathCanonicalize(path)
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

func allowsUnknown(depth svn.Depth, level int) bool {
	return allowsFile(depth, level)
}
