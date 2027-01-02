//go:build windows || js || wasip1

package fsfs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/otuschhoff/go-svn/svn"
)

func verifyLockAncestorsInRoot(root *os.Root, cleanRel string) error {
	var prefix string
	for seg := range strings.SplitSeq(filepath.ToSlash(filepath.Dir(cleanRel)), "/") {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			return svn.NewError(svn.ErrFSCorrupt, "lock file is not a regular file")
		}
		if prefix == "" {
			prefix = seg
		} else {
			prefix += "/" + seg
		}
		st, err := root.Lstat(filepath.FromSlash(prefix))
		if err != nil {
			return err //nolint:wrapcheck // caller inspects os.ErrNotExist / retries
		}
		if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
			return svn.NewError(svn.ErrFSCorrupt, "lock file is not a regular file")
		}
	}
	return nil
}

func openNoFollowInRoot(root *os.Root, relPath string, mode int) (*os.File, error) {
	if err := verifyLockAncestorsInRoot(root, filepath.ToSlash(filepath.Clean(relPath))); err != nil {
		return nil, err
	}
	st, err := root.Lstat(relPath)
	if err != nil {
		return nil, err //nolint:wrapcheck // caller inspects os.ErrNotExist / retries
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
		return nil, svn.NewError(svn.ErrFSCorrupt, "lock file is not a regular file")
	}
	f, openErr := root.OpenFile(relPath, mode|openRevFileFlags, 0)
	if openErr != nil {
		return nil, openErr //nolint:wrapcheck // caller inspects os.ErrNotExist / retries
	}
	fInfo, statErr := statRegularMetadataHandle(f)
	if statErr != nil {
		if errors.Is(statErr, errNotRegularMetadataFile) {
			return nil, svn.NewError(svn.ErrFSCorrupt, "lock file is not a regular file")
		}
		return nil, statErr
	}
	if !os.SameFile(st, fInfo) {
		_ = f.Close()
		return nil, svn.NewError(svn.ErrFSCorrupt, "lock file is not a regular file")
	}
	return f, nil
}

func openVerifiedSubRoot(cur *os.Root, seg, corruptMsg string, beforeOpen func(string)) (*os.Root, error) {
	st, err := cur.Lstat(seg)
	if err != nil {
		return nil, fmt.Errorf("stat directory %s: %w", seg, err)
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
		return nil, svn.NewError(svn.ErrFSCorrupt, corruptMsg)
	}
	if beforeOpen != nil {
		beforeOpen(seg)
	}
	next, err := cur.OpenRoot(seg)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
			return nil, fmt.Errorf("open directory %s: %w", seg, err)
		}
		return nil, svn.Wrap(svn.ErrFSCorrupt, corruptMsg, err)
	}
	nextInfo, statErr := next.Stat(".")
	if statErr != nil || !nextInfo.IsDir() || !os.SameFile(st, nextInfo) {
		_ = next.Close()
		return nil, svn.NewError(svn.ErrFSCorrupt, corruptMsg)
	}
	return next, nil
}

func lstatRegularPermNoFollowInRoot(root *os.Root, relPath, corruptMsg string) (os.FileMode, error) {
	return lstatRegularPermViaOpenRoot(root, relPath, corruptMsg, nil)
}

func lstatRegularPermViaOpenRoot(root *os.Root, relPath, corruptMsg string, beforeOpen func(string)) (os.FileMode, error) {
	cur := root
	ownCur := false
	defer func() {
		if ownCur {
			_ = cur.Close()
		}
	}()
	for seg := range strings.SplitSeq(filepath.ToSlash(filepath.Dir(filepath.Clean(relPath))), "/") {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			return 0, svn.NewError(svn.ErrFSCorrupt, corruptMsg)
		}
		next, err := openVerifiedSubRoot(cur, seg, corruptMsg, beforeOpen)
		if err != nil {
			return 0, err
		}
		if ownCur {
			_ = cur.Close()
		}
		cur = next
		ownCur = true
	}
	base := filepath.Base(relPath)
	info, statErr := cur.Lstat(base)
	if statErr != nil {
		return 0, fmt.Errorf("stat %s: %w", relPath, statErr)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return 0, svn.NewError(svn.ErrFSCorrupt, corruptMsg)
	}
	return info.Mode().Perm(), nil
}
