package fsfs

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/otuschhoff/go-svn/svn"
)

// Single-process WebAssembly hosts rely on withKeyedLock's in-process
// mutex. There is no cross-process advisory locking on these targets.
func lockFile(*os.File) error    { return nil }
func tryLockFile(*os.File) error { return nil }
func lockBusy(error) bool        { return false }
func unlockFile(*os.File) error  { return nil }

func closeReaderPreservingProcessLocks(f *os.File) error {
	if f == nil {
		return nil
	}
	return f.Close() //nolint:wrapcheck // caller wraps if needed
}

func physicalLockIdentity(name string) (string, error) {
	if _, err := os.Stat(name); err != nil {
		return "", err //nolint:wrapcheck // caller lockTargetKey checks errors.Is(err, os.ErrNotExist)
	}
	abs, err := filepath.Abs(name)
	if err != nil {
		return "", fmt.Errorf("abs %q: %w", name, err)
	}
	if resolved, evalErr := filepath.EvalSymlinks(abs); evalErr == nil {
		return resolved, nil
	}
	return abs, nil
}

func lstatRegularLockIdentity(name string) (os.FileInfo, string, error) {
	info, err := os.Lstat(name)
	if err != nil {
		return nil, "", err //nolint:wrapcheck // caller inspects os.ErrNotExist / wraps
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, "", svn.NewError(svn.ErrFSCorrupt, "repository lock file "+filepath.Base(name)+" is not a regular file")
	}
	dirAbs, err := filepath.Abs(filepath.Dir(name))
	if err != nil {
		return nil, "", fmt.Errorf("abs %q: %w", name, err)
	}
	if resolvedDir, evalErr := filepath.EvalSymlinks(dirAbs); evalErr == nil {
		dirAbs = resolvedDir
	}
	return info, filepath.Join(dirAbs, filepath.Base(name)), nil
}

func statDirHandleIdentity(canonDir string, dbRoot *os.Root) (os.FileInfo, string, error) {
	dirInfo, err := dbRoot.Stat(".")
	if err != nil {
		return nil, "", err //nolint:wrapcheck // caller wraps stat error
	}
	return dirInfo, canonDir, nil
}

func openReadOnlyPinNoFollow(root *os.Root, tmpRel string, tmpInfo os.FileInfo, corruptMsg string) (*os.File, error) {
	if err := verifyStagedEntryInRoot(root, tmpRel, tmpInfo, corruptMsg); err != nil {
		return nil, err
	}
	pin, err := openNoFollowInRoot(root, tmpRel, os.O_RDONLY)
	if err != nil {
		return nil, svn.Wrap(svn.ErrFSCorrupt, corruptMsg, err)
	}
	pinInfo, statErr := pin.Stat()
	if statErr != nil {
		_ = pin.Close()
		return nil, svn.NewError(svn.ErrFSCorrupt, corruptMsg)
	}
	if !os.SameFile(tmpInfo, pinInfo) {
		_ = pin.Close()
		return nil, svn.NewError(svn.ErrFSCorrupt, corruptMsg)
	}
	return pin, nil
}
