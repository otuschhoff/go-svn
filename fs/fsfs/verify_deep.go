package fsfs

import (
	"context"
	"crypto/sha1"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"

	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/svn"
)

const repCacheBatchLimit = 512

var _ fs.FullVerifier = (*FS)(nil)

// VerifyWithOptions performs comprehensive uncached FSFS verification over the
// inclusive revision range start..end (matching Apache Subversion 1.15.0
// libsvn_fs_fs/verify.c:svn_fs_fs__verify).
//
// In addition to L2P/P2L index and physical-trailer checks, unless
// opts.MetadataOnly is set it opens an uncached handle to verify revision
// properties, changed-path lists, node-revision trees modified in each
// revision, full representation delta-chain/MD5/SHA-1 streams, and (unless
// opts.SkipRepCache is set) db/rep-cache.db entries in start..end.
func (filesystem *FS) VerifyWithOptions(ctx context.Context, start, end svn.Revnum, opts fs.VerifyOptions) error {
	ctx = nonNilContext(ctx)
	if err := filesystem.Verify(ctx, start, end); err != nil {
		return err
	}
	if opts.MetadataOnly {
		return emitVerifyRangeNotify(ctx, start, end, opts.Notify)
	}
	uncached, err := OpenWithOptions(ctx, filesystem.path, OpenOptions{
		Cache:          NewCache(CacheConfig{}),
		RepCacheDriver: filesystem.repCacheDriver,
	})
	if err != nil {
		return err
	}
	defer func() { _ = uncached.Close() }()
	return uncached.verifyDeepUncached(ctx, start, end, opts)
}

func (filesystem *FS) verifyDeepUncached(ctx context.Context, start, end svn.Revnum, opts fs.VerifyOptions) error {
	youngest, err := filesystem.YoungestRevision(ctx)
	if err != nil {
		return err
	}
	if !opts.SkipRepCache {
		if err = filesystem.verifyRepCacheRange(ctx, start, end, youngest); err != nil {
			return err
		}
	}
	for rev := start; rev <= end; rev++ {
		if err = ctx.Err(); err != nil {
			return err
		}
		if err = filesystem.verifySingleRevisionDeep(ctx, rev); err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return err
			}
			return fmt.Errorf("r%d: %w", rev, err)
		}
		if opts.Notify != nil {
			if nErr := opts.Notify(rev); nErr != nil {
				return nErr
			}
		}
	}
	return nil
}

func emitVerifyRangeNotify(ctx context.Context, start, end svn.Revnum, notify func(svn.Revnum) error) error {
	if notify == nil {
		return nil
	}
	for rev := start; rev <= end; rev++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := notify(rev); err != nil {
			return err
		}
	}
	return nil
}

func (filesystem *FS) verifySingleRevisionDeep(ctx context.Context, rev svn.Revnum) error {
	if _, err := filesystem.RevisionProps(ctx, rev); err != nil {
		return err
	}
	rootIface, err := filesystem.RevisionRoot(ctx, rev)
	if err != nil {
		return err
	}
	if _, err = rootIface.PathsChanged(ctx); err != nil {
		return err
	}
	rRoot, ok := rootIface.(*Root)
	if !ok {
		return nil
	}
	return filesystem.verifyModifiedSubtree(ctx, rRoot, "/", rRoot.root, rev, 0)
}

func verifyNodeMetadataCausality(ctx context.Context, fsys *FS, node NodeRevision) error {
	if (node.Text != nil && (!node.Text.Revision.IsValid() || node.Text.Revision > node.ID.Revision)) ||
		(node.Properties != nil && (!node.Properties.Revision.IsValid() || node.Properties.Revision > node.ID.Revision)) {
		return svn.NewError(svn.ErrFSCorrupt, "node representation revision exceeds node revision")
	}
	if node.Predecessor != nil {
		pred := *node.Predecessor
		if !pred.Revision.IsValid() || pred.Revision >= node.ID.Revision {
			return svn.NewError(svn.ErrFSCorrupt, "invalid node predecessor "+pred.String())
		}
		if _, err := fsys.readNode(ctx, pred); err != nil {
			return err
		}
	}
	return nil
}

func (filesystem *FS) verifyModifiedSubtree(
	ctx context.Context,
	rRoot *Root,
	curPath string,
	node NodeRevision,
	targetRev svn.Revnum,
	depth int,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if depth > maxTxnTreeDepth {
		return svn.NewError(svn.ErrFSCorrupt, "directory tree exceeds maximum depth")
	}
	// Unchanged subtrees created in earlier revisions were verified at their
	// creation revision (matching verify.c:verify_walker).
	if node.ID.Revision != targetRev {
		return nil
	}
	if err := verifyNodeMetadataCausality(ctx, rRoot.filesystem, node); err != nil {
		return err
	}
	if _, err := rRoot.NodeProps(ctx, curPath); err != nil {
		return err
	}
	if node.Kind == svn.NodeFile {
		return rRoot.FileContents(ctx, curPath, io.Discard)
	}
	if node.Kind != svn.NodeDir {
		return svn.NewError(svn.ErrFSCorrupt, "unexpected node kind in "+curPath)
	}
	entries, err := rRoot.directoryEntries(ctx, node)
	if err != nil {
		return err
	}
	for name, entry := range entries {
		childNode, nErr := verifyImmediateDirChild(ctx, rRoot.filesystem, curPath, name, entry, targetRev)
		if nErr != nil {
			return nErr
		}
		if entry.id.Revision != targetRev {
			continue
		}
		childPath := path.Join(curPath, name)
		if err = filesystem.verifyModifiedSubtree(ctx, rRoot, childPath, childNode, targetRev, depth+1); err != nil {
			return err
		}
	}
	return nil
}

func verifyImmediateDirChild(
	ctx context.Context,
	fsys *FS,
	parentPath, name string,
	entry directoryEntry,
	targetRev svn.Revnum,
) (NodeRevision, error) {
	if !entry.id.Revision.IsValid() || entry.id.Revision > targetRev {
		return NodeRevision{}, svn.NewError(svn.ErrFSCorrupt, fmt.Sprintf("directory %s entry %q references invalid revision %d", parentPath, name, entry.id.Revision))
	}
	childNode, err := fsys.readNode(ctx, entry.id)
	if err != nil {
		return NodeRevision{}, err
	}
	if childNode.Kind != entry.kind {
		return NodeRevision{}, svn.NewError(svn.ErrFSCorrupt, fmt.Sprintf("directory %s entry %q kind mismatch", parentPath, name))
	}
	return childNode, nil
}

func (filesystem *FS) repCachePresentOnDisk() (bool, error) {
	dbRoot, err := filesystem.openOptionalDBRoot()
	if err != nil || dbRoot == nil {
		return false, err
	}
	defer func() { _ = dbRoot.Close() }()
	_, exists, lErr := lstatRegularInRoot(dbRoot, "rep-cache.db")
	if lErr != nil {
		return false, lErr
	}
	if exists {
		if sErr := checkRepCacheSidecarsInRoot(dbRoot, "rep-cache.db"); sErr != nil {
			return false, sErr
		}
	}
	return exists, nil
}

func (filesystem *FS) verifyRepCacheRange(ctx context.Context, start, end, youngest svn.Revnum) error {
	return filesystem.walkRepCacheRangeBatches(ctx, start, end, func(batch []verifiedRepCacheEntry) error {
		for _, entry := range batch {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := filesystem.verifyOneRepCacheEntry(ctx, entry, youngest); err != nil {
				return err
			}
		}
		return nil
	})
}

func hasRegisteredRepCacheDriver(driverName string) bool {
	_, err := resolveRepCacheDriver(driverName)
	return err == nil
}

func (filesystem *FS) walkRepCacheRangeBatches(
	ctx context.Context,
	start, end svn.Revnum,
	fn func([]verifiedRepCacheEntry) error,
) error {
	exists, err := filesystem.repCachePresentOnDisk()
	if err != nil || !exists {
		return err
	}
	if !hasRegisteredRepCacheDriver(filesystem.repCacheDriver) {
		// Built with -tags gosvn_no_modernc without custom driver: skip SQLite walk.
		return nil
	}
	var (
		afterHash string
		hasCursor bool
	)
	for {
		if err = ctx.Err(); err != nil {
			return err
		}
		batch, err := filesystem.queryRepCacheBatch(ctx, start, end, afterHash, hasCursor, repCacheBatchLimit)
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}
		if err = fn(batch); err != nil {
			return err
		}
		if len(batch) < repCacheBatchLimit {
			return nil
		}
		afterHash = batch[len(batch)-1].hash
		hasCursor = true
	}
}

type verifiedRepCacheEntry struct {
	hash       string
	revision   svn.Revnum
	offset     int64
	size       int64
	expandedSz int64
}

func scanVerifiedRepCacheRows(sqlRows *sql.Rows) ([]verifiedRepCacheEntry, error) {
	defer func() { _ = sqlRows.Close() }()
	var out []verifiedRepCacheEntry
	for sqlRows.Next() {
		var e verifiedRepCacheEntry
		if sErr := sqlRows.Scan(&e.hash, &e.revision, &e.offset, &e.size, &e.expandedSz); sErr != nil {
			return nil, svn.Wrap(svn.ErrFSCorrupt, "scan rep-cache.db row: "+sErr.Error(), sErr)
		}
		out = append(out, e)
	}
	if rErr := sqlRows.Err(); rErr != nil {
		if errors.Is(rErr, context.Canceled) {
			return nil, context.Canceled
		}
		if errors.Is(rErr, context.DeadlineExceeded) {
			return nil, context.DeadlineExceeded
		}
		return nil, svn.Wrap(svn.ErrFSCorrupt, "iterate rep-cache.db rows: "+rErr.Error(), rErr)
	}
	return out, nil
}

func (filesystem *FS) queryRepCacheBatch(ctx context.Context, start, end svn.Revnum, afterHash string, hasCursor bool, limit int) ([]verifiedRepCacheEntry, error) {
	filesystem.cacheMu.Lock()
	if err := filesystem.openRepCache(ctx); err != nil {
		filesystem.cacheMu.Unlock()
		return nil, svn.Wrap(svn.ErrFSCorrupt, "open rep-cache.db: "+err.Error(), err)
	}
	var (
		sqlRows *sql.Rows
		qErr    error
	)
	if hasCursor {
		sqlRows, qErr = filesystem.cache.QueryContext(
			ctx,
			`SELECT hash, revision, offset, size, expanded_size FROM rep_cache WHERE revision >= ? AND revision <= ? AND hash > ? ORDER BY hash ASC LIMIT ?`,
			int64(start), int64(end), afterHash, limit,
		)
	} else {
		sqlRows, qErr = filesystem.cache.QueryContext(
			ctx,
			`SELECT hash, revision, offset, size, expanded_size FROM rep_cache WHERE revision >= ? AND revision <= ? ORDER BY hash ASC LIMIT ?`,
			int64(start), int64(end), limit,
		)
	}
	if qErr != nil {
		if !filesystem.keepRepCacheOpen {
			_ = filesystem.closeRepCache()
		}
		filesystem.cacheMu.Unlock()
		if errors.Is(qErr, context.Canceled) {
			return nil, context.Canceled
		}
		if errors.Is(qErr, context.DeadlineExceeded) {
			return nil, context.DeadlineExceeded
		}
		return nil, svn.Wrap(svn.ErrFSCorrupt, "query rep-cache.db: "+qErr.Error(), qErr)
	}
	out, scanErr := scanVerifiedRepCacheRows(sqlRows)
	if !filesystem.keepRepCacheOpen {
		_ = filesystem.closeRepCache()
	}
	filesystem.cacheMu.Unlock()
	return out, scanErr
}

func (filesystem *FS) verifyOneRepCacheEntry(ctx context.Context, e verifiedRepCacheEntry, youngest svn.Revnum) error {
	if !validLowerHexDigest(e.hash, sha1.Size) || isAllZeroDigest(e.hash) {
		return svn.NewError(svn.ErrFSCorrupt, fmt.Sprintf("malformed SHA-1 hash %q in rep-cache.db", e.hash))
	}
	if !e.revision.IsValid() || e.revision > youngest {
		return svn.NewError(svn.ErrFSCorrupt, fmt.Sprintf("rep-cache entry %s references revision %d beyond HEAD %d", e.hash, e.revision, youngest))
	}
	if e.offset < 0 || e.size < 0 || e.expandedSz < 0 {
		return svn.NewError(svn.ErrFSCorrupt, "negative offset or size in rep-cache for "+e.hash)
	}
	expSz := e.expandedSz
	if expSz == 0 && e.hash != emptySHA1Hex {
		expSz = e.size
	}
	rep := &Representation{
		SHA1:         e.hash,
		Revision:     e.revision,
		Item:         e.offset,
		Length:       e.size,
		ExpandedSize: expSz,
	}
	stream, err := filesystem.openBase(ctx, rep)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return svn.Wrap(svn.ErrFSCorrupt, fmt.Sprintf("verify rep-cache entry %s (r%d): %v", e.hash, e.revision, err), err)
	}
	h := sha1.New()
	n, copyErr := io.Copy(h, stream)
	stream.close()
	if copyErr != nil {
		if errors.Is(copyErr, context.Canceled) || errors.Is(copyErr, context.DeadlineExceeded) {
			return copyErr
		}
		return svn.Wrap(svn.ErrFSCorrupt, fmt.Sprintf("verify rep-cache stream %s: %v", e.hash, copyErr), copyErr)
	}
	var sumBuf [sha1.Size * 2]byte
	sum := h.Sum(nil)
	hex.Encode(sumBuf[:], sum)
	if n != expSz || string(sumBuf[:]) != e.hash {
		return svn.NewError(svn.ErrFSCorrupt, fmt.Sprintf("rep-cache entry %s content mismatch (got %d bytes, sha1 %s)", e.hash, n, sumBuf))
	}
	return nil
}

func validLowerHexDigest(s string, rawBytes int) bool {
	if len(s) != rawBytes*2 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// Ensure os import is retained for os.Root error checks across build tags.
var _ = os.ErrNotExist
