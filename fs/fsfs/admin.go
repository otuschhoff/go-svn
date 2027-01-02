package fsfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/svn"
)

var (
	_ fs.TxnAdmin  = (*FS)(nil)
	_ fs.Hotcopier = (*FS)(nil)
)

const (
	minHotcopyPackedFormat = 4
	hotcopyBufBytes        = 64 << 10
	hotcopyDirScanSize     = 256
	maxHotcopyPackRetries  = 4
)

func collectTxnBatchInRoot(txnsRoot *os.Root, batch []string, legacy bool, dst []string) ([]string, error) {
	for _, entry := range batch {
		name, ok := strings.CutSuffix(entry, ".txn")
		if !ok {
			continue
		}
		if !isValidListedTxnName(name, legacy) {
			return nil, svn.NewError(svn.ErrFSCorrupt, fmt.Sprintf("malformed transaction directory %q", entry))
		}
		info, sErr := txnsRoot.Lstat(entry)
		if errors.Is(sErr, os.ErrNotExist) {
			continue
		}
		if sErr != nil {
			return nil, fmt.Errorf("stat db/transactions/%s: %w", entry, sErr)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return nil, svn.NewError(svn.ErrFSCorrupt, fmt.Sprintf("db/transactions/%s is not a regular directory", entry))
		}
		dst = append(dst, name)
	}
	return dst, nil
}

// ListTransactions returns the sorted names of all uncommitted transactions in
// db/transactions (without the ".txn" suffix, matching svn_fs_list_transactions
// and [FS.OpenTxn]).
func (filesystem *FS) ListTransactions(ctx context.Context) ([]string, error) {
	if filesystem == nil {
		return nil, svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dbRoot, err := filesystem.openOptionalDBRoot()
	if err != nil || dbRoot == nil {
		return nil, err
	}
	defer func() { _ = dbRoot.Close() }()

	txnsInfo, lErr := dbRoot.Lstat("transactions")
	if errors.Is(lErr, os.ErrNotExist) {
		return nil, nil
	}
	if lErr != nil {
		return nil, fmt.Errorf("stat db/transactions: %w", lErr)
	}
	if txnsInfo.Mode()&os.ModeSymlink != 0 || !txnsInfo.IsDir() {
		return nil, svn.NewError(svn.ErrFSCorrupt, "db/transactions is not a regular directory")
	}
	txnsRoot, err := dbRoot.OpenRoot("transactions")
	if err != nil {
		return nil, fmt.Errorf("open db/transactions: %w", err)
	}
	defer func() { _ = txnsRoot.Close() }()

	dirF, err := txnsRoot.Open(".")
	if err != nil {
		return nil, fmt.Errorf("read db/transactions: %w", err)
	}
	defer func() { _ = dirF.Close() }()

	var names []string
	legacy := filesystem.format.Number < legacyTxnFormatCutoff
	for {
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		batch, rErr := dirF.Readdirnames(hotcopyDirScanSize)
		names, err = collectTxnBatchInRoot(txnsRoot, batch, legacy, names)
		if err != nil {
			return nil, err
		}
		if errors.Is(rErr, io.EOF) {
			break
		}
		if rErr != nil {
			return nil, fmt.Errorf("scan db/transactions: %w", rErr)
		}
	}
	slices.Sort(names)
	return names, nil
}

func isValidListedTxnName(name string, legacy bool) bool {
	return validTxnName(name) || (legacy && isLowerBase36(name))
}

// PurgeTransactions removes each named transaction's db/transactions/<name>.txn
// directory and any db/txn-protorevs/<name>.rev* staging files under
// os.OpenRoot confinement, including incomplete/crashed transactions whose
// internal metadata files were never finished.
func (filesystem *FS) PurgeTransactions(ctx context.Context, names []string) error {
	if filesystem == nil {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	legacy := filesystem.format.Number < legacyTxnFormatCutoff
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := filesystem.purgeOneTransaction(ctx, name, legacy); err != nil {
			return err
		}
	}
	return nil
}

func (filesystem *FS) purgeOneTransaction(ctx context.Context, name string, legacy bool) error {
	if !isValidListedTxnName(name, legacy) {
		return svn.NewError(svn.ErrFSNoSuchTransaction, "no such transaction "+name)
	}
	dbRoot, err := filesystem.openDBRoot()
	if err != nil {
		return err
	}
	defer func() { _ = dbRoot.Close() }()

	txnRel := filepath.Join("transactions", name+".txn")
	tInfo, lErr := dbRoot.Lstat(txnRel)
	if errors.Is(lErr, os.ErrNotExist) {
		return svn.NewError(svn.ErrFSNoSuchTransaction, "no such transaction "+name)
	}
	if lErr != nil {
		return fmt.Errorf("stat %s: %w", txnRel, lErr)
	}
	if tInfo.Mode()&os.ModeSymlink != 0 || !tInfo.IsDir() {
		return svn.NewError(svn.ErrFSCorrupt, txnRel+" is not a regular directory")
	}
	if legacy {
		return filesystem.purgeLegacyTransactionInRoot(ctx, dbRoot, txnRel)
	}
	return filesystem.purgeModernTransactionInRoot(ctx, dbRoot, name, txnRel)
}

func (filesystem *FS) purgeLegacyTransactionInRoot(ctx context.Context, dbRoot *os.Root, txnRel string) error {
	lockRel := filepath.Join(txnRel, "rev-lock")
	if _, err := dbRoot.Lstat(lockRel); err == nil {
		// Invalidate transaction files inside the try-lock, then close the lock
		// handle before removing rev-lock and txnRel (Windows open-handle rule).
		if lErr := filesystem.withRepoLock(ctx, lockRel, true, func() error {
			return removeTxnChildrenExceptLockInRoot(dbRoot, txnRel)
		}); lErr != nil {
			return lErr
		}
	}
	return removeTreeRecursiveInRoot(dbRoot, txnRel)
}

func removeTxnChildrenExceptLockInRoot(dbRoot *os.Root, txnRel string) error {
	sub, err := dbRoot.OpenRoot(txnRel)
	if err != nil {
		return fmt.Errorf("open %s: %w", txnRel, err)
	}
	defer func() { _ = sub.Close() }()
	dirF, err := sub.Open(".")
	if err != nil {
		return fmt.Errorf("read %s: %w", txnRel, err)
	}
	names, rErr := dirF.Readdirnames(-1)
	_ = dirF.Close()
	if rErr != nil {
		return fmt.Errorf("scan %s: %w", txnRel, rErr)
	}
	for _, n := range names {
		if n == "rev-lock" {
			continue
		}
		if err = removeTreeRecursiveInRoot(sub, n); err != nil {
			return err
		}
	}
	return nil
}

func (filesystem *FS) purgeModernTransactionInRoot(ctx context.Context, dbRoot *os.Root, name, txnRel string) error {
	protoRel := filepath.Join("txn-protorevs", name+".rev")
	lockRel := filepath.Join("txn-protorevs", name+".rev-lock")
	removeCore := func() error {
		if err := removeTreeRecursiveInRoot(dbRoot, txnRel); err != nil {
			return err
		}
		return removeIfRegularInRoot(dbRoot, protoRel)
	}
	if _, err := dbRoot.Lstat(lockRel); err == nil {
		if lErr := filesystem.withRepoLock(ctx, lockRel, true, removeCore); lErr != nil {
			return lErr
		}
		return removeIfRegularInRoot(dbRoot, lockRel)
	}
	return removeCore()
}

func removeIfRegularInRoot(root *os.Root, rel string) error {
	info, err := root.Lstat(rel)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat %s: %w", rel, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return svn.NewError(svn.ErrFSCorrupt, rel+" is not a regular file")
	}
	_, _ = setWindowsReadOnlyInRoot(root, rel, info, false)
	if err = root.Remove(rel); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", rel, err)
	}
	return nil
}

// Hotcopy copies a consistent snapshot of the FSFS filesystem layer (db/ and
// top-level format, matching Apache Subversion 1.15.0 libsvn_fs_fs/hotcopy.c:
// svn_fs_fs__hotcopy; repository-level hooks/ and conf/ belong to the repos
// layer) to dstPath.
//
// When opts.Incremental is true and dstPath already exists, Hotcopy locks the
// destination, verifies matching FSFS format and repository UUID, copies newly
// packed shards and revisions above destination HEAD, refreshes mutable
// revprops through snapshot HEAD, and copies locks, node-origins, and new
// rep-cache rows before atomically advancing destination min-unpacked-rev and
// current.
func (filesystem *FS) Hotcopy(ctx context.Context, dstPath string, opts fs.HotcopyOptions) error {
	if filesystem == nil {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if dstPath == "" || strings.IndexByte(dstPath, 0) >= 0 {
		return svn.NewError(svn.ErrFSPathSyntax, "invalid hotcopy destination path")
	}
	dstAbs, err := filepath.Abs(dstPath)
	if err != nil {
		return fmt.Errorf("resolve hotcopy destination %q: %w", dstPath, err)
	}
	if sameRepoDirectory(filesystem.path, dstAbs) {
		return svn.NewError(svn.ErrIncorrectParams, "hotcopy source and destination are the same repository")
	}

	srcCurrentBytes, youngest, err := filesystem.snapshotHotcopyCurrent(ctx)
	if err != nil {
		return err
	}
	if dstInfo, statErr := os.Stat(dstAbs); statErr == nil {
		if !opts.Incremental || !dstInfo.IsDir() {
			return os.ErrExist
		}
		return filesystem.hotcopyIncremental(ctx, dstAbs, youngest, srcCurrentBytes)
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return fmt.Errorf("stat hotcopy destination: %w", statErr)
	}
	return filesystem.hotcopyFresh(ctx, dstAbs, youngest, srcCurrentBytes)
}

func sameRepoDirectory(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	ia, errA := os.Stat(a)
	ib, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(ia, ib)
}

func (filesystem *FS) snapshotHotcopyCurrent(ctx context.Context) ([]byte, svn.Revnum, error) {
	dbDir := filepath.Join(filesystem.path, "db")
	raw, err := readBoundedDBFileWithCtx(ctx.Done(), ctx.Err, dbDir, filepath.Join(dbDir, "current"), maxSmallMetadataBytes)
	if err != nil {
		return nil, svn.InvalidRevnum, err
	}
	line, _, _ := strings.Cut(strings.TrimSuffix(string(raw), "\r\n"), "\n")
	line = strings.TrimSuffix(line, "\r")
	revField, _, _ := strings.Cut(line, " ")
	rev64, ok := parseNonNegInt64([]byte(revField))
	if !ok {
		return nil, svn.InvalidRevnum, svn.NewError(svn.ErrFSCorrupt, "invalid db/current revision")
	}
	return raw, svn.Revnum(rev64), nil
}

func (filesystem *FS) hotcopyFresh(
	ctx context.Context,
	dstAbs string,
	youngest svn.Revnum,
	srcCurrentBytes []byte,
) error {
	if err := os.Mkdir(dstAbs, repoDirMode); err != nil {
		return err //nolint:wrapcheck // preserve *os.PathError
	}
	ok := false
	defer func() {
		if !ok {
			_ = os.RemoveAll(dstAbs)
		}
	}()
	if err := filesystem.seedHotcopySkeleton(ctx, dstAbs); err != nil {
		return err
	}
	if err := filesystem.copyHotcopyPayloadWithRetry(ctx, dstAbs, 0, youngest, 0, srcCurrentBytes); err != nil {
		return err
	}
	ok = true
	return nil
}

func (filesystem *FS) hotcopyIncremental(
	ctx context.Context,
	dstAbs string,
	youngest svn.Revnum,
	srcCurrentBytes []byte,
) error {
	dstFS, err := Open(ctx, dstAbs)
	if err != nil {
		return err
	}
	defer func() { _ = dstFS.Close() }()

	if dstFS.Format() != filesystem.format || dstFS.currentUUID() != filesystem.currentUUID() ||
		(filesystem.format.Number >= minLogAddressingFormat && dstFS.instanceID != filesystem.instanceID) {
		return svn.NewError(svn.ErrIncorrectParams, "incremental hotcopy destination does not match source format/UUID")
	}
	withLocks := func(fn func() error) error {
		if dstFS.format.Number >= minHotcopyPackedFormat && dstFS.format.Layout == LayoutSharded {
			return dstFS.withDBLock(ctx, "pack-lock", func() error {
				return dstFS.withDBLock(ctx, "write-lock", fn)
			})
		}
		return dstFS.withDBLock(ctx, "write-lock", fn)
	}
	return withLocks(func() error {
		dstYoungest, yErr := dstFS.YoungestRevision(ctx)
		if yErr != nil {
			return yErr
		}
		if dstYoungest > youngest {
			return svn.NewError(svn.ErrIncorrectParams, "incremental hotcopy destination is newer than source")
		}
		dstMinRaw, mErr := readMinUnpackedRevWithCtx(ctx.Done(), ctx.Err, dstAbs, dstFS.format)
		if mErr != nil {
			return mErr
		}
		return filesystem.copyHotcopyPayloadWithRetry(ctx, dstAbs, dstYoungest+1, youngest, svn.Revnum(dstMinRaw), srcCurrentBytes)
	})
}

func (filesystem *FS) copyHotcopyPayloadWithRetry(
	ctx context.Context,
	dstAbs string,
	startRev, youngest, dstMinUnpacked svn.Revnum,
	srcCurrentBytes []byte,
) error {
	var lastMin svn.Revnum = -1
	curBytes, curYoungest := srcCurrentBytes, youngest
	for range maxHotcopyPackRetries {
		minRaw, err := readMinUnpackedRevWithCtx(ctx.Done(), ctx.Err, filesystem.path, filesystem.format)
		if err != nil {
			return err
		}
		srcMin := svn.Revnum(minRaw)
		if srcMin < dstMinUnpacked {
			return svn.NewError(svn.ErrIncorrectParams, "incremental hotcopy destination is packed further than source")
		}
		if srcMin > curYoungest+1 {
			curBytes, curYoungest, err = filesystem.snapshotHotcopyCurrent(ctx)
			if err != nil {
				return err
			}
			if srcMin > curYoungest+1 {
				return svn.NewError(svn.ErrFSCorrupt, "source db/min-unpacked-rev exceeds HEAD+1")
			}
		}
		copyErr := filesystem.copyHotcopyPayload(ctx, dstAbs, startRev, curYoungest, dstMinUnpacked, srcMin, curBytes)
		if copyErr == nil {
			return nil
		}
		// If a concurrent Pack packed a shard while copying loose files, re-read
		// min-unpacked-rev and retry once it has advanced.
		if !errors.Is(copyErr, os.ErrNotExist) || srcMin == lastMin {
			return copyErr
		}
		lastMin = srcMin
	}
	return svn.NewError(svn.ErrFSCorrupt, "concurrent source shard packing prevented consistent hotcopy")
}

func createHotcopyDirsInRoot(dstRepoRoot *os.Root, formatNum int) error {
	dirs := []string{
		"db",
		filepath.Join("db", "revs"),
		filepath.Join("db", "revprops"),
		filepath.Join("db", "transactions"),
	}
	if formatNum >= legacyTxnFormatCutoff {
		dirs = append(dirs, filepath.Join("db", "txn-protorevs"))
	}
	for _, dir := range dirs {
		if err := dstRepoRoot.MkdirAll(dir, repoDirMode); err != nil {
			return fmt.Errorf("mkdir %s: %w", dir, err)
		}
	}
	return nil
}

func (filesystem *FS) seedHotcopySkeleton(ctx context.Context, dstAbs string) error {
	srcRepoRoot, err := os.OpenRoot(filesystem.path)
	if err != nil {
		return fmt.Errorf("open source repository root: %w", err)
	}
	defer func() { _ = srcRepoRoot.Close() }()

	dstRepoRoot, err := os.OpenRoot(dstAbs)
	if err != nil {
		return fmt.Errorf("open destination repository root: %w", err)
	}
	defer func() { _ = dstRepoRoot.Close() }()

	if err = copyRegularInRoots(ctx, srcRepoRoot, "format", dstRepoRoot, "format", txnFileMode, true); err != nil {
		return err
	}
	if err = createHotcopyDirsInRoot(dstRepoRoot, filesystem.format.Number); err != nil {
		return err
	}
	srcDBRoot, err := filesystem.openDBRoot()
	if err != nil {
		return err
	}
	defer func() { _ = srcDBRoot.Close() }()
	dstDBRoot, err := dstRepoRoot.OpenRoot("db")
	if err != nil {
		return fmt.Errorf("open destination db root: %w", err)
	}
	defer func() { _ = dstDBRoot.Close() }()
	return filesystem.seedHotcopyDBMetadata(ctx, srcDBRoot, dstDBRoot)
}

func (filesystem *FS) seedHotcopyDBMetadata(ctx context.Context, srcDBRoot, dstDBRoot *os.Root) error {
	for _, meta := range []struct {
		name     string
		required bool
	}{
		{"fs-type", true},
		{"format", filesystem.format.Number > 1},
		{"uuid", true},
		{"fsfs.conf", false},
	} {
		if err := copyRegularInRoots(ctx, srcDBRoot, meta.name, dstDBRoot, meta.name, txnFileMode, meta.required); err != nil {
			return err
		}
	}
	if filesystem.format.Number >= legacyTxnFormatCutoff {
		if err := writeSyncedFileInRoot(dstDBRoot, "txn-current", []byte("0\n"), txnFileMode); err != nil {
			return err
		}
	}
	if filesystem.format.Number >= minHotcopyPackedFormat && filesystem.format.Layout == LayoutSharded {
		if err := writeSyncedFileInRoot(dstDBRoot, "min-unpacked-rev", []byte("0\n"), txnFileMode); err != nil {
			return err
		}
	}
	initCurrent := "0\n"
	if filesystem.format.Number < legacyTxnFormatCutoff {
		initCurrent = "0 1 1\n"
	}
	return writeSyncedFileInRoot(dstDBRoot, "current", []byte(initCurrent), txnFileMode)
}

func (filesystem *FS) copyHotcopyPayload(
	ctx context.Context,
	dstAbs string,
	startRev, youngest, dstMinUnpacked, srcMinUnpacked svn.Revnum,
	srcCurrentBytes []byte,
) error {
	srcDBRoot, err := filesystem.openDBRoot()
	if err != nil {
		return err
	}
	defer func() { _ = srcDBRoot.Close() }()

	dstDBRoot, err := os.OpenRoot(filepath.Join(dstAbs, "db"))
	if err != nil {
		return fmt.Errorf("open destination db root: %w", err)
	}
	defer func() { _ = dstDBRoot.Close() }()

	if err = filesystem.copyHotcopyRevsAndRevprops(ctx, srcDBRoot, dstDBRoot, startRev, youngest, dstMinUnpacked, srcMinUnpacked); err != nil {
		return err
	}
	// Copy node-origins and locks without acquiring source db/write-lock
	// (matching Apache Subversion libsvn_fs_fs/hotcopy.c so read-only source
	// mounts remain hotcopyable without write permission on the source repo).
	for _, optionalTree := range []string{"node-origins", "locks"} {
		if err = copyOptionalTreeInRoots(ctx, srcDBRoot, dstDBRoot, optionalTree); err != nil {
			return err
		}
	}
	if err = filesystem.copyHotcopyRepCache(ctx, dstAbs, startRev, youngest); err != nil {
		return err
	}
	if filesystem.format.Number >= minHotcopyPackedFormat && filesystem.format.Layout == LayoutSharded {
		minBytes := strconv.AppendInt(nil, int64(srcMinUnpacked), 10)
		minBytes = append(minBytes, '\n')
		if err = writeAtomicSyncedInRoot(dstDBRoot, "min-unpacked-rev", minBytes, txnFileMode); err != nil {
			return err
		}
	}
	if err = writeAtomicSyncedInRoot(dstDBRoot, "current", srcCurrentBytes, txnFileMode); err != nil {
		return err
	}
	// Remove loose revision shards in destination superseded by newly copied packs.
	if filesystem.format.Layout == LayoutSharded && filesystem.format.ShardSize > 0 && srcMinUnpacked > dstMinUnpacked {
		shardSize := filesystem.format.ShardSize
		for first := dstMinUnpacked; first < srcMinUnpacked; first += svn.Revnum(shardSize) {
			shard := int64(first) / shardSize
			removeSupersededHotcopyShard(dstDBRoot, shard, shardSize, filesystem.format.Number >= minPackedRevpropFormat)
		}
	}
	return syncDirInDBRoot(dstDBRoot, ".")
}

func removeSupersededHotcopyShard(dstDBRoot *os.Root, shard, shardSize int64, packedRevprops bool) {
	shardStr := strconv.FormatInt(shard, 10)
	_ = removeDirFlatInRoot(dstDBRoot, filepath.Join("revs", shardStr))
	if !packedRevprops || (shard == 0 && shardSize <= 1) {
		return
	}
	if shard > 0 {
		_ = removeDirFlatInRoot(dstDBRoot, filepath.Join("revprops", shardStr))
		return
	}
	sub, err := dstDBRoot.OpenRoot(filepath.Join("revprops", shardStr))
	if err != nil {
		return
	}
	defer func() { _ = sub.Close() }()
	for i := int64(1); i < shardSize; i++ {
		name := strconv.FormatInt(i, 10)
		if info, lErr := sub.Lstat(name); lErr == nil && info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular() {
			_, _ = setWindowsReadOnlyInRoot(sub, name, info, false)
		}
		_ = sub.Remove(name)
	}
}

func removeDirFlatInRoot(root *os.Root, rel string) error {
	sub, err := root.OpenRoot(rel)
	if err != nil {
		return err //nolint:wrapcheck // best-effort cleanup
	}
	dirF, err := sub.Open(".")
	if err == nil {
		names, _ := dirF.Readdirnames(-1)
		_ = dirF.Close()
		for _, n := range names {
			if info, lErr := sub.Lstat(n); lErr == nil && info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular() {
				_, _ = setWindowsReadOnlyInRoot(sub, n, info, false)
			}
			_ = sub.Remove(n)
		}
	}
	_ = sub.Close()
	return root.Remove(rel) //nolint:wrapcheck // best-effort cleanup
}

func (filesystem *FS) copyHotcopyPackedShards(
	ctx context.Context,
	srcDBRoot, dstDBRoot *os.Root,
	dstMinUnpacked, srcMinUnpacked svn.Revnum,
) error {
	shardSize := filesystem.format.ShardSize
	if filesystem.format.Layout != LayoutSharded || shardSize <= 0 {
		return nil
	}
	// Immutable revision packs only need copying for newly packed shards.
	for first := dstMinUnpacked; first < srcMinUnpacked; first += svn.Revnum(shardSize) {
		shard := strconv.FormatInt(int64(first)/shardSize, 10)
		if err := copyFlatDirInRoots(ctx, srcDBRoot, dstDBRoot, filepath.Join("revs", shard+".pack"), true); err != nil {
			return err
		}
	}
	// Mutable revprop packs are refreshed across all packed shards [0 .. srcMinUnpacked)
	// via manifest-guided snapshots so revprop edits on older revisions are preserved.
	if filesystem.format.Number < minPackedRevpropFormat {
		return nil
	}
	for first := svn.Revnum(0); first < srcMinUnpacked; first += svn.Revnum(shardSize) {
		if first == 0 && shardSize <= 1 {
			continue
		}
		shard := strconv.FormatInt(int64(first)/shardSize, 10)
		if err := copyRevpropPackShardSnapshot(ctx, srcDBRoot, dstDBRoot, filepath.Join("revprops", shard+".pack"), int(shardSize), first == 0); err != nil {
			return err
		}
	}
	return nil
}

func copyUniqueManifestChunksInRoots(ctx context.Context, srcDBRoot, dstDBRoot *os.Root, packRel string, entries []string) (map[string]struct{}, bool, error) {
	seen := make(map[string]struct{}, 4)
	for _, chunkName := range entries {
		if _, ok := seen[chunkName]; ok {
			continue
		}
		seen[chunkName] = struct{}{}
		cErr := copyRegularInRoots(ctx, srcDBRoot, filepath.Join(packRel, chunkName), dstDBRoot, filepath.Join(packRel, chunkName), txnFileMode, true)
		if errors.Is(cErr, os.ErrNotExist) {
			return nil, true, nil
		}
		if cErr != nil {
			return nil, false, cErr
		}
	}
	return seen, false, nil
}

func pruneUnreferencedRevpropChunks(dstDBRoot *os.Root, packRel string, keep map[string]struct{}) {
	sub, err := dstDBRoot.OpenRoot(packRel)
	if err != nil {
		return
	}
	defer func() { _ = sub.Close() }()
	dirF, err := sub.Open(".")
	if err != nil {
		return
	}
	names, _ := dirF.Readdirnames(-1)
	_ = dirF.Close()
	for _, name := range names {
		if name == "manifest" {
			continue
		}
		if _, ok := keep[name]; ok {
			continue
		}
		_ = removeIfRegularInRoot(sub, name)
	}
}

func attemptRevpropPackShardSnapshot(
	ctx context.Context,
	srcDBRoot, dstDBRoot *os.Root,
	packRel, manifestRel string,
	expectedCount int,
) (bool, error) {
	manifestRaw, err := readRegularInRootBounded(srcDBRoot, manifestRel, maxPackManifestBytes)
	if err != nil {
		return false, err
	}
	entries, _, err := parseRevpropManifestBytes(manifestRaw, expectedCount)
	if err != nil {
		return false, err
	}
	if err = dstDBRoot.MkdirAll(packRel, repoDirMode); err != nil {
		return false, fmt.Errorf("mkdir %s: %w", packRel, err)
	}
	keepChunks, retrySplit, cErr := copyUniqueManifestChunksInRoots(ctx, srcDBRoot, dstDBRoot, packRel, entries)
	if cErr != nil || retrySplit {
		return retrySplit, cErr
	}
	manifestAfter, err := readRegularInRootBounded(srcDBRoot, manifestRel, maxPackManifestBytes)
	if err != nil {
		return false, err
	}
	if string(manifestAfter) != string(manifestRaw) {
		return true, nil
	}
	if err = writeAtomicSyncedInRoot(dstDBRoot, manifestRel, manifestRaw, txnFileMode); err != nil {
		return false, err
	}
	pruneUnreferencedRevpropChunks(dstDBRoot, packRel, keepChunks)
	return false, syncDirInDBRoot(dstDBRoot, packRel)
}

func copyRevpropPackShardSnapshot(
	ctx context.Context,
	srcDBRoot, dstDBRoot *os.Root,
	packRel string,
	shardSize int,
	isShardZero bool,
) error {
	expectedCount := shardSize
	if isShardZero {
		expectedCount = shardSize - 1
	}
	manifestRel := filepath.Join(packRel, "manifest")
	for range maxHotcopyPackRetries {
		if err := ctx.Err(); err != nil {
			return err
		}
		retrySplit, err := attemptRevpropPackShardSnapshot(ctx, srcDBRoot, dstDBRoot, packRel, manifestRel, expectedCount)
		if err != nil {
			return err
		}
		if !retrySplit {
			return nil
		}
	}
	return svn.NewError(svn.ErrFSCorrupt, "concurrent revprop pack split prevented consistent hotcopy of "+packRel)
}

func readRegularInRootBounded(root *os.Root, rel string, limit int64) ([]byte, error) {
	info, err := root.Lstat(rel)
	if err != nil {
		return nil, err //nolint:wrapcheck // caller inspects os.ErrNotExist
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, svn.NewError(svn.ErrFSCorrupt, rel+" is not a regular file")
	}
	f, err := openNoFollowInRoot(root, rel, openRevFileFlags)
	if err != nil {
		return nil, err
	}
	data, _, readErr := readBoundedRegularHandle(f, info, limit)
	return data, readErr
}

func (filesystem *FS) copyHotcopyRevsAndRevprops(
	ctx context.Context,
	srcDBRoot, dstDBRoot *os.Root,
	startRev, youngest, dstMinUnpacked, srcMinUnpacked svn.Revnum,
) error {
	if err := filesystem.copyHotcopyPackedShards(ctx, srcDBRoot, dstDBRoot, dstMinUnpacked, srcMinUnpacked); err != nil {
		return err
	}
	// Always refresh unpacked r0 revprop (even on incremental hotcopy) so
	// mutable r0 property edits are reflected in the destination.
	r0PropRel := filesystem.unpackedShardRelative("revprops", 0)
	if err := copyRegularWithDirsInRoots(ctx, srcDBRoot, r0PropRel, dstDBRoot, r0PropRel, txnFileMode); err != nil {
		return err
	}
	for rev := max(startRev, srcMinUnpacked); rev <= youngest; rev++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		revRel := filesystem.unpackedShardRelative("revs", rev)
		if err := copyRegularWithDirsInRoots(ctx, srcDBRoot, revRel, dstDBRoot, revRel, 0o444); err != nil {
			return err
		}
	}
	// Refresh all unpacked revprops [propStart .. youngest] regardless of
	// startRev because revprops on previously hotcopied revisions are mutable.
	propStart := svn.Revnum(1)
	if filesystem.format.Number >= minPackedRevpropFormat && filesystem.format.Layout == LayoutSharded {
		propStart = max(srcMinUnpacked, 1)
	}
	for rev := propStart; rev <= youngest; rev++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		propRel := filesystem.unpackedShardRelative("revprops", rev)
		if err := copyRegularWithDirsInRoots(ctx, srcDBRoot, propRel, dstDBRoot, propRel, txnFileMode); err != nil {
			return err
		}
	}
	return nil
}

func copyRegularWithDirsInRoots(ctx context.Context, srcRoot *os.Root, srcRel string, dstRoot *os.Root, dstRel string, perm os.FileMode) error {
	parentDir := filepath.Dir(dstRel)
	if parentDir == "." || parentDir == "" {
		return copyRegularInRoots(ctx, srcRoot, srcRel, dstRoot, dstRel, perm, true)
	}
	_, lErr := dstRoot.Lstat(parentDir)
	createdDir := errors.Is(lErr, os.ErrNotExist)
	if err := dstRoot.MkdirAll(parentDir, repoDirMode); err != nil {
		return fmt.Errorf("mkdir %s: %w", parentDir, err)
	}
	if createdDir {
		if err := syncDirInDBRoot(dstRoot, filepath.Dir(parentDir)); err != nil {
			return err
		}
	}
	return copyRegularInRoots(ctx, srcRoot, srcRel, dstRoot, dstRel, perm, true)
}

func copyFlatDirInRoots(ctx context.Context, srcRoot, dstRoot *os.Root, relDir string, required bool) error {
	info, err := srcRoot.Lstat(relDir)
	if errors.Is(err, os.ErrNotExist) && !required {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat %s: %w", relDir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return svn.NewError(svn.ErrFSCorrupt, relDir+" is not a regular directory")
	}
	if err = dstRoot.MkdirAll(relDir, repoDirMode); err != nil {
		return fmt.Errorf("mkdir %s: %w", relDir, err)
	}
	srcSub, err := srcRoot.OpenRoot(relDir)
	if err != nil {
		return fmt.Errorf("open %s: %w", relDir, err)
	}
	defer func() { _ = srcSub.Close() }()
	dstSub, err := dstRoot.OpenRoot(relDir)
	if err != nil {
		return fmt.Errorf("open destination %s: %w", relDir, err)
	}
	defer func() { _ = dstSub.Close() }()

	dirF, err := srcSub.Open(".")
	if err != nil {
		return fmt.Errorf("read %s: %w", relDir, err)
	}
	names, rErr := dirF.Readdirnames(-1)
	_ = dirF.Close()
	if rErr != nil {
		return fmt.Errorf("scan %s: %w", relDir, rErr)
	}
	for _, name := range names {
		if err = copyRegularInRoots(ctx, srcSub, name, dstSub, name, 0o444, true); err != nil {
			return err
		}
	}
	return syncDirInDBRoot(dstRoot, relDir)
}

func copyOptionalTreeInRoots(ctx context.Context, srcRoot, dstRoot *os.Root, relDir string) error {
	info, err := srcRoot.Lstat(relDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat %s: %w", relDir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return svn.NewError(svn.ErrFSCorrupt, relDir+" is not a regular directory")
	}
	if err = removeTreeRecursiveInRoot(dstRoot, relDir); err != nil {
		return err
	}
	return copyTreeRecursiveInRoots(ctx, srcRoot, dstRoot, relDir, 0)
}

func removeTreeRecursiveInRoot(root *os.Root, rel string) error {
	info, err := root.Lstat(rel)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat %s: %w", rel, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return root.Remove(rel) //nolint:wrapcheck // caller wraps if needed
	}
	if !info.IsDir() {
		_, _ = setWindowsReadOnlyInRoot(root, rel, info, false)
		return root.Remove(rel) //nolint:wrapcheck // caller wraps if needed
	}
	sub, err := root.OpenRoot(rel)
	if err != nil {
		return fmt.Errorf("open %s: %w", rel, err)
	}
	dirF, err := sub.Open(".")
	if err == nil {
		names, _ := dirF.Readdirnames(-1)
		_ = dirF.Close()
		for _, n := range names {
			if rmErr := removeTreeRecursiveInRoot(sub, n); rmErr != nil {
				_ = sub.Close()
				return rmErr
			}
		}
	}
	_ = sub.Close()
	return root.Remove(rel) //nolint:wrapcheck // caller wraps if needed
}

func copyOneTreeEntryInRoots(ctx context.Context, srcSub, dstSub *os.Root, relDir, name string, depth int) error {
	if name == "write-lock" {
		return nil
	}
	eInfo, lErr := srcSub.Lstat(name)
	if errors.Is(lErr, os.ErrNotExist) {
		return nil
	}
	if lErr != nil {
		return fmt.Errorf("stat %s/%s: %w", relDir, name, lErr)
	}
	if eInfo.Mode()&os.ModeSymlink != 0 {
		return svn.NewError(svn.ErrFSCorrupt, fmt.Sprintf("symlink %s/%s in repository metadata", relDir, name))
	}
	if eInfo.IsDir() {
		return copyTreeRecursiveInRoots(ctx, srcSub, dstSub, name, depth+1)
	}
	if eInfo.Mode().IsRegular() {
		return copyRegularInRoots(ctx, srcSub, name, dstSub, name, txnFileMode, false)
	}
	return nil
}

func copyTreeRecursiveInRoots(ctx context.Context, srcRoot, dstRoot *os.Root, relDir string, depth int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if depth > 16 {
		return svn.NewError(svn.ErrFSCorrupt, "repository metadata directory nesting too deep")
	}
	if err := dstRoot.MkdirAll(relDir, repoDirMode); err != nil {
		return fmt.Errorf("mkdir %s: %w", relDir, err)
	}
	srcSub, err := srcRoot.OpenRoot(relDir)
	if err != nil {
		return fmt.Errorf("open %s: %w", relDir, err)
	}
	defer func() { _ = srcSub.Close() }()
	dstSub, err := dstRoot.OpenRoot(relDir)
	if err != nil {
		return fmt.Errorf("open destination %s: %w", relDir, err)
	}
	defer func() { _ = dstSub.Close() }()

	dirF, err := srcSub.Open(".")
	if err != nil {
		return fmt.Errorf("read %s: %w", relDir, err)
	}
	names, rErr := dirF.Readdirnames(-1)
	_ = dirF.Close()
	if rErr != nil {
		return fmt.Errorf("scan %s: %w", relDir, rErr)
	}
	for _, name := range names {
		if err = copyOneTreeEntryInRoots(ctx, srcSub, dstSub, relDir, name, depth); err != nil {
			return err
		}
	}
	return syncDirInDBRoot(dstRoot, relDir)
}

func createExclusiveHotcopyTemp(root *os.Root, dstRel string, perm os.FileMode) (*os.File, string, error) {
	for range 16 {
		id, uErr := generateUUID()
		if uErr != nil {
			return nil, "", uErr
		}
		tmpRel := dstRel + ".hc-" + id + ".tmp"
		f, err := root.OpenFile(tmpRel, os.O_RDWR|os.O_CREATE|os.O_EXCL, perm)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return nil, "", fmt.Errorf("create %s: %w", tmpRel, err)
		}
		return f, tmpRel, nil
	}
	return nil, "", svn.NewError(svn.ErrFSCorrupt, "exhausted hotcopy staging names for "+dstRel)
}

func copyRegularInRoots(
	ctx context.Context,
	srcRoot *os.Root,
	srcRel string,
	dstRoot *os.Root,
	dstRel string,
	perm os.FileMode,
	required bool,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	srcInfo, lErr := srcRoot.Lstat(srcRel)
	if errors.Is(lErr, os.ErrNotExist) && !required {
		return nil
	}
	if lErr != nil {
		return lErr //nolint:wrapcheck // caller inspects os.ErrNotExist for concurrent pack retry
	}
	if srcInfo.Mode()&os.ModeSymlink != 0 || !srcInfo.Mode().IsRegular() {
		return svn.NewError(svn.ErrFSCorrupt, srcRel+" is not a regular file")
	}
	srcF, err := openNoFollowInRoot(srcRoot, srcRel, openRevFileFlags)
	if err != nil {
		return err
	}
	defer func() { _ = closeReaderPreservingProcessLocks(srcF) }()

	if prevInfo, pErr := dstRoot.Lstat(dstRel); pErr == nil && prevInfo.Mode().IsRegular() {
		_, _ = setWindowsReadOnlyInRoot(dstRoot, dstRel, prevInfo, false)
	}
	dstF, tmpRel, err := createExclusiveHotcopyTemp(dstRoot, dstRel, txnFileMode)
	if err != nil {
		return err
	}
	buf := make([]byte, hotcopyBufBytes)
	_, copyErr := copyWithCtx(ctx, dstF, srcF, buf)
	if copyErr == nil {
		copyErr = syncFile(dstF)
	}
	if copyErr == nil && perm != 0 {
		_ = dstF.Chmod(perm)
	}
	closeErr := dstF.Close()
	if copyErr != nil {
		_ = dstRoot.Remove(tmpRel)
		return copyErr
	}
	if closeErr != nil {
		_ = dstRoot.Remove(tmpRel)
		return fmt.Errorf("close %s: %w", tmpRel, closeErr)
	}
	if err = dstRoot.Rename(tmpRel, dstRel); err != nil {
		_ = dstRoot.Remove(tmpRel)
		return fmt.Errorf("publish %s: %w", dstRel, err)
	}
	return syncDirInDBRoot(dstRoot, filepath.Dir(dstRel))
}

func copyWithCtx(ctx context.Context, dst io.Writer, src io.Reader, buf []byte) (int64, error) {
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		n, rErr := src.Read(buf)
		if n > 0 {
			w, wErr := dst.Write(buf[:n])
			total += int64(w)
			if wErr != nil {
				return total, fmt.Errorf("write hotcopy stream: %w", wErr)
			}
		}
		if errors.Is(rErr, io.EOF) {
			return total, nil
		}
		if rErr != nil {
			return total, fmt.Errorf("read hotcopy stream: %w", rErr)
		}
	}
}

func writeSyncedFileInRoot(root *os.Root, rel string, data []byte, perm os.FileMode) error {
	return writeAtomicSyncedInRoot(root, rel, data, perm)
}

func writeAtomicSyncedInRoot(root *os.Root, rel string, data []byte, perm os.FileMode) error {
	f, tmpRel, err := createExclusiveHotcopyTemp(root, rel, perm)
	if err != nil {
		return err
	}
	_, wErr := f.Write(data)
	if wErr == nil {
		wErr = syncFile(f)
	}
	cErr := f.Close()
	if wErr != nil {
		_ = root.Remove(tmpRel)
		return fmt.Errorf("write %s: %w", tmpRel, wErr)
	}
	if cErr != nil {
		_ = root.Remove(tmpRel)
		return fmt.Errorf("close %s: %w", tmpRel, cErr)
	}
	if prevInfo, pErr := root.Lstat(rel); pErr == nil && prevInfo.Mode().IsRegular() {
		_, _ = setWindowsReadOnlyInRoot(root, rel, prevInfo, false)
	}
	if err := root.Rename(tmpRel, rel); err != nil {
		_ = root.Remove(tmpRel)
		return fmt.Errorf("publish %s: %w", rel, err)
	}
	return syncDirInDBRoot(root, filepath.Dir(rel))
}

func (filesystem *FS) copyHotcopyRepCache(ctx context.Context, dstAbs string, startRev, youngest svn.Revnum) error {
	if startRev > youngest {
		return nil
	}
	exists, err := filesystem.repCachePresentOnDisk()
	if err != nil || !exists {
		return err
	}
	if !hasRegisteredRepCacheDriver(filesystem.repCacheDriver) {
		return nil
	}
	dstFS := &FS{
		path:           dstAbs,
		format:         filesystem.format,
		repCacheDriver: filesystem.repCacheDriver,
	}
	dstFS.cacheMu.Lock()
	defer func() {
		_ = dstFS.closeRepCache()
		dstFS.cacheMu.Unlock()
	}()
	if err = dstFS.openRepCache(ctx); err != nil {
		return err
	}
	return filesystem.walkRepCacheRangeBatches(ctx, startRev, youngest, func(batch []verifiedRepCacheEntry) error {
		return insertHotcopyRepCacheBatch(ctx, dstFS, batch)
	})
}

func insertHotcopyRepCacheBatch(ctx context.Context, dstFS *FS, batch []verifiedRepCacheEntry) error {
	sqlTx, err := dstFS.cache.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin destination rep-cache transaction: %w", err)
	}
	stmt := sqlTx.StmtContext(ctx, dstFS.cacheInsert)
	defer func() { _ = stmt.Close() }()
	for _, row := range batch {
		if err = ctx.Err(); err != nil {
			_ = sqlTx.Rollback()
			return err
		}
		if _, err = stmt.ExecContext(ctx, row.hash, int64(row.revision), row.offset, row.size, row.expandedSz); err != nil {
			_ = sqlTx.Rollback()
			return fmt.Errorf("copy rep-cache entry %s: %w", row.hash, err)
		}
	}
	if err = sqlTx.Commit(); err != nil {
		return fmt.Errorf("commit destination rep-cache: %w", err)
	}
	return nil
}
