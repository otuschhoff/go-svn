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
		filesystem.advanceMinUnpackedRev(int64(nextMin))
		return nil
	})
}

func resetPackDirInRoot(dbRoot *os.Root, packDirRel string) error {
	if err := removeAllInRoot(dbRoot, packDirRel); err != nil {
		return fmt.Errorf("clean stale %s: %w", packDirRel, err)
	}
	if err := dbRoot.MkdirAll(packDirRel, packWritableDirMode); err != nil {
		return fmt.Errorf("create %s: %w", packDirRel, err)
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
	packDirRel := filepath.Join("revs", strconv.FormatInt(shard, 10)+".pack")
	if err := resetPackDirInRoot(dbRoot, packDirRel); err != nil {
		return err
	}
	packFileRel := filepath.Join(packDirRel, "pack")
	packFile, err := dbRoot.OpenFile(packFileRel, os.O_RDWR|os.O_CREATE|os.O_TRUNC, txnFileMode)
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
		if err = filesystem.writePhysicalRevisionPack(ctx, dbRoot, packDirRel, packFile, shard, firstRev, shardSize); err != nil {
			return err
		}
	} else {
		if err = filesystem.writeLogicalRevisionPack(ctx, dbRoot, packFile, shard, firstRev, shardSize); err != nil {
			return err
		}
	}
	if err = syncFile(packFile); err != nil {
		return fmt.Errorf("sync %s: %w", packFileRel, err)
	}
	_ = packFile.Chmod(packFileMode)
	if err = packFile.Close(); err != nil {
		return fmt.Errorf("close %s: %w", packFileRel, err)
	}
	packOK = true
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

func openLooseRevInRoot(dbRoot *os.Root, shard int64, rev svn.Revnum) (*os.File, int64, error) {
	rel := formatRevisionRelPath(shard, rev, true, false)
	info, err := lstatRegularRevInRootCommon(dbRoot, rel)
	if err != nil {
		return nil, 0, err
	}
	f, err := openNoFollowInRoot(dbRoot, rel, openRevFileFlags)
	if err != nil {
		return nil, 0, err
	}
	fInfo, statErr := f.Stat()
	if statErr != nil || !fInfo.Mode().IsRegular() || !os.SameFile(info, fInfo) {
		_ = f.Close()
		return nil, 0, corruptIndex("loose revision changed during pack")
	}
	return f, fInfo.Size(), nil
}

func lstatRegularRevInRootCommon(dbRoot *os.Root, relPath string) (os.FileInfo, error) {
	for dir := filepath.Dir(relPath); dir != "." && dir != ""; dir = filepath.Dir(dir) {
		dInfo, dErr := dbRoot.Lstat(dir)
		if dErr != nil {
			return nil, fmt.Errorf("stat %s: %w", dir, dErr)
		}
		if dInfo.Mode()&os.ModeSymlink != 0 || !dInfo.IsDir() {
			return nil, corruptIndex("revision shard directory is not a regular directory")
		}
	}
	info, err := dbRoot.Lstat(relPath)
	if err != nil {
		return nil, fmt.Errorf("stat %s: %w", relPath, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, corruptIndex("loose revision is not a regular file")
	}
	return info, nil
}

func (filesystem *FS) writePhysicalRevisionPack(
	ctx context.Context,
	dbRoot *os.Root,
	packDirRel string,
	packFile *os.File,
	shard int64,
	firstRev svn.Revnum,
	shardSize int64,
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

		revF, revSize, err := openLooseRevInRoot(dbRoot, shard, rev)
		if err != nil {
			return err
		}
		// Validate physical trailer before packing so corrupt loose revisions are rejected.
		rf := &revisionFile{reader: revF, size: revSize, start: 0, end: revSize, first: rev, count: 1}
		_, _, trailerErr := rf.physicalTrailer(ctx)
		if trailerErr == nil {
			trailerErr = copyRangeChecked(ctx, packFile, revF, revSize, copyBuf)
		}
		_ = revF.Close()
		if trailerErr != nil {
			return trailerErr
		}
		if packOffset > math.MaxInt64-revSize {
			return corruptIndex("pack file offset overflow")
		}
		packOffset += revSize
	}
	manifestRel := filepath.Join(packDirRel, "manifest")
	return writeAndSyncReadOnlyInRoot(dbRoot, manifestRel, manifestBuf.Bytes())
}

func writeAndSyncReadOnlyInRoot(dbRoot *os.Root, rel string, data []byte) error {
	f, err := dbRoot.OpenFile(rel, os.O_RDWR|os.O_CREATE|os.O_TRUNC, txnFileMode)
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
	_ = f.Chmod(packFileMode)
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

func (filesystem *FS) writeLogicalRevisionPack(
	ctx context.Context,
	dbRoot *os.Root,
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
		revF, revSize, err := openLooseRevInRoot(dbRoot, shard, rev)
		if err != nil {
			return err
		}
		dataLen, locs, entries, cErr := collectLooseLogicalRev(ctx, revF, revSize, rev, l2pOffset)
		if cErr == nil {
			cErr = copyRangeChecked(ctx, packFile, revF, dataLen, copyBuf)
		}
		_ = revF.Close()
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
	packDirRel := filepath.Join("revprops", strconv.FormatInt(shard, 10)+".pack")
	if err := resetPackDirInRoot(dbRoot, packDirRel); err != nil {
		return err
	}
	rawValues := make([][]byte, count)
	shardStr := strconv.FormatInt(shard, 10)
	for i := range count {
		if err := ctx.Err(); err != nil {
			return err
		}
		rev := startRev + svn.Revnum(i)
		rel := filepath.Join("revprops", shardStr, strconv.FormatInt(int64(rev), 10))
		raw, err := readLooseRevpropBytesInRoot(dbRoot, rel)
		if err != nil {
			return err
		}
		rawValues[i] = raw
	}
	manifestBytes, err := filesystem.writeRevpropPackChunksInRoot(ctx, dbRoot, packDirRel, int64(startRev), rawValues)
	if err != nil {
		_ = removeAllInRoot(dbRoot, packDirRel)
		return err
	}
	if err = writeAndSyncReadOnlyInRoot(dbRoot, filepath.Join(packDirRel, "manifest"), manifestBytes); err != nil {
		_ = removeAllInRoot(dbRoot, packDirRel)
		return err
	}
	if err = syncDirInDBRoot(dbRoot, packDirRel); err != nil {
		return err
	}
	return syncDirInDBRoot(dbRoot, "revprops")
}

func readLooseRevpropBytesInRoot(dbRoot *os.Root, rel string) ([]byte, error) {
	f, err := openNoFollowInRoot(dbRoot, rel, openRevFileFlags)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", rel, err)
	}
	info, statErr := f.Stat()
	if statErr != nil || !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, svn.NewError(svn.ErrFSCorrupt, rel+" is not a regular file")
	}
	data, _, readErr := readBoundedRegularHandle(f, info, maxPackedRevpropBytes)
	if readErr != nil {
		return nil, fmt.Errorf("read %s: %w", rel, readErr)
	}
	return data, nil
}

func (filesystem *FS) writeRevpropPackChunksInRoot(
	ctx context.Context,
	dbRoot *os.Root,
	packDirRel string,
	startRev int64,
	rawValues [][]byte,
) ([]byte, error) {
	packLimit := max(filesystem.config.RevPropPackSize, 1)
	compress := filesystem.config.CompressPackedRevProps
	var manifest bytes.Buffer
	for i := 0; i < len(rawValues); {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		chunkStart := startRev + int64(i)
		end := i + 1
		curBytes := int64(len(rawValues[i])) + 16
		for end < len(rawValues) {
			nextBytes := int64(len(rawValues[end])) + 8
			if curBytes+nextBytes > packLimit {
				break
			}
			curBytes += nextBytes
			end++
		}
		packName := strconv.FormatInt(chunkStart, 10) + ".0"
		encoded, err := encodeRevpropPack(chunkStart, rawValues[i:end], compress, maxPackedRevpropExpansionFactor)
		if err != nil {
			return nil, err
		}
		if err = writeAndSyncReadOnlyInRoot(dbRoot, filepath.Join(packDirRel, packName), encoded); err != nil {
			return nil, err
		}
		for range end - i {
			manifest.WriteString(packName)
			manifest.WriteByte('\n')
		}
		i = end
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
