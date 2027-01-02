package fsfs

import (
	"bytes"
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"

	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	minPackedFormat       = 4
	packCopyBufBytes      = 64 << 10
	packFileMode          = 0o444
	packWritableDirMode   = 0o755
	maxPackShardRevisions = 1 << 20
)

var _ fs.Packer = (*FS)(nil)

// Pack packs all completed unpacked revision and revision-property shards in
// place (matching Apache Subversion 1.15.0 libsvn_fs_fs/pack.c:svn_fs_fs__pack).
//
// Formats 4 and 6 pack physical-addressed revision shards into
// db/revs/<shard>.pack/{pack,manifest}; formats 7 and 8 pack logical-addressed
// revision shards with merged multi-revision L2P and P2L indexes; formats 6–8
// additionally pack db/revprops/<shard>/* (preserving unpacked r0 revprops per
// revprops.c:325) into size-bounded db/revprops/<shard>.pack/ containers.
func (filesystem *FS) Pack(ctx context.Context, notify fs.PackNotifyFunc) error {
	if filesystem == nil {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if filesystem.format.Number < minPackedFormat || filesystem.format.Layout != LayoutSharded {
		return svn.NewError(
			svn.ErrFSUnsupportedFormat,
			fmt.Sprintf("FSFS format %d (%s layout) does not support packing", filesystem.format.Number, filesystem.format.Layout),
		)
	}
	shardSize := filesystem.format.ShardSize
	if shardSize <= 0 || shardSize > maxPackShardRevisions {
		return svn.NewError(svn.ErrFSCorrupt, "invalid FSFS shard size")
	}
	return filesystem.withDBLock(ctx, "pack-lock", func() error {
		return filesystem.packLocked(ctx, shardSize, notify)
	})
}

func (filesystem *FS) packLocked(ctx context.Context, shardSize int64, notify fs.PackNotifyFunc) error {
	youngest, err := filesystem.YoungestRevision(ctx)
	if err != nil {
		return err
	}
	minUnpackedRaw, err := readMinUnpackedRevWithCtx(ctx.Done(), ctx.Err, filesystem.path, filesystem.format)
	if err != nil {
		return err
	}
	if minUnpackedRaw < 0 || minUnpackedRaw%shardSize != 0 {
		return svn.NewError(svn.ErrFSCorrupt, "db/min-unpacked-rev is not aligned to shard size")
	}
	filesystem.advanceMinUnpackedRev(minUnpackedRaw)
	minUnpacked := svn.Revnum(minUnpackedRaw)

	dbRoot, err := filesystem.openDBRoot()
	if err != nil {
		return err
	}
	defer func() { _ = dbRoot.Close() }()

	for firstRev := minUnpacked; int64(youngest)-int64(firstRev)+1 >= shardSize; firstRev += svn.Revnum(shardSize) {
		if err = ctx.Err(); err != nil {
			return err
		}
		shard := int64(firstRev) / shardSize
		if err = filesystem.packOneShard(ctx, dbRoot, shard, firstRev, shardSize, notify); err != nil {
			return err
		}
	}
	return nil
}

func emitPackNotify(notify fs.PackNotifyFunc, shard int64, action fs.PackAction) error {
	if notify == nil {
		return nil
	}
	return notify(shard, action)
}

func (filesystem *FS) packOneShard(
	ctx context.Context,
	dbRoot *os.Root,
	shard int64,
	firstRev svn.Revnum,
	shardSize int64,
	notify fs.PackNotifyFunc,
) error {
	if err := emitPackNotify(notify, shard, fs.PackActionStart); err != nil {
		return err
	}
	if err := filesystem.stageRevisionPackShard(ctx, dbRoot, shard, firstRev, shardSize); err != nil {
		return err
	}
	packRevprops := filesystem.format.Number >= minPackedRevpropFormat && (shard > 0 || shardSize > 1)
	if packRevprops {
		if err := emitPackNotify(notify, shard, fs.PackActionStartRevprop); err != nil {
			return err
		}
	}
	nextMin := firstRev + svn.Revnum(shardSize)
	if err := filesystem.publishPackedShardUnderWriteLock(ctx, dbRoot, shard, firstRev, shardSize, nextMin, packRevprops); err != nil {
		return err
	}
	if packRevprops {
		if err := emitPackNotify(notify, shard, fs.PackActionEndRevprop); err != nil {
			return err
		}
	}
	filesystem.evictLooseShardHandles(shard, firstRev, shardSize)
	filesystem.removePackedLooseShardFiles(dbRoot, shard, firstRev, shardSize, packRevprops)
	return emitPackNotify(notify, shard, fs.PackActionEnd)
}

func (filesystem *FS) publishPackedShardUnderWriteLock(
	ctx context.Context,
	dbRoot *os.Root,
	shard int64,
	firstRev svn.Revnum,
	shardSize int64,
	nextMin svn.Revnum,
	packRevprops bool,
) error {
	return filesystem.withDBLock(ctx, "write-lock", func() error {
		curMin, err := readMinUnpackedRevWithCtx(ctx.Done(), ctx.Err, filesystem.path, filesystem.format)
		if err != nil {
			return err
		}
		if curMin != int64(firstRev) {
			return svn.NewError(svn.ErrFSCorrupt, "concurrent db/min-unpacked-rev change during pack")
		}
		if packRevprops {
			if err = filesystem.packRevpropShardInRoot(ctx, dbRoot, shard, firstRev, shardSize); err != nil {
				return err
			}
		}
		minBytes := strconv.AppendInt(nil, int64(nextMin), 10)
		minBytes = append(minBytes, '\n')
		if err = filesystem.replaceDBFileAtomicWith("min-unpacked-rev", minBytes, txnFileMode, nil); err != nil {
			return err
		}
		if err = syncDirInDBRoot(dbRoot, "."); err != nil {
			return err
		}
		filesystem.advanceMinUnpackedRev(int64(nextMin))
		return nil
	})
}

func resolveSourcePackModesInRoot(dbRoot *os.Root, srcShardRel, sampleFileRel string, readOnlyFile bool) (os.FileMode, os.FileMode) {
	dirMode := os.FileMode(packWritableDirMode)
	if dInfo, err := dbRoot.Lstat(srcShardRel); err == nil && dInfo.IsDir() {
		dirMode = dInfo.Mode() & (os.ModePerm | os.ModeSetgid)
	}
	fileMode := os.FileMode(txnFileMode)
	if readOnlyFile {
		fileMode = packFileMode
	}
	if fInfo, err := dbRoot.Lstat(sampleFileRel); err == nil && fInfo.Mode().IsRegular() {
		fileMode = fInfo.Mode().Perm()
		if readOnlyFile {
			fileMode &^= 0o222
		}
	}
	return dirMode, fileMode
}

func resetPackDirInRoot(dbRoot *os.Root, packDirRel string, dirMode os.FileMode) error {
	if err := removeAllInRoot(dbRoot, packDirRel); err != nil {
		return fmt.Errorf("clean stale %s: %w", packDirRel, err)
	}
	stageDirMode := (dirMode & os.ModePerm) | 0o700
	if err := dbRoot.MkdirAll(packDirRel, stageDirMode); err != nil {
		return fmt.Errorf("create %s: %w", packDirRel, err)
	}
	if dirMode != stageDirMode {
		_ = dbRoot.Chmod(packDirRel, dirMode|0o700)
	}
	return nil
}

func removeWritableEntryInRoot(root *os.Root, name string) error {
	if info, err := root.Lstat(name); err == nil && info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular() {
		_, _ = setWindowsReadOnlyInRoot(root, name, info, false)
	}
	if err := root.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err //nolint:wrapcheck // caller adds context
	}
	return nil
}

func removeAllInRoot(root *os.Root, rel string) error {
	info, err := root.Lstat(rel)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err //nolint:wrapcheck // caller adds context
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return svn.NewError(svn.ErrFSCorrupt, rel+" is not a regular directory")
	}
	sub, err := root.OpenRoot(rel)
	if err != nil {
		return err //nolint:wrapcheck // caller adds context
	}
	dirF, err := sub.Open(".")
	if err != nil {
		_ = sub.Close()
		return err //nolint:wrapcheck // caller adds context
	}
	names, rErr := dirF.Readdirnames(-1)
	_ = dirF.Close()
	if rErr != nil {
		_ = sub.Close()
		return rErr //nolint:wrapcheck // caller adds context
	}
	for _, name := range names {
		if rmErr := removeWritableEntryInRoot(sub, name); rmErr != nil {
			_ = sub.Close()
			return rmErr
		}
	}
	_ = sub.Close()
	return root.Remove(rel) //nolint:wrapcheck // caller adds context
}

func (filesystem *FS) stageRevisionPackShard(
	ctx context.Context,
	dbRoot *os.Root,
	shard int64,
	firstRev svn.Revnum,
	shardSize int64,
) error {
	shardStr := strconv.FormatInt(shard, 10)
	srcShardRel := filepath.Join("revs", shardStr)
	sampleRel := formatRevisionRelPath(shard, firstRev, true, false)
	dirMode, fileMode := resolveSourcePackModesInRoot(dbRoot, srcShardRel, sampleRel, true)

	packDirRel := filepath.Join("revs", shardStr+".pack")
	if err := resetPackDirInRoot(dbRoot, packDirRel, dirMode); err != nil {
		return err
	}
	packFileRel := filepath.Join(packDirRel, "pack")
	packFile, err := dbRoot.OpenFile(packFileRel, os.O_RDWR|os.O_CREATE|os.O_TRUNC, fileMode|0o200)
	if err != nil {
		return fmt.Errorf("create %s: %w", packFileRel, err)
	}
	var packOK bool
	defer func() {
		if !packOK {
			_ = packFile.Close()
			_ = removeAllInRoot(dbRoot, packDirRel)
		}
	}()
	if filesystem.format.Addressing == AddressingPhysical {
		if err = filesystem.writePhysicalRevisionPack(ctx, dbRoot, packDirRel, packFile, shard, firstRev, shardSize, fileMode); err != nil {
			return err
		}
	} else {
		if err = filesystem.writeLogicalRevisionPack(ctx, packFile, shard, firstRev, shardSize); err != nil {
			return err
		}
	}
	if err = syncFile(packFile); err != nil {
		return fmt.Errorf("sync %s: %w", packFileRel, err)
	}
	if err = packFile.Chmod(fileMode); err != nil {
		return fmt.Errorf("chmod %s: %w", packFileRel, err)
	}
	if err = packFile.Close(); err != nil {
		return fmt.Errorf("close %s: %w", packFileRel, err)
	}
	packOK = true
	if dirMode&0o700 != 0o700 {
		_ = dbRoot.Chmod(packDirRel, dirMode)
	}
	if err = syncDirInDBRoot(dbRoot, packDirRel); err != nil {
		return err
	}
	return syncDirInDBRoot(dbRoot, "revs")
}

func copyRangeChecked(ctx context.Context, dst io.Writer, src io.ReaderAt, length int64, buf []byte) error {
	var off int64
	for off < length {
		if err := ctx.Err(); err != nil {
			return err
		}
		chunk := min(int64(len(buf)), length-off)
		n, rErr := src.ReadAt(buf[:chunk], off)
		if n != int(chunk) {
			if rErr != nil {
				return fmt.Errorf("read loose revision range: %w", rErr)
			}
			return corruptIndex("short read on loose revision")
		}
		if _, wErr := dst.Write(buf[:n]); wErr != nil {
			return fmt.Errorf("write pack data: %w", wErr)
		}
		off += int64(n)
	}
	return nil
}

func (filesystem *FS) openLooseRevForPack(ctx context.Context, shard int64, rev svn.Revnum) (*os.File, int64, error) {
	rel := formatRevisionRelPath(shard, rev, true, false)
	f, _, _, err := filesystem.openRevisionHandleInDB(ctx, rel)
	if err != nil {
		return nil, 0, err
	}
	info, statErr := f.Stat()
	if statErr != nil || !info.Mode().IsRegular() {
		_ = closeReaderPreservingProcessLocks(f)
		return nil, 0, corruptIndex("loose revision is not a regular file")
	}
	return f, info.Size(), nil
}

func (filesystem *FS) writePhysicalRevisionPack(
	ctx context.Context,
	dbRoot *os.Root,
	packDirRel string,
	packFile *os.File,
	shard int64,
	firstRev svn.Revnum,
	shardSize int64,
	fileMode os.FileMode,
) error {
	copyBuf := make([]byte, packCopyBufBytes)
	var manifestBuf bytes.Buffer
	manifestBuf.Grow(int(shardSize) * 12)
	var packOffset int64

	for i := range shardSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		rev := firstRev + svn.Revnum(i)
		manifestBuf.Write(strconv.AppendInt(manifestBuf.AvailableBuffer(), packOffset, 10))
		manifestBuf.WriteByte('\n')

		revF, revSize, err := filesystem.openLooseRevForPack(ctx, shard, rev)
		if err != nil {
			return err
		}
		// Validate physical trailer before packing so corrupt loose revisions are rejected.
		rf := &revisionFile{reader: revF, size: revSize, start: 0, end: revSize, first: rev, count: 1}
		_, _, trailerErr := rf.physicalTrailer(ctx)
		if trailerErr == nil {
			trailerErr = copyRangeChecked(ctx, packFile, revF, revSize, copyBuf)
		}
		_ = closeReaderPreservingProcessLocks(revF)
		if trailerErr != nil {
			return trailerErr
		}
		if packOffset > math.MaxInt64-revSize {
			return corruptIndex("pack file offset overflow")
		}
		packOffset += revSize
	}
	manifestRel := filepath.Join(packDirRel, "manifest")
	return writeAndSyncModeInRoot(dbRoot, manifestRel, manifestBuf.Bytes(), fileMode)
}

func writeAndSyncModeInRoot(dbRoot *os.Root, rel string, data []byte, fileMode os.FileMode) error {
	f, err := dbRoot.OpenFile(rel, os.O_RDWR|os.O_CREATE|os.O_TRUNC, fileMode|0o200)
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
	if err = f.Chmod(fileMode); err != nil {
		_ = f.Close()
		return fmt.Errorf("chmod %s: %w", rel, err)
	}
	if err = f.Close(); err != nil {
		return fmt.Errorf("close %s: %w", rel, err)
	}
	return nil
}

func collectLooseLogicalRev(
	ctx context.Context,
	revF *os.File,
	revSize int64,
	rev svn.Revnum,
	baseOffset int64,
) (int64, []int64, []p2lEntry, error) {
	if err := verifyIndexes(ctx, revF, revSize, rev, 1); err != nil {
		return 0, nil, nil, err
	}
	hdr, err := readHeader(ctx, revF, revSize, rev, 1)
	if err != nil {
		return 0, nil, nil, err
	}
	dataLen := hdr.footer.l2pOffset
	if dataLen < 0 || baseOffset > math.MaxInt64-dataLen {
		return 0, nil, nil, corruptIndex("invalid logical revision data length")
	}
	locs, err := hdr.readLocations(ctx, revF)
	if err != nil {
		return 0, nil, nil, err
	}
	revLocs := locs[rev]
	shiftedLocs := make([]int64, len(revLocs))
	for idx, off := range revLocs {
		if off < 0 {
			shiftedLocs[idx] = -1
			continue
		}
		if off >= dataLen {
			return 0, nil, nil, corruptIndex("L2P item offset outside data section")
		}
		shiftedLocs[idx] = baseOffset + off
	}
	p2lLen := hdr.footer.endOffset - hdr.footer.p2lOffset
	if p2lLen <= 0 {
		return 0, nil, nil, corruptIndex("invalid P2L index section size")
	}
	rawEntries, err := parseP2LSection(ctx, io.NewSectionReader(revF, hdr.footer.p2lOffset, p2lLen), p2lLen, dataLen, rev)
	if err != nil {
		return 0, nil, nil, err
	}
	shiftedEntries, err := shiftLogicalRevP2LEntries(rawEntries, dataLen, baseOffset)
	if err != nil {
		return 0, nil, nil, err
	}
	return dataLen, shiftedLocs, shiftedEntries, nil
}

func shiftLogicalRevP2LEntries(rawEntries []p2lEntry, dataLen, baseOffset int64) ([]p2lEntry, error) {
	var out []p2lEntry
	var expectedOff int64
	for _, e := range rawEntries {
		if e.offset >= dataLen {
			break
		}
		if e.offset != expectedOff {
			return nil, corruptIndex("discontiguous P2L entries in loose revision")
		}
		size := e.size
		if e.offset+size > dataLen {
			if e.kind != 0 || e.item != 0 {
				return nil, corruptIndex("P2L item crosses L2P boundary")
			}
			size = dataLen - e.offset
		}
		e.offset = baseOffset + e.offset
		e.size = size
		out = append(out, e)
		expectedOff += size
	}
	if expectedOff != dataLen {
		return nil, corruptIndex("incomplete P2L data coverage in loose revision")
	}
	return out, nil
}

func appendEncodedMultiRevL2P(dst *bytes.Buffer, firstRev svn.Revnum, perRevLocs [][]int64, pageSize int64) ([md5.Size]byte, error) {
	if !validL2PPageSize(pageSize) || len(perRevLocs) == 0 {
		return [md5.Size]byte{}, corruptIndex("invalid multi-revision L2P parameters")
	}
	revPages := make([]int64, len(perRevLocs))
	var totalPages int64
	for rIdx, locs := range perRevLocs {
		maxIdx := int64(max(len(locs)-1, 0))
		if maxIdx > maxShiftableP2LItem {
			return [md5.Size]byte{}, corruptIndex("L2P item number out of range")
		}
		nPages := maxIdx/pageSize + 1
		revPages[rIdx] = nPages
		totalPages += nPages
	}
	pagePayloads := acquireTxnScratchBuf()
	defer releaseTxnScratchBuf(pagePayloads)

	beforeLen := dst.Len()
	dst.WriteString(l2pIndexMarker)
	writeUnsigned(dst, int64(firstRev))
	writeUnsigned(dst, pageSize)
	writeUnsigned(dst, int64(len(perRevLocs)))
	writeUnsigned(dst, totalPages)
	for _, nPages := range revPages {
		writeUnsigned(dst, nPages)
	}
	for rIdx, locs := range perRevLocs {
		maxIdx := int64(max(len(locs)-1, 0))
		nPages := revPages[rIdx]
		for p := range nPages {
			firstItem := p * pageSize
			size := min(pageSize, maxIdx-firstItem+1)
			start := pagePayloads.Len()
			var previous int64
			for item := firstItem; item < firstItem+size; item++ {
				var current int64
				if int(item) < len(locs) && locs[item] >= 0 {
					current = locs[item] + 1
				}
				writeSigned(pagePayloads, current-previous)
				previous = current
			}
			writeUnsigned(dst, int64(pagePayloads.Len()-start))
			writeUnsigned(dst, size)
		}
	}
	dst.Write(pagePayloads.Bytes())
	return md5.Sum(dst.Bytes()[beforeLen:]), nil
}

// writeLogicalRevisionPack copies each loose revision's item payload and merges
// per-revision L2P and P2L indexes in memory for standard FSFS shard sizes
// (defaultShardSize = 1000, matching commitBuilder's in-memory index assembly).
func (filesystem *FS) writeLogicalRevisionPack(
	ctx context.Context,
	packFile *os.File,
	shard int64,
	firstRev svn.Revnum,
	shardSize int64,
) error {
	copyBuf := make([]byte, packCopyBufBytes)
	perRevLocs := make([][]int64, shardSize)
	var allEntries []p2lEntry
	var l2pOffset int64

	for i := range shardSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		rev := firstRev + svn.Revnum(i)
		revF, revSize, err := filesystem.openLooseRevForPack(ctx, shard, rev)
		if err != nil {
			return err
		}
		dataLen, locs, entries, cErr := collectLooseLogicalRev(ctx, revF, revSize, rev, l2pOffset)
		if cErr == nil {
			cErr = copyRangeChecked(ctx, packFile, revF, dataLen, copyBuf)
		}
		_ = closeReaderPreservingProcessLocks(revF)
		if cErr != nil {
			return cErr
		}
		perRevLocs[i] = locs
		allEntries = append(allEntries, entries...)
		l2pOffset += dataLen
	}

	var idxBuf bytes.Buffer
	l2pDigest, err := appendEncodedMultiRevL2P(&idxBuf, firstRev, perRevLocs, filesystem.config.L2PPageSize)
	if err != nil {
		return err
	}
	if l2pOffset > math.MaxInt64-int64(idxBuf.Len()) {
		return corruptIndex("pack P2L offset overflow")
	}
	p2lOffset := l2pOffset + int64(idxBuf.Len())
	p2lDigest, err := appendEncodedP2L(&idxBuf, firstRev, l2pOffset, allEntries, filesystem.config.P2LPageSize)
	if err != nil {
		return err
	}
	if l2pOffset > math.MaxInt64-int64(idxBuf.Len()) {
		return corruptIndex("pack footer offset overflow")
	}
	suffix, err := appendLogicalFooter(&idxBuf, l2pOffset, l2pDigest, p2lOffset, p2lDigest)
	if err != nil {
		return err
	}
	if _, err = packFile.Write(suffix); err != nil {
		return fmt.Errorf("write pack index footer: %w", err)
	}
	return nil
}

func flushRevpropPackChunkInRoot(
	dbRoot *os.Root,
	packDirRel string,
	chunkStart int64,
	chunk [][]byte,
	compress bool,
	fileMode os.FileMode,
	manifest *bytes.Buffer,
) error {
	packName := strconv.FormatInt(chunkStart, 10) + ".0"
	encoded, err := encodeRevpropPack(chunkStart, chunk, compress, maxPackedRevpropExpansionFactor)
	if err != nil {
		return err
	}
	if err = writeAndSyncModeInRoot(dbRoot, filepath.Join(packDirRel, packName), encoded, fileMode); err != nil {
		return err
	}
	for range len(chunk) {
		manifest.WriteString(packName)
		manifest.WriteByte('\n')
	}
	return nil
}

func (filesystem *FS) packRevpropShardInRoot(
	ctx context.Context,
	dbRoot *os.Root,
	shard int64,
	firstRev svn.Revnum,
	shardSize int64,
) error {
	startRev := firstRev
	count := shardSize
	if shard == 0 {
		// Apache Subversion revprops.c:325 keeps revision 0 unpacked.
		startRev = 1
		count = shardSize - 1
	}
	shardStr := strconv.FormatInt(shard, 10)
	srcShardRel := filepath.Join("revprops", shardStr)
	sampleRel := filepath.Join(srcShardRel, strconv.FormatInt(int64(startRev), 10))
	dirMode, fileMode := resolveSourcePackModesInRoot(dbRoot, srcShardRel, sampleRel, false)

	packDirRel := filepath.Join("revprops", shardStr+".pack")
	if err := resetPackDirInRoot(dbRoot, packDirRel, dirMode); err != nil {
		return err
	}
	manifestBytes, err := filesystem.streamRevpropPackChunksInRoot(ctx, dbRoot, packDirRel, shard, startRev, count, fileMode)
	if err != nil {
		_ = removeAllInRoot(dbRoot, packDirRel)
		return err
	}
	if err = writeAndSyncModeInRoot(dbRoot, filepath.Join(packDirRel, "manifest"), manifestBytes, fileMode); err != nil {
		_ = removeAllInRoot(dbRoot, packDirRel)
		return err
	}
	if dirMode&0o700 != 0o700 {
		_ = dbRoot.Chmod(packDirRel, dirMode)
	}
	if err = syncDirInDBRoot(dbRoot, packDirRel); err != nil {
		return err
	}
	return syncDirInDBRoot(dbRoot, "revprops")
}

func revpropEntryCost(raw []byte) int64 {
	return decimalDigits(len(raw)) + 1 + int64(len(raw))
}

func totalRevpropChunkBytes(chunkStart int64, count int, entriesBytes int64) int64 {
	header := decimalDigitsInt64(chunkStart) + 1 + decimalDigits(count) + 2
	if entriesBytes > math.MaxInt64-header {
		return math.MaxInt64
	}
	return header + entriesBytes
}

func (filesystem *FS) streamRevpropPackChunksInRoot(
	ctx context.Context,
	dbRoot *os.Root,
	packDirRel string,
	shard int64,
	startRev svn.Revnum,
	count int64,
	fileMode os.FileMode,
) ([]byte, error) {
	effectiveLimit := min(max(filesystem.config.RevPropPackSize, 1), int64(maxPackedRevpropBytes))
	compress := filesystem.config.CompressPackedRevProps
	shardStr := strconv.FormatInt(shard, 10)
	var (
		manifest     bytes.Buffer
		chunk        [][]byte
		entriesBytes int64
		chunkStart   = int64(startRev)
	)
	for i := range count {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		rev := startRev + svn.Revnum(i)
		rel := filepath.Join("revprops", shardStr, strconv.FormatInt(int64(rev), 10))
		raw, _, err := filesystem.readDBRevpropBoundedWithInfo(ctx.Done(), ctx.Err, rel, int64(maxPackedRevpropBytes))
		if err != nil {
			return nil, err
		}
		cost := revpropEntryCost(raw)
		if len(chunk) > 0 && (cost > math.MaxInt64-entriesBytes || totalRevpropChunkBytes(chunkStart, len(chunk)+1, entriesBytes+cost) > effectiveLimit) {
			if err = flushRevpropPackChunkInRoot(dbRoot, packDirRel, chunkStart, chunk, compress, fileMode, &manifest); err != nil {
				return nil, err
			}
			clear(chunk)
			chunk = chunk[:0]
			entriesBytes = 0
			chunkStart = int64(rev)
		}
		chunk = append(chunk, raw)
		entriesBytes += cost
	}
	if len(chunk) > 0 {
		if err := flushRevpropPackChunkInRoot(dbRoot, packDirRel, chunkStart, chunk, compress, fileMode, &manifest); err != nil {
			return nil, err
		}
	}
	return manifest.Bytes(), nil
}

func (filesystem *FS) evictLooseShardHandles(shard int64, firstRev svn.Revnum, shardSize int64) {
	filesystem.cacheMu.Lock()
	pool := filesystem.revFiles
	filesystem.cacheMu.Unlock()
	if pool == nil {
		return
	}
	for i := range shardSize {
		rev := firstRev + svn.Revnum(i)
		rel := formatRevisionRelPath(shard, rev, true, false)
		var toClose *os.File
		pool.mu.Lock()
		for idx, e := range pool.entries {
			if e.key != rel {
				continue
			}
			copy(pool.entries[idx:], pool.entries[idx+1:])
			pool.entries[len(pool.entries)-1] = nil
			pool.entries = pool.entries[:len(pool.entries)-1]
			e.closed = true
			if e.refs == 0 {
				toClose = e.file
			}
			break
		}
		pool.mu.Unlock()
		if toClose != nil {
			_ = closeReaderPreservingProcessLocks(toClose)
		}
	}
}

// removePackedLooseShardFiles performs best-effort removal of superseded loose
// shard files after db/min-unpacked-rev has been durably published, matching
// Apache Subversion libsvn_fs_fs/pack.c (svn_error_clear around post-commit
// shard removal so an open concurrent reader handle on Windows never causes a
// committed pack to report failure).
func (filesystem *FS) removePackedLooseShardFiles(
	dbRoot *os.Root,
	shard int64,
	firstRev svn.Revnum,
	shardSize int64,
	packedRevprops bool,
) {
	shardStr := strconv.FormatInt(shard, 10)
	_ = removeAllInRoot(dbRoot, filepath.Join("revs", shardStr))
	if !packedRevprops {
		return
	}
	if shard > 0 {
		_ = removeAllInRoot(dbRoot, filepath.Join("revprops", shardStr))
		return
	}
	// Shard 0 keeps db/revprops/0/0 unpacked on disk (revprops.c:325).
	revpropShardDir := filepath.Join("revprops", shardStr)
	sub, err := dbRoot.OpenRoot(revpropShardDir)
	if err != nil {
		return
	}
	defer func() { _ = sub.Close() }()
	for i := int64(1); i < shardSize; i++ {
		name := strconv.FormatInt(int64(firstRev)+i, 10)
		_ = removeWritableEntryInRoot(sub, name)
	}
}
