//go:build windows || js || wasip1

package fsfs

import (
	"errors"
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
