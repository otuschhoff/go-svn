package fsfs

import (
	"fmt"
	"os"
	"path/filepath"
)

// Single-process WebAssembly hosts rely on withKeyedLock's in-process
// mutex. There is no cross-process advisory locking on these targets.
func lockFile(*os.File) error    { return nil }
func tryLockFile(*os.File) error { return nil }
func lockBusy(error) bool        { return false }
func unlockFile(*os.File) error  { return nil }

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

func statDirHandleIdentity(canonDir string, dbRoot *os.Root) (os.FileInfo, string, error) {
	dirInfo, err := dbRoot.Stat(".")
	if err != nil {
		return nil, "", err //nolint:wrapcheck // caller wraps stat error
	}
	return dirInfo, canonDir, nil
}
