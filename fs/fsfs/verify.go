package fsfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/otuschhoff/go-svn/svn"
)

// Verify checks FSFS revision metadata/indexes over the inclusive range
// start..end (L2P/P2L logical indexes for formats 7–8; physical trailers and
// pack manifests for formats 1–6). Use [FS.VerifyWithOptions] for full uncached
// tree, representation, revprop, and rep-cache verification.
func (filesystem *FS) Verify(ctx context.Context, start, end svn.Revnum) error {
	if filesystem == nil {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	youngest, err := filesystem.YoungestRevision(ctx)
	if err != nil {
		return err
	}
	if start < 0 || end < start || end > youngest {
		return svn.NewError(svn.ErrFSNoSuchRevision, fmt.Sprintf("revision range %d:%d", start, end))
	}
	// Refresh min-unpacked-rev from disk upfront (matching libsvn_fs_fs/verify.c)
	// so Verify inspects newly published pack files even if an external pack left
	// obsolete loose revision files behind before unlinking them.
	minimum, err := readMinUnpackedRevWithCtx(ctx.Done(), ctx.Err, filesystem.path, filesystem.format)
	if err != nil {
		return err
	}
	filesystem.advanceMinUnpackedRev(minimum)
	if filesystem.format.Addressing != AddressingLogical {
		return filesystem.verifyPhysicalRange(ctx, start, end)
	}
	// libsvn_fs_fs/verify.c:820-849. Never trust cached data during verification.
	for rev := start; ; {
		if err := ctx.Err(); err != nil {
			return err
		}
		first, count, err := filesystem.verifyPack(ctx, rev)
		if err != nil {
			return err
		}
		// Ensure verifyPack covers rev and strictly advances; checking end-first < count
		// before first+count guarantees rev cannot stall or overflow svn.Revnum.
		if count <= 0 || first > rev || rev-first >= count {
			return svn.ErrFSCorrupt
		}
		if end-first < count {
			return nil
		}
		rev = first + count
	}
}

func (filesystem *FS) verifyPhysicalRange(ctx context.Context, start, end svn.Revnum) error {
	uncached, err := OpenWithOptions(ctx, filesystem.path, OpenOptions{
		Cache:          NewCache(CacheConfig{}),
		RepCacheDriver: filesystem.repCacheDriver,
	})
	if err != nil {
		return err
	}
	defer func() { _ = uncached.Close() }()

	for rev := start; rev <= end; rev++ {
		if err = ctx.Err(); err != nil {
			return err
		}
		file, _, openErr := uncached.openRevisionData(ctx, rev)
		if openErr != nil {
			return openErr
		}
		_, _, tErr := file.physicalTrailer(ctx)
		if closeErr := file.close(); closeErr != nil && tErr == nil {
			tErr = closeErr
		}
		if tErr != nil {
			if errors.Is(tErr, context.Canceled) || errors.Is(tErr, context.DeadlineExceeded) {
				return tErr
			}
			return fmt.Errorf("r%d: %w", rev, tErr)
		}
	}
	return nil
}

// verifyPack checks the file that contains rev. It returns the file's first revision and their number.
func (filesystem *FS) verifyPack(ctx context.Context, rev svn.Revnum) (svn.Revnum, svn.Revnum, error) {
	file, _, err := filesystem.openRevisionData(ctx, rev)
	if err != nil {
		return 0, 0, err
	}
	err = verifyIndexes(ctx, file.reader, file.size, file.first, file.count)
	if closeErr := file.close(); closeErr != nil && err == nil {
		err = closeErr
	}
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		err = fmt.Errorf("r%d: %w", rev, err)
	}
	return file.first, svn.Revnum(file.count), err
}

func verifyIndexes(ctx context.Context, reader io.ReaderAt, size int64, first svn.Revnum, count int64) error {
	ctx = nonNilContext(ctx)
	if reader == nil {
		return svn.ErrIncorrectParams
	}
	h, err := readHeader(ctx, reader, size, first, count)
	if err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	f := h.footer
	if err = checkMD5(ctx, io.NewSectionReader(reader, f.l2pOffset, f.p2lOffset-f.l2pOffset), f.l2pDigest, "L2P"); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	p2lLen := f.endOffset - f.p2lOffset
	if p2lLen <= 0 {
		return corruptIndex("invalid P2L index section size")
	}
	if err = checkMD5(ctx, io.NewSectionReader(reader, f.p2lOffset, p2lLen), f.p2lDigest, "P2L"); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	entries, err := parseP2LSection(ctx, io.NewSectionReader(reader, f.p2lOffset, p2lLen), p2lLen, f.l2pOffset, first)
	if err != nil {
		return err
	}
	locations, err := h.readLocations(ctx, reader)
	if err != nil {
		return err
	}
	return validateLogicalIndexesReader(ctx, reader, f.l2pOffset, locations, entries)
}

func (h *l2pHeader) readLocations(ctx context.Context, reader io.ReaderAt) (map[svn.Revnum][]int64, error) {
	locations := make(map[svn.Revnum][]int64, len(h.revisions))
	for i, group := range h.revisions {
		items, err := h.readGroupLocations(ctx, reader, group)
		if err != nil {
			return nil, err
		}
		locations[h.first+svn.Revnum(i)] = items
	}
	return locations, nil
}

func (h *l2pHeader) readGroupLocations(ctx context.Context, reader io.ReaderAt, group []l2pPage) ([]int64, error) {
	if len(group) == 1 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return h.readPage(ctx, reader, group[0])
	}
	maxAddressableEntries := int64(math.MaxInt) / l2pEntrySizeBytes
	var totalEntries int64
	for _, p := range group {
		if p.entries < 0 || totalEntries > maxAddressableEntries-p.entries {
			return nil, corruptIndex("overflowing L2P entry count")
		}
		totalEntries += p.entries
	}
	combined := make([]int64, 0, min(totalEntries, maxL2PInitialCap))
	for _, p := range group {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		items, err := h.readPage(ctx, reader, p)
		if err != nil {
			return nil, err
		}
		combined = append(combined, items...)
	}
	return combined, nil
}
