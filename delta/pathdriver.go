package delta

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

// Ported from subversion/libsvn_subr/path.c (1.15.0): svn_path_compare_paths.
// Keep a subtree together even when a sibling like "a-b" sorts before "a/b".
func comparePaths(a, b string) int {
	for {
		x, restA, moreA := strings.Cut(a, "/")
		y, restB, moreB := strings.Cut(b, "/")
		if x != y {
			return strings.Compare(x, y)
		}
		if !moreA || !moreB {
			return strings.Compare(a, b)
		}
		a, b = restA, restB
	}
}

// PathDriverFunc edits a target path through its parent. Return an open
// directory to let the driver visit its descendants and close it, or nil.
type PathDriverFunc func(context.Context, DirEditor, string) (DirEditor, error)

// PathDriver visits paths in subtree order, opening intermediate directories
// at baseRevision. The caller retains ownership of root.
func PathDriver(ctx context.Context, root DirEditor, paths []string, baseRevision svn.Revnum, callback PathDriverFunc) error {
	return PathDriverRevisions(ctx, root, paths, func(string) svn.Revnum { return baseRevision }, callback)
}

// PathDriverRevisions is like PathDriver but looks up the base revision
// for each intermediate directory as it opens it.
func PathDriverRevisions(ctx context.Context, root DirEditor, paths []string, revision func(string) svn.Revnum, callback PathDriverFunc) error {
	canonical := make([]string, len(paths))
	for index, path := range paths {
		canonical[index] = svnpath.RelpathCanonicalize(path)
		if canonical[index] == "" {
			return fmt.Errorf("path driver target is empty")
		}
	}
	slices.SortFunc(canonical, comparePaths)
	driver := pathDriver{stack: []pathFrame{{editor: root}}, revision: revision}
	previous := ""
	for _, path := range canonical {
		if path == previous {
			return fmt.Errorf("duplicate path %q", path)
		}
		previous = path
		if err := driver.moveTo(ctx, svnpath.RelpathDirname(path)); err != nil {
			return err
		}
		opened, err := callback(ctx, driver.current().editor, path)
		if err != nil {
			return err
		}
		if opened != nil {
			driver.stack = append(driver.stack, pathFrame{path: path, editor: opened})
		}
	}
	return driver.moveTo(ctx, "")
}

type pathFrame struct {
	path   string
	editor DirEditor
}

type pathDriver struct {
	stack    []pathFrame
	revision func(string) svn.Revnum
}

func (driver *pathDriver) current() pathFrame {
	return driver.stack[len(driver.stack)-1]
}

func (driver *pathDriver) moveTo(ctx context.Context, parent string) error {
	for len(driver.stack) > 1 {
		if parent != "" && svnpath.RelpathIsAncestor(driver.current().path, parent) {
			break
		}
		if err := driver.current().editor.Close(ctx); err != nil {
			return errctx.Wrap("close path driver directory", err)
		}
		driver.stack = driver.stack[:len(driver.stack)-1]
	}
	if parent == "" {
		return nil
	}
	current := driver.current().path
	remaining, ok := svnpath.RelpathSkipAncestor(current, parent)
	if !ok {
		return fmt.Errorf("cannot drive from %q to %q", current, parent)
	}
	for component := range strings.SplitSeq(remaining, "/") {
		if component == "" {
			continue
		}
		current = svnpath.RelpathJoin(current, component)
		opened, err := driver.current().editor.OpenDirectory(ctx, current, driver.revision(current))
		if err != nil {
			return errctx.Wrap("open path driver directory", err)
		}
		driver.stack = append(driver.stack, pathFrame{path: current, editor: opened})
	}
	return nil
}
