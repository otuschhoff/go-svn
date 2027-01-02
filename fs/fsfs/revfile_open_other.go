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

func hasSingleHardLinkPlatform(_ os.FileInfo) bool {
	return false
}

func openPinnedSubRootOther(root *os.Root, relDir string) (*os.Root, bool, error) {
	dInfo, err := root.Lstat(relDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil || dInfo.Mode()&os.ModeSymlink != 0 || !dInfo.IsDir() {
		return nil, false, errNotRegularMetadataFile
	}
	subRoot, err := root.OpenRoot(relDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err //nolint:wrapcheck // caller treats any error as fail-closed
	}
	return subRoot, true, nil
}

func aliasesProtorevLocksInRootOther(dbRoot *os.Root, info os.FileInfo) bool {
	protoRoot, present, pErr := openPinnedSubRootOther(dbRoot, "txn-protorevs")
	if pErr != nil {
		return true
	}
	if !present {
		return false
	}
	defer func() { _ = protoRoot.Close() }()
	dirFile, err := protoRoot.Open(".")
	if err != nil {
		return true
	}
	names, rErr := dirFile.Readdirnames(-1)
	_ = dirFile.Close()
	if rErr != nil {
		return true
	}
	for _, name := range names {
		if !strings.HasSuffix(name, ".rev-lock") {
			continue
		}
		lockInfo, lErr := protoRoot.Lstat(name)
		if lErr != nil {
			if !errors.Is(lErr, os.ErrNotExist) {
				return true
			}
			continue
		}
		if os.SameFile(info, lockInfo) {
			return true
		}
	}
	return false
}

func aliasesLegacyTxnLocksInRootOther(dbRoot *os.Root, info os.FileInfo) bool {
	txnsRoot, present, tErr := openPinnedSubRootOther(dbRoot, "transactions")
	if tErr != nil {
		return true
	}
	if !present {
		return false
	}
	defer func() { _ = txnsRoot.Close() }()
	dirFile, err := txnsRoot.Open(".")
	if err != nil {
		return true
	}
	names, rErr := dirFile.Readdirnames(-1)
	_ = dirFile.Close()
	if rErr != nil {
		return true
	}
	for _, name := range names {
		if !strings.HasSuffix(name, ".txn") {
			continue
		}
		txnRoot, txnPresent, subErr := openPinnedSubRootOther(txnsRoot, name)
		if subErr != nil {
			return true
		}
		if !txnPresent {
			continue
		}
		lockInfo, lErr := txnRoot.Lstat("rev-lock")
		_ = txnRoot.Close()
		if lErr != nil {
			if !errors.Is(lErr, os.ErrNotExist) {
				return true
			}
			continue
		}
		if os.SameFile(info, lockInfo) {
			return true
		}
	}
	return false
}

func aliasesTxnLocksPlatform(dbRoot *os.Root, info os.FileInfo) bool {
	return aliasesProtorevLocksInRootOther(dbRoot, info) || aliasesLegacyTxnLocksInRootOther(dbRoot, info)
}

type metadataRetryState struct{}

func registerRevFileCachePlatform(_ *revFileCache) {}

func retireRevFileHandlePlatform(_ string, _ string, _, _ uint64, f *os.File, _ bool, _ bool) error {
	if f == nil {
		return nil
	}
	return f.Close() //nolint:wrapcheck // caller wraps if needed
}

func openRevisionPlatformOnce(dbDir, relPath string, retries int) (*os.File, uint64, uint64, bool, bool, error) {
	dbRoot, rootErr := os.OpenRoot(dbDir)
	if rootErr != nil {
		if shouldRetryConfinedOpen(rootErr, retries) {
			return nil, 0, 0, false, true, nil
		}
		return nil, 0, 0, false, false, fmt.Errorf("open repository db root: %w", rootErr)
	}
	defer func() { _ = dbRoot.Close() }()
	lstatInfo, lErr := lstatRegularRevInRoot(dbRoot, relPath)
	if lErr != nil {
		if errors.Is(lErr, errNotRegularMetadataFile) {
			return nil, 0, 0, false, false, corruptIndex("revision file is not a regular file")
		}
		if shouldRetryConfinedOpen(lErr, retries) {
			return nil, 0, 0, false, true, nil
		}
		return nil, 0, 0, false, false, lErr
	}
	if aliasesDBLockFile(dbRoot, lstatInfo) {
		return nil, 0, 0, false, false, corruptIndex("revision file is not a regular file")
	}
	f, openErr := openNoFollowInRoot(dbRoot, relPath, os.O_RDONLY)
	if openErr != nil {
		if errors.Is(openErr, svn.ErrFSCorrupt) {
			return nil, 0, 0, false, false, corruptIndex("revision file is not a regular file")
		}
		if shouldRetryConfinedOpen(openErr, retries) {
			return nil, 0, 0, false, true, nil
		}
		return nil, 0, 0, false, false, openErr
	}
	fInfo, statErr := statRegularMetadataHandle(f)
	if statErr != nil {
		if errors.Is(statErr, errNotRegularMetadataFile) {
			return nil, 0, 0, false, false, corruptIndex("revision file is not a regular file")
		}
		return nil, 0, 0, false, false, statErr
	}
	if !os.SameFile(lstatInfo, fInfo) || aliasesDBLockFile(dbRoot, fInfo) {
		_ = f.Close()
		return nil, 0, 0, false, false, corruptIndex("revision file is not a regular file")
	}
	return f, 0, 0, false, false, nil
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

func openVerifiedMetadataPlatformOnce(dbDir, cleanName string, _ *metadataRetryState, retries int) (*os.File, os.FileInfo, func() error, bool, error) {
	if preErr := checkMetadataTargetBeforeOpenOther(dbDir, cleanName); preErr != nil {
		if shouldRetryConfinedOpen(preErr, retries) {
			return nil, nil, nil, true, nil
		}
		return nil, nil, nil, false, preErr
	}
	f, openErr := openMetadataOnce(cleanName)
	if openErr != nil {
		retry, finalErr := checkPlatformMetadataOpenError(cleanName, openErr, retries)
		return nil, nil, nil, retry, finalErr
	}
	info, statErr := statRegularMetadataHandle(f)
	if statErr != nil {
		return nil, nil, nil, false, statErr
	}
	aliased, aErr := aliasesMetadataLockOther(dbDir, info)
	if aErr != nil {
		_ = f.Close()
		return nil, nil, nil, false, aErr
	}
	if aliased {
		_ = f.Close()
		return nil, nil, nil, false, errNotRegularMetadataFile
	}
	return f, info, f.Close, false, nil
}
