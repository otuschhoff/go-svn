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
	diskInfo, statErr := lstatRegularRevInRoot(dbRoot, relKey)
	if !revFileMatchesDisk(entry, diskInfo, statErr) {
		_ = dbRoot.Close()
		return false, false
	}
	singleLink := rootEntryHasSingleHardLinkPlatform(dbRoot, relKey, diskInfo)
	aliased, aErr := aliasesDBLockWithErrOther(dbRoot, diskInfo, !singleLink)
	_ = dbRoot.Close()
	if aErr != nil || aliased {
		return false, false
	}
	return true, false
}

func hasSingleHardLinkPlatform(_ os.FileInfo) bool {
	return false
}

func openPinnedSubRootOther(root *os.Root, relDir string) (*os.Root, bool, error) {
	dInfo, err := root.Lstat(relDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err //nolint:wrapcheck // caller inspects Windows sharing/access errors for retry
	}
	if dInfo.Mode()&os.ModeSymlink != 0 || !dInfo.IsDir() {
		return nil, false, errNotRegularMetadataFile
	}
	subRoot, err := root.OpenRoot(relDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err //nolint:wrapcheck // caller inspects Windows sharing/access errors for retry
	}
	return subRoot, true, nil
}

func aliasesProtorevLocksInRootOther(dbRoot *os.Root, info os.FileInfo) (bool, error) {
	protoRoot, present, pErr := openPinnedSubRootOther(dbRoot, "txn-protorevs")
	if pErr != nil || !present {
		return false, pErr
	}
	defer func() { _ = protoRoot.Close() }()
	dirFile, err := protoRoot.Open(".")
	if err != nil {
		return false, err //nolint:wrapcheck // caller classifies retry vs fail-closed
	}
	names, rErr := dirFile.Readdirnames(-1)
	_ = dirFile.Close()
	if rErr != nil {
		return false, rErr //nolint:wrapcheck // caller classifies retry vs fail-closed
	}
	for _, name := range names {
		if !strings.HasSuffix(name, ".rev-lock") {
			continue
		}
		lockInfo, lErr := protoRoot.Lstat(name)
		if lErr != nil {
			if errors.Is(lErr, os.ErrNotExist) {
				continue
			}
			return false, lErr //nolint:wrapcheck // caller classifies retry vs fail-closed
		}
		if os.SameFile(info, lockInfo) {
			return true, nil
		}
	}
	return false, nil
}

func aliasesLegacyTxnLocksInRootOther(dbRoot *os.Root, info os.FileInfo) (bool, error) {
	txnsRoot, present, tErr := openPinnedSubRootOther(dbRoot, "transactions")
	if tErr != nil || !present {
		return false, tErr
	}
	defer func() { _ = txnsRoot.Close() }()
	dirFile, err := txnsRoot.Open(".")
	if err != nil {
		return false, err //nolint:wrapcheck // caller classifies retry vs fail-closed
	}
	names, rErr := dirFile.Readdirnames(-1)
	_ = dirFile.Close()
	if rErr != nil {
		return false, rErr //nolint:wrapcheck // caller classifies retry vs fail-closed
	}
	for _, name := range names {
		if !strings.HasSuffix(name, ".txn") {
			continue
		}
		txnRoot, txnPresent, subErr := openPinnedSubRootOther(txnsRoot, name)
		if subErr != nil {
			return false, subErr
		}
		if !txnPresent {
			continue
		}
		lockInfo, lErr := txnRoot.Lstat("rev-lock")
		_ = txnRoot.Close()
		if lErr != nil {
			if errors.Is(lErr, os.ErrNotExist) {
				continue
			}
			return false, lErr //nolint:wrapcheck // caller classifies retry vs fail-closed
		}
		if os.SameFile(info, lockInfo) {
			return true, nil
		}
	}
	return false, nil
}

func aliasesDBLockWithErrOther(dbRoot *os.Root, info os.FileInfo, includeTxnDirs bool) (bool, error) {
	if info == nil {
		return false, nil
	}
	for _, lockName := range [...]string{
		"write-lock",
		"txn-current-lock",
		"pack-lock",
		"rev-prop-atomicsMutex",
		"locks/write-lock",
		"rep-cache.db",
		"rep-cache.db-journal",
		"rep-cache.db-wal",
		"rep-cache.db-shm",
	} {
		lockInfo, err := dbRoot.Lstat(lockName)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return false, err //nolint:wrapcheck // caller classifies retry vs fail-closed
		}
		if os.SameFile(info, lockInfo) {
			return true, nil
		}
	}
	if !includeTxnDirs {
		return false, nil
	}
	if aliased, err := aliasesProtorevLocksInRootOther(dbRoot, info); aliased || err != nil {
		return aliased, err
	}
	return aliasesLegacyTxnLocksInRootOther(dbRoot, info)
}

func aliasesTxnLocksPlatform(dbRoot *os.Root, info os.FileInfo) bool {
	if pAliased, pErr := aliasesProtorevLocksInRootOther(dbRoot, info); pErr != nil || pAliased {
		return true
	}
	lAliased, lErr := aliasesLegacyTxnLocksInRootOther(dbRoot, info)
	return lErr != nil || lAliased
}

func registerRevFileCachePlatform(_ *revFileCache) {}

func registerOwnReaderFilePlatform(_ *os.File) {}

func retireRevFileHandlePlatform(_ string, _ string, _, _ uint64, f *os.File, _ bool, _ bool) error {
	if f == nil {
		return nil
	}
	return f.Close() //nolint:wrapcheck // caller wraps if needed
}

func checkRevAliasInDBRootOther(dbRoot *os.Root, info os.FileInfo, includeTxnDirs bool, retries int) (bool, error) {
	aliased, err := aliasesDBLockWithErrOther(dbRoot, info, includeTxnDirs)
	if err != nil {
		if shouldRetryConfinedOpen(err, retries) {
			return true, nil
		}
		return false, corruptIndex("revision file is not a regular file")
	}
	if aliased {
		return false, corruptIndex("revision file is not a regular file")
	}
	return false, nil
}

func verifyOpenedRevHandleOther(dbRoot *os.Root, f *os.File, lstatInfo os.FileInfo, retries int) (*os.File, bool, error) {
	fInfo, statErr := statRegularMetadataHandle(f)
	if statErr != nil {
		if errors.Is(statErr, errNotRegularMetadataFile) {
			return nil, false, corruptIndex("revision file is not a regular file")
		}
		return nil, false, statErr
	}
	if !os.SameFile(lstatInfo, fInfo) {
		_ = f.Close()
		return nil, false, corruptIndex("revision file is not a regular file")
	}
	postSingle := fileHandleHasSingleHardLinkPlatform(f)
	if retry, aErr := checkRevAliasInDBRootOther(dbRoot, fInfo, !postSingle, retries); retry || aErr != nil {
		_ = f.Close()
		return nil, retry, aErr
	}
	return f, false, nil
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
	preSingle := rootEntryHasSingleHardLinkPlatform(dbRoot, relPath, lstatInfo)
	if retry, aErr := checkRevAliasInDBRootOther(dbRoot, lstatInfo, !preSingle, retries); retry || aErr != nil {
		return nil, 0, 0, false, retry, aErr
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
	verified, retry, vErr := verifyOpenedRevHandleOther(dbRoot, f, lstatInfo, retries)
	return verified, 0, 0, false, retry, vErr
}

func resolvedInsideDBTxnDirs(dbDir, targetPath string) bool {
	if dbDir == "" || targetPath == "" {
		return false
	}
	dbReal := dbDir
	if r, err := filepath.EvalSymlinks(dbDir); err == nil {
		dbReal = r
	}
	targetReal := targetPath
	if r, err := filepath.EvalSymlinks(targetPath); err == nil {
		targetReal = r
	}
	rel, err := filepath.Rel(dbReal, targetReal)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	first, _, _ := strings.Cut(filepath.ToSlash(rel), "/")
	return strings.EqualFold(first, "txn-protorevs") || strings.EqualFold(first, "transactions")
}

func aliasesMetadataLockOther(dbDir string, info os.FileInfo, includeTxnDirs bool) (bool, error) {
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
	aliased, aErr := aliasesDBLockWithErrOther(dbRoot, info, includeTxnDirs)
	_ = dbRoot.Close()
	return aliased, aErr
}

func checkMetadataTargetBeforeOpenOther(dbDir, cleanName string) error {
	resolved, evalErr := filepath.EvalSymlinks(cleanName)
	if evalErr != nil {
		return nil //nolint:nilerr // defer openMetadataOnce error classification
	}
	if resolvedInsideDBTxnDirs(dbDir, resolved) {
		return errNotRegularMetadataFile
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
	preSingle := pathHasSingleHardLinkPlatform(resolved)
	aliased, aErr := aliasesMetadataLockOther(dbDir, info, !preSingle)
	if aErr != nil {
		return aErr
	}
	if aliased {
		return errNotRegularMetadataFile
	}
	return nil
}

func openVerifiedMetadataPlatformOnce(dbDir, cleanName string, retries int) (*os.File, os.FileInfo, func() error, bool, error) {
	if preErr := checkMetadataTargetBeforeOpenOther(dbDir, cleanName); preErr != nil {
		if shouldRetryConfinedOpen(preErr, retries) {
			return nil, nil, nil, true, nil
		}
		return nil, nil, nil, false, errNotRegularMetadataFile
	}
	f, openErr := openMetadataOnce(cleanName)
	if openErr != nil {
		retry, finalErr := checkPlatformMetadataOpenError(cleanName, openErr, retries)
		return nil, nil, nil, retry, finalErr
	}
	if resolvedInsideDBTxnDirs(dbDir, cleanName) {
		_ = f.Close()
		return nil, nil, nil, false, errNotRegularMetadataFile
	}
	postSingle := fileHandleHasSingleHardLinkPlatform(f)
	info, statErr := statRegularMetadataHandle(f)
	if statErr != nil {
		return nil, nil, nil, false, statErr
	}
	aliased, aErr := aliasesMetadataLockOther(dbDir, info, !postSingle)
	if aErr != nil {
		_ = f.Close()
		if shouldRetryConfinedOpen(aErr, retries) {
			return nil, nil, nil, true, nil
		}
		return nil, nil, nil, false, errNotRegularMetadataFile
	}
	if aliased {
		_ = f.Close()
		return nil, nil, nil, false, errNotRegularMetadataFile
	}
	return f, info, f.Close, false, nil
}
