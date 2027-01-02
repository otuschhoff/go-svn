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

const openRevFileFlags = os.O_RDONLY

func openMetadataPath(p string) (*os.File, error) {
	return os.OpenFile(p, openRevFileFlags, 0) //nolint:gosec,wrapcheck // repository metadata path cleaned by openMetadataDescriptor
}

func openMetadataOnce(cleanName string) (*os.File, error) {
	if !strings.Contains(cleanName, "..") {
		return openMetadataPath(cleanName)
	}
	resolved, evalErr := filepath.EvalSymlinks(cleanName)
	if evalErr != nil {
		return nil, evalErr //nolint:wrapcheck // caller classifies ErrNotExist and non-regular entries
	}
	if !strings.Contains(resolved, "..") {
		return openMetadataPath(resolved)
	}
	dirRoot, rootErr := os.OpenRoot(filepath.Dir(resolved))
	if rootErr != nil {
		return nil, rootErr //nolint:wrapcheck // caller classifies ErrNotExist and retries on Windows
	}
	f, openErr := dirRoot.OpenFile(filepath.Base(resolved), openRevFileFlags, 0)
	_ = dirRoot.Close()
	return f, openErr //nolint:wrapcheck // caller classifies ErrNotExist and retries on Windows
}

func lstatRegularRevInRoot(dbRoot *os.Root, relPath string) (os.FileInfo, error) {
	for dir := filepath.Dir(relPath); dir != "." && dir != ""; dir = filepath.Dir(dir) {
		dInfo, dErr := dbRoot.Lstat(dir)
		if dErr != nil {
			return nil, dErr //nolint:wrapcheck // caller inspects statErr
		}
		if dInfo.Mode()&os.ModeSymlink != 0 || !dInfo.IsDir() {
			return nil, errNotRegularMetadataFile
		}
	}
	info, err := dbRoot.Lstat(relPath)
	if err != nil {
		return nil, err //nolint:wrapcheck // caller inspects statErr
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, errNotRegularMetadataFile
	}
	return info, nil
}

func revFileCheckPlatform(dbDir, relKey string, entry *cachedRevFile) (bool, bool) {
	if entry == nil || entry.info == nil {
		return false, false
	}
	dbRoot, err := os.OpenRoot(dbDir)
	if err != nil {
		return false, false
	}
	aliased := aliasesDBLockFile(dbRoot, entry.info)
	var (
		diskInfo os.FileInfo
		statErr  error
	)
	if !aliased {
		diskInfo, statErr = lstatRegularRevInRoot(dbRoot, relKey)
	}
	_ = dbRoot.Close()
	if aliased {
		return false, false
	}
	return revFileMatchesDisk(entry, diskInfo, statErr), false
}

func retireCachedRevFilePlatform(_ string, f *os.File, _ os.FileInfo, _ bool) error {
	if f == nil {
		return nil
	}
	return f.Close() //nolint:wrapcheck // caller wraps if needed
}

func openRevisionPlatformOnce(dbDir, relPath string, retries int) (*os.File, bool, error) {
	dbRoot, rootErr := os.OpenRoot(dbDir)
	if rootErr != nil {
		if shouldRetryConfinedOpen(rootErr, retries) {
			return nil, true, nil
		}
		return nil, false, fmt.Errorf("open repository db root: %w", rootErr)
	}
	defer func() { _ = dbRoot.Close() }()
	lstatInfo, lErr := lstatRegularRevInRoot(dbRoot, relPath)
	if lErr != nil {
		if errors.Is(lErr, errNotRegularMetadataFile) {
			return nil, false, corruptIndex("revision file is not a regular file")
		}
		if shouldRetryConfinedOpen(lErr, retries) {
			return nil, true, nil
		}
		return nil, false, lErr
	}
	if aliasesDBLockFile(dbRoot, lstatInfo) {
		return nil, false, corruptIndex("revision file is not a regular file")
	}
	f, openErr := openNoFollowInRoot(dbRoot, relPath, os.O_RDONLY)
	if openErr != nil {
		if errors.Is(openErr, svn.ErrFSCorrupt) {
			return nil, false, corruptIndex("revision file is not a regular file")
		}
		if shouldRetryConfinedOpen(openErr, retries) {
			return nil, true, nil
		}
		return nil, false, openErr
	}
	fInfo, statErr := statRegularMetadataHandle(f)
	if statErr != nil {
		if errors.Is(statErr, errNotRegularMetadataFile) {
			return nil, false, corruptIndex("revision file is not a regular file")
		}
		return nil, false, statErr
	}
	if !os.SameFile(lstatInfo, fInfo) || aliasesDBLockFile(dbRoot, fInfo) {
		_ = f.Close()
		return nil, false, corruptIndex("revision file is not a regular file")
	}
	return f, false, nil
}

func aliasesMetadataLockOther(dbDir string, info os.FileInfo) (bool, error) {
	if info == nil || dbDir == "" {
		return false, nil
	}
	dbRoot, err := os.OpenRoot(dbDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("open repository db root: %w", err)
	}
	aliased := aliasesDBLockFile(dbRoot, info)
	_ = dbRoot.Close()
	return aliased, nil
}

func checkMetadataTargetBeforeOpenOther(dbDir, cleanName string) error {
	resolved, evalErr := filepath.EvalSymlinks(cleanName)
	if evalErr != nil {
		return nil //nolint:nilerr // defer openMetadataOnce error classification
	}
	dirRoot, rootErr := os.OpenRoot(filepath.Dir(resolved))
	if rootErr != nil {
		return nil //nolint:nilerr // defer openMetadataOnce error classification
	}
	info, statErr := dirRoot.Stat(filepath.Base(resolved))
	_ = dirRoot.Close()
	if statErr != nil {
		return nil //nolint:nilerr // defer openMetadataOnce error classification
	}
	if !info.Mode().IsRegular() {
		return errNotRegularMetadataFile
	}
	aliased, aErr := aliasesMetadataLockOther(dbDir, info)
	if aErr != nil {
		return aErr
	}
	if aliased {
		return errNotRegularMetadataFile
	}
	return nil
}

func openVerifiedMetadataPlatformOnce(dbDir, cleanName string, retries int) (*os.File, os.FileInfo, bool, error) {
	if preErr := checkMetadataTargetBeforeOpenOther(dbDir, cleanName); preErr != nil {
		if shouldRetryConfinedOpen(preErr, retries) {
			return nil, nil, true, nil
		}
		return nil, nil, false, preErr
	}
	f, openErr := openMetadataOnce(cleanName)
	if openErr != nil {
		retry, finalErr := checkPlatformMetadataOpenError(cleanName, openErr, retries)
		return nil, nil, retry, finalErr
	}
	info, statErr := statRegularMetadataHandle(f)
	if statErr != nil {
		return nil, nil, false, statErr
	}
	aliased, aErr := aliasesMetadataLockOther(dbDir, info)
	if aErr != nil {
		_ = f.Close()
		return nil, nil, false, aErr
	}
	if aliased {
		_ = f.Close()
		return nil, nil, false, errNotRegularMetadataFile
	}
	return f, info, false, nil
}
