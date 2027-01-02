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

// PurgeTransactions aborts each named transaction in names, removing both its
// db/transactions/<name>.txn directory and any db/txn-protorevs/<name>.rev*
// staging files under os.OpenRoot confinement.
func (filesystem *FS) PurgeTransactions(ctx context.Context, names []string) error {
	if filesystem == nil {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		tx, err := filesystem.OpenTxn(ctx, name)
		if err != nil {
			return err
		}
		if err = tx.Abort(ctx); err != nil {
			return err
		}
	}
	return nil
}

// Hotcopy copies a consistent snapshot of filesystem to dstPath (matching
// Apache Subversion 1.15.0 libsvn_fs_fs/hotcopy.c:svn_fs_fs__hotcopy).
//
// When opts.Incremental is true and dstPath already exists, Hotcopy verifies
// matching FSFS format and repository UUID and copies only newly packed shards,
// revisions above destination HEAD, revprops, locks, node-origins, and
// rep-cache rows <= source snapshot HEAD before atomically advancing
// destination min-unpacked-rev and current.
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
	minUnpackedRaw, err := readMinUnpackedRevWithCtx(ctx.Done(), ctx.Err, filesystem.path, filesystem.format)
	if err != nil {
		return err
	}
	minUnpacked := svn.Revnum(minUnpackedRaw)

	if dstInfo, statErr := os.Stat(dstAbs); statErr == nil {
		if !opts.Incremental || !dstInfo.IsDir() {
			return os.ErrExist
		}
		return filesystem.hotcopyIncremental(ctx, dstAbs, youngest, minUnpacked, srcCurrentBytes)
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return fmt.Errorf("stat hotcopy destination: %w", statErr)
	}

	return filesystem.hotcopyFresh(ctx, dstAbs, youngest, minUnpacked, srcCurrentBytes)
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
	youngest, minUnpacked svn.Revnum,
	srcCurrentBytes []byte,
) error {
	if err := os.Mkdir(dstAbs, repoDirMode); err != nil { //nolint:gosec // G301: matches Create repository mode under process umask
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
	if err := filesystem.copyHotcopyPayload(ctx, dstAbs, 0, youngest, 0, minUnpacked, srcCurrentBytes); err != nil {
		return err
	}
	ok = true
	return nil
}

func (filesystem *FS) hotcopyIncremental(
	ctx context.Context,
	dstAbs string,
	youngest, minUnpacked svn.Revnum,
	srcCurrentBytes []byte,
) error {
	dstFS, err := Open(ctx, dstAbs)
	if err != nil {
		return err
	}
	dstFmt := dstFS.Format()
	dstUUID := dstFS.uuid
	dstInstance := dstFS.instanceID
	dstMin := dstFS.MinUnpackedRevision()
	dstYoungest, yErr := dstFS.YoungestRevision(ctx)
	_ = dstFS.Close()
	if yErr != nil {
		return yErr
	}
	if dstFmt != filesystem.format || dstUUID != filesystem.uuid || (filesystem.format.Number >= minLogAddressingFormat && dstInstance != filesystem.instanceID) {
		return svn.NewError(svn.ErrIncorrectParams, "incremental hotcopy destination does not match source format/UUID")
	}
	if dstYoungest > youngest {
		return svn.NewError(svn.ErrIncorrectParams, "incremental hotcopy destination is newer than source")
	}
	startRev := dstYoungest + 1
	return filesystem.copyHotcopyPayload(ctx, dstAbs, startRev, youngest, dstMin, minUnpacked, srcCurrentBytes)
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
		{"format", true},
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
	for _, optionalTree := range []string{"node-origins", "locks"} {
		if err = copyOptionalTreeInRoots(ctx, srcDBRoot, dstDBRoot, optionalTree); err != nil {
			return err
		}
	}
	if err = filesystem.copyHotcopyRepCache(ctx, dstAbs, youngest); err != nil {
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
	if filesystem.format.Layout != LayoutSharded || shardSize <= 0 || srcMinUnpacked <= dstMinUnpacked {
		return nil
	}
	for first := dstMinUnpacked; first < srcMinUnpacked; first += svn.Revnum(shardSize) {
		shard := strconv.FormatInt(int64(first)/shardSize, 10)
		if err := copyFlatDirInRoots(ctx, srcDBRoot, dstDBRoot, filepath.Join("revs", shard+".pack"), true); err != nil {
			return err
		}
		if filesystem.format.Number >= minPackedRevpropFormat && (first > 0 || shardSize > 1) {
			if err := copyFlatDirInRoots(ctx, srcDBRoot, dstDBRoot, filepath.Join("revprops", shard+".pack"), true); err != nil {
				return err
			}
		}
	}
	return nil
}

func (filesystem *FS) copyHotcopyRevsAndRevprops(
	ctx context.Context,
	srcDBRoot, dstDBRoot *os.Root,
	startRev, youngest, dstMinUnpacked, srcMinUnpacked svn.Revnum,
) error {
	if err := filesystem.copyHotcopyPackedShards(ctx, srcDBRoot, dstDBRoot, dstMinUnpacked, srcMinUnpacked); err != nil {
		return err
	}
	if startRev == 0 {
		r0PropRel := filesystem.unpackedShardRelative("revprops", 0)
		if err := copyRegularWithDirsInRoots(ctx, srcDBRoot, r0PropRel, dstDBRoot, r0PropRel, txnFileMode); err != nil {
			return err
		}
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
	propStart := startRev
	if filesystem.format.Number >= minPackedRevpropFormat && filesystem.format.Layout == LayoutSharded {
		propStart = max(propStart, max(srcMinUnpacked, 1))
	}
	for rev := max(propStart, 1); rev <= youngest; rev++ {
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
	if dir := filepath.Dir(dstRel); dir != "." && dir != "" {
		if err := dstRoot.MkdirAll(dir, repoDirMode); err != nil {
			return fmt.Errorf("mkdir %s: %w", dir, err)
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
		return fmt.Errorf("stat %s: %w", srcRel, lErr)
	}
	if srcInfo.Mode()&os.ModeSymlink != 0 || !srcInfo.Mode().IsRegular() {
		return svn.NewError(svn.ErrFSCorrupt, srcRel+" is not a regular file")
	}
	srcF, err := openNoFollowInRoot(srcRoot, srcRel, openRevFileFlags)
	if err != nil {
		return fmt.Errorf("open %s: %w", srcRel, err)
	}
	defer func() { _ = closeReaderPreservingProcessLocks(srcF) }()

	tmpRel := dstRel + ".hotcopy.tmp"
	if prevInfo, pErr := dstRoot.Lstat(dstRel); pErr == nil && prevInfo.Mode().IsRegular() {
		_, _ = setWindowsReadOnlyInRoot(dstRoot, dstRel, prevInfo, false)
	}
	dstF, err := dstRoot.OpenFile(tmpRel, os.O_RDWR|os.O_CREATE|os.O_TRUNC, txnFileMode)
	if err != nil {
		return fmt.Errorf("create %s: %w", tmpRel, err)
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
	return nil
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
	f, err := root.OpenFile(rel, os.O_RDWR|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return fmt.Errorf("create %s: %w", rel, err)
	}
	if _, err = f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("write %s: %w", rel, err)
	}
	if err = syncFile(f); err != nil {
		_ = f.Close()
		return fmt.Errorf("sync %s: %w", rel, err)
	}
	if err = f.Close(); err != nil {
		return fmt.Errorf("close %s: %w", rel, err)
	}
	return nil
}

func writeAtomicSyncedInRoot(root *os.Root, rel string, data []byte, perm os.FileMode) error {
	tmpRel := rel + ".hotcopy.tmp"
	if err := writeSyncedFileInRoot(root, tmpRel, data, perm); err != nil {
		return err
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

func (filesystem *FS) copyHotcopyRepCache(ctx context.Context, dstAbs string, youngest svn.Revnum) error {
	exists, err := filesystem.repCachePresentOnDisk()
	if err != nil || !exists {
		return err
	}
	if _, dErr := resolveRepCacheDriver(filesystem.repCacheDriver); dErr != nil {
		return nil
	}
	rows, closeSrc, err := filesystem.queryRepCacheRangeRows(ctx, 0, youngest)
	if err != nil {
		return err
	}
	defer closeSrc()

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
	sqlTx, err := dstFS.cache.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin destination rep-cache transaction: %w", err)
	}
	stmt := sqlTx.StmtContext(ctx, dstFS.cacheInsert)
	defer func() { _ = stmt.Close() }()
	for _, row := range rows {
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
