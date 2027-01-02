//go:build windows || js || wasip1

package fsfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/otuschhoff/go-svn/svn"
)

const (
	openRevFileFlags    = os.O_RDONLY
	dirScanBatchEntries = 256
)

func isProcessLockedFileInfoPlatform(_ os.FileInfo) bool {
	return false
}

func checkScanCtxOther(ctxErr func() error) error {
	if ctxErr != nil {
		return ctxErr()
	}
	return nil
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

func revFileCheckPlatform(dbDir, relKey string, entry *cachedRevFile) bool {
	if entry == nil || entry.info == nil {
		return false
	}
	dbRoot, err := os.OpenRoot(dbDir)
	if err != nil {
		return false
	}
	diskInfo, statErr := lstatRegularRevInRoot(dbRoot, relKey)
	if !revFileMatchesDisk(entry, diskInfo, statErr) {
		_ = dbRoot.Close()
		return false
	}
	singleLink := rootEntryHasSingleHardLinkPlatform(dbRoot, relKey, diskInfo)
	aliased, aErr := aliasesDBLockWithErrOther(nil, dbRoot, diskInfo, !singleLink)
	_ = dbRoot.Close()
	return aErr == nil && !aliased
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

func checkProtorevBatchOther(ctxErr func() error, protoRoot *os.Root, names []string, info os.FileInfo) (bool, error) {
	for _, name := range names {
		if !strings.HasSuffix(name, ".rev-lock") {
			continue
		}
		if cErr := checkScanCtxOther(ctxErr); cErr != nil {
			return false, cErr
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

func aliasesProtorevLocksInRootOther(ctxErr func() error, dbRoot *os.Root, info os.FileInfo) (bool, error) {
	protoRoot, present, pErr := openPinnedSubRootOther(dbRoot, "txn-protorevs")
	if pErr != nil || !present {
		return false, pErr
	}
	defer func() { _ = protoRoot.Close() }()
	dirFile, err := protoRoot.Open(".")
	if err != nil {
		return false, err //nolint:wrapcheck // caller classifies retry vs fail-closed
	}
	defer func() { _ = dirFile.Close() }()
	for {
		if cErr := checkScanCtxOther(ctxErr); cErr != nil {
			return false, cErr
		}
		names, rErr := dirFile.Readdirnames(dirScanBatchEntries)
		if aliased, bErr := checkProtorevBatchOther(ctxErr, protoRoot, names, info); aliased || bErr != nil {
			return aliased, bErr
		}
		if errors.Is(rErr, io.EOF) {
			return false, nil
		}
		if rErr != nil {
			return false, rErr //nolint:wrapcheck // caller classifies retry vs fail-closed
		}
	}
}

func checkLegacyTxnBatchOther(ctxErr func() error, txnsRoot *os.Root, names []string, info os.FileInfo) (bool, error) {
	for _, name := range names {
		if !strings.HasSuffix(name, ".txn") {
			continue
		}
		if cErr := checkScanCtxOther(ctxErr); cErr != nil {
			return false, cErr
		}
		txnRoot, txnPresent, subErr := openPinnedSubRootOther(txnsRoot, name)
		if subErr != nil || !txnPresent {
			if subErr != nil {
				return false, subErr
			}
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

func aliasesLegacyTxnLocksInRootOther(ctxErr func() error, dbRoot *os.Root, info os.FileInfo) (bool, error) {
	txnsRoot, present, tErr := openPinnedSubRootOther(dbRoot, "transactions")
	if tErr != nil || !present {
		return false, tErr
	}
	defer func() { _ = txnsRoot.Close() }()
	dirFile, err := txnsRoot.Open(".")
	if err != nil {
		return false, err //nolint:wrapcheck // caller classifies retry vs fail-closed
	}
	defer func() { _ = dirFile.Close() }()
	for {
		if cErr := checkScanCtxOther(ctxErr); cErr != nil {
			return false, cErr
		}
		names, rErr := dirFile.Readdirnames(dirScanBatchEntries)
		if aliased, bErr := checkLegacyTxnBatchOther(ctxErr, txnsRoot, names, info); aliased || bErr != nil {
			return aliased, bErr
		}
		if errors.Is(rErr, io.EOF) {
			return false, nil
		}
		if rErr != nil {
			return false, rErr //nolint:wrapcheck // caller classifies retry vs fail-closed
		}
	}
}

func aliasesDBLockWithErrOther(ctxErr func() error, dbRoot *os.Root, info os.FileInfo, includeTxnDirs bool) (bool, error) {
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
	if aliased, err := aliasesProtorevLocksInRootOther(ctxErr, dbRoot, info); aliased || err != nil {
		return aliased, err
	}
	return aliasesLegacyTxnLocksInRootOther(ctxErr, dbRoot, info)
}

func aliasesTxnLocksPlatform(dbRoot *os.Root, info os.FileInfo) bool {
	if pAliased, pErr := aliasesProtorevLocksInRootOther(nil, dbRoot, info); pErr != nil || pAliased {
		return true
	}
	lAliased, lErr := aliasesLegacyTxnLocksInRootOther(nil, dbRoot, info)
	return lErr != nil || lAliased
}

func checkRevAliasInDBRootOther(ctxErr func() error, dbRoot *os.Root, info os.FileInfo, includeTxnDirs bool, retries int) (bool, error) {
	aliased, err := aliasesDBLockWithErrOther(ctxErr, dbRoot, info, includeTxnDirs)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return false, err
		}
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

func verifyOpenedRevHandleOther(ctxErr func() error, dbRoot *os.Root, f *os.File, lstatInfo os.FileInfo, retries int) (*os.File, bool, error) {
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
	if retry, aErr := checkRevAliasInDBRootOther(ctxErr, dbRoot, fInfo, !postSingle, retries); retry || aErr != nil {
		_ = f.Close()
		return nil, retry, aErr
	}
	return f, false, nil
}

func openRevisionPlatformOnce(ctxErr func() error, dbDir, relPath string, retries int) (*os.File, uint64, uint64, bool, error) {
	dbRoot, rootErr := os.OpenRoot(dbDir)
	if rootErr != nil {
		if shouldRetryConfinedOpen(rootErr, retries) {
			return nil, 0, 0, true, nil
		}
		return nil, 0, 0, false, fmt.Errorf("open repository db root: %w", rootErr)
	}
	defer func() { _ = dbRoot.Close() }()
	lstatInfo, lErr := lstatRegularRevInRoot(dbRoot, relPath)
	if lErr != nil {
		if errors.Is(lErr, errNotRegularMetadataFile) {
			return nil, 0, 0, false, corruptIndex("revision file is not a regular file")
		}
		if shouldRetryConfinedOpen(lErr, retries) {
			return nil, 0, 0, true, nil
		}
		return nil, 0, 0, false, lErr
	}
	preSingle := rootEntryHasSingleHardLinkPlatform(dbRoot, relPath, lstatInfo)
	if retry, aErr := checkRevAliasInDBRootOther(ctxErr, dbRoot, lstatInfo, !preSingle, retries); retry || aErr != nil {
		return nil, 0, 0, retry, aErr
	}
	f, openErr := openNoFollowInRoot(dbRoot, relPath, os.O_RDONLY)
	if openErr != nil {
		if errors.Is(openErr, svn.ErrFSCorrupt) {
			return nil, 0, 0, false, corruptIndex("revision file is not a regular file")
		}
		if shouldRetryConfinedOpen(openErr, retries) {
			return nil, 0, 0, true, nil
		}
		return nil, 0, 0, false, openErr
	}
	verified, retry, vErr := verifyOpenedRevHandleOther(ctxErr, dbRoot, f, lstatInfo, retries)
	return verified, 0, 0, retry, vErr
}

func aliasesMetadataLockOther(ctxErr func() error, dbDir string, info os.FileInfo, includeTxnDirs bool) (bool, error) {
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
	aliased, aErr := aliasesDBLockWithErrOther(ctxErr, dbRoot, info, includeTxnDirs)
	_ = dbRoot.Close()
	return aliased, aErr
}

func classifyMetadataAliasCheckOther(ctxErr func() error, dbDir string, info os.FileInfo, includeTxnDirs bool, retries int) (bool, error) {
	aliased, aErr := aliasesMetadataLockOther(ctxErr, dbDir, info, includeTxnDirs)
	if aErr != nil {
		if errors.Is(aErr, context.Canceled) || errors.Is(aErr, context.DeadlineExceeded) {
			return false, aErr
		}
		if shouldRetryConfinedOpen(aErr, retries) {
			return true, nil
		}
		return false, errNotRegularMetadataFile
	}
	if aliased {
		return false, errNotRegularMetadataFile
	}
	return false, nil
}

func openPinnedResolvedMetadataOther(ctxErr func() error, dbDir, cleanName, resolved string, retries int) (*os.File, os.FileInfo, bool, error) {
	if resolvedInsideDBTxnDirs(dbDir, resolved) {
		return nil, nil, false, errNotRegularMetadataFile
	}
	dirRoot, rootErr := os.OpenRoot(filepath.Dir(resolved))
	if rootErr != nil {
		retry, finalErr := checkPlatformMetadataOpenError(cleanName, rootErr, retries)
		return nil, nil, retry, finalErr
	}
	defer func() { _ = dirRoot.Close() }()
	base := filepath.Base(resolved)
	preInfo, statErr := dirRoot.Lstat(base)
	if statErr != nil {
		retry, finalErr := checkPlatformMetadataOpenError(cleanName, statErr, retries)
		return nil, nil, retry, finalErr
	}
	if preInfo.Mode()&os.ModeSymlink != 0 || !preInfo.Mode().IsRegular() {
		return nil, nil, false, errNotRegularMetadataFile
	}
	preSingle := pathHasSingleHardLinkPlatform(resolved)
	if retry, aErr := classifyMetadataAliasCheckOther(ctxErr, dbDir, preInfo, !preSingle, retries); retry || aErr != nil {
		return nil, nil, retry, aErr
	}
	f, openErr := openNoFollowInRoot(dirRoot, base, openRevFileFlags)
	if openErr != nil {
		if errors.Is(openErr, svn.ErrFSCorrupt) {
			return nil, nil, retries < winMetadataOpenRetries, errNotRegularMetadataFile
		}
		retry, finalErr := checkPlatformMetadataOpenError(cleanName, openErr, retries)
		return nil, nil, retry, finalErr
	}
	postSingle := fileHandleHasSingleHardLinkPlatform(f)
	info, fStatErr := statRegularMetadataHandle(f)
	if fStatErr != nil {
		return nil, nil, false, fStatErr
	}
	if !os.SameFile(preInfo, info) {
		_ = f.Close()
		return nil, nil, retries < winMetadataOpenRetries, errNotRegularMetadataFile
	}
	if retry, postAErr := classifyMetadataAliasCheckOther(ctxErr, dbDir, info, !postSingle, retries); retry || postAErr != nil {
		_ = f.Close()
		return nil, nil, retry, postAErr
	}
	return f, info, false, nil
}

func openVerifiedMetadataPlatformOnce(ctxErr func() error, dbDir, cleanName string, retries int) (*os.File, os.FileInfo, func() error, bool, error) {
	resolved, evalErr := filepath.EvalSymlinks(cleanName)
	if evalErr != nil {
		retry, finalErr := checkPlatformMetadataOpenError(cleanName, evalErr, retries)
		return nil, nil, nil, retry, finalErr
	}
	f, info, retry, err := openPinnedResolvedMetadataOther(ctxErr, dbDir, cleanName, resolved, retries)
	if err != nil || retry || f == nil {
		return nil, nil, nil, retry, err
	}
	return f, info, f.Close, false, nil
}
