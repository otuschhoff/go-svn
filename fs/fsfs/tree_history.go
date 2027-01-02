package fsfs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/hashfile"
)

// NodeOrigin returns the revision in which nodePath's lineage originated
// (porting Apache Subversion 1.15.0 libsvn_fs_fs/tree.c:fs_node_origin_rev and
// fs_fs.c:svn_fs_fs__get_node_origin / svn_fs_fs__set_node_origin).
//
// Format >= 3 new-style node IDs ("<counter>-<rev>") encode the origin revision
// directly in O(1); legacy format 1–2 node IDs consult Cache.origins and
// db/node-origins/<shard> before walking closest-copy and predecessor links.
func (root *Root) NodeOrigin(ctx context.Context, nodePath string) (svn.Revnum, error) {
	if root == nil || root.filesystem == nil {
		return svn.InvalidRevnum, svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	cleaned, err := cleanPath(nodePath)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	node, err := root.nodeAt(ctx, cleaned)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	if node.ID.Node == "0" {
		return 0, nil
	}
	if counter, revText, hasDash := strings.Cut(node.ID.Node, "-"); hasDash {
		originRev, ok := parseNonNegInt64(revText)
		if !ok || !validVisibleASCIIToken(counter) || originRev <= 0 || svn.Revnum(originRev) > node.ID.Revision {
			return svn.InvalidRevnum, svn.NewError(svn.ErrFSCorrupt, "invalid node-ID origin revision")
		}
		return svn.Revnum(originRev), nil
	}
	key := nodeOriginKey{repo: root.filesystem.cachePrefix, nodeID: node.ID.Node}
	cost := nodeOriginCacheEntryCost + len(key.repo) + len(key.nodeID)
	return root.filesystem.origins.getOrLoad(ctx, key, func(loadCtx context.Context) (svn.Revnum, int, error) {
		origin, loadErr := root.resolveLegacyNodeOrigin(loadCtx, cleaned, node)
		if loadErr != nil {
			return svn.InvalidRevnum, 0, loadErr
		}
		return origin, cost, nil
	})
}

// legacyNodeOriginShard maps a legacy base-36 node ID to its canonical hash key
// and db/node-origins/<shard> filename:
//   - Single-character IDs ("0"–"z") map to shard "0" (matching Apache
//     libsvn_fs_fs/fs_fs.c:path_node_origin `(len == 1) ? "0" :
//     node_id[0..len-2]`, preventing single-digit IDs from colliding with
//     two-character shards "10"–"1z", "20"–"2z", etc.).
//   - Multi-character IDs drop their final base-36 character ("10"–"1z" -> "1").
//
// Subversion 1.9+ refactored path_node_origin into
// util.c:svn_fs_fs__path_node_origin (`if (len > 1) buffer[len-1] = '\0'`),
// which writes 1-char IDs "1"–"z" under db/node-origins/<c>. On read,
// readLegacyNodeOriginOnDisk checks db/node-origins/0 first and, for 1-char IDs
// != "0", falls back to db/node-origins/<c> so caches written by any Subversion
// release (1.5–1.8 or 1.9–1.15) are reused without re-walking history.
func legacyNodeOriginShard(nodeID string) (string, string, bool) {
	if nodeID == "" {
		return "", "", false
	}
	for i := range len(nodeID) {
		c := nodeID[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return "", "", false
		}
	}
	num, err := strconv.ParseUint(nodeID, txnSequenceBase, 64)
	if err != nil {
		return "", "", false
	}
	canonical := strconv.FormatUint(num, txnSequenceBase)
	if len(canonical) == 1 {
		return canonical, "0", true
	}
	return canonical, canonical[:len(canonical)-1], true
}

func (root *Root) resolveLegacyNodeOrigin(ctx context.Context, cleaned string, node NodeRevision) (svn.Revnum, error) {
	canonicalKey, shardName, hasShard := legacyNodeOriginShard(node.ID.Node)
	var originsDir, shardPath string
	if hasShard {
		originsDir = filepath.Join(root.filesystem.path, "db", "node-origins")
		shardPath = filepath.Join(originsDir, shardName)
		cachedOrigin, found, diskErr := readLegacyNodeOriginOnDiskWithCtx(ctx.Done(), ctx.Err, originsDir, shardName, canonicalKey, node.ID)
		if diskErr != nil || found {
			return cachedOrigin, diskErr
		}
	}
	originNode, err := root.walkLegacyOriginNode(ctx, cleaned, node)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	if hasShard {
		if persistErr := root.filesystem.persistNodeOriginLocked(ctx, shardPath, canonicalKey, originNode.ID.String()); persistErr != nil {
			return svn.InvalidRevnum, persistErr
		}
	}
	return originNode.ID.Revision, nil
}

func readLegacyNodeOriginOnDisk(originsDir, shardName, canonicalKey string, current ID) (svn.Revnum, bool, error) {
	return readLegacyNodeOriginOnDiskWithCtx(nil, nil, originsDir, shardName, canonicalKey, current)
}

func readLegacyNodeOriginOnDiskWithCtx(done <-chan struct{}, ctxErr func() error, originsDir, shardName, canonicalKey string, current ID) (svn.Revnum, bool, error) {
	originRev, found, err := readNodeOriginFromFile(done, ctxErr, filepath.Join(originsDir, shardName), canonicalKey, current)
	if err != nil || found || len(canonicalKey) != 1 || canonicalKey == shardName {
		return originRev, found, err
	}
	return readNodeOriginFromFile(done, ctxErr, filepath.Join(originsDir, canonicalKey), canonicalKey, current)
}

func openNodeOriginInDBRoot(dbRoot *os.Root, relShard string, retries int) (*os.File, bool, error) {
	f, openErr := openNoFollowInRoot(dbRoot, relShard, os.O_RDONLY)
	if openErr == nil {
		return f, false, nil
	}
	if errors.Is(openErr, os.ErrNotExist) {
		return nil, false, nil
	}
	if errors.Is(openErr, svn.ErrFSCorrupt) {
		return nil, false, svn.NewError(svn.ErrFSCorrupt, "node-origins file is not a regular file")
	}
	if st, stErr := dbRoot.Lstat(relShard); stErr == nil && !st.Mode().IsRegular() {
		return nil, false, svn.NewError(svn.ErrFSCorrupt, "node-origins file is not a regular file")
	}
	if shouldRetryConfinedOpen(openErr, retries) {
		return nil, true, nil
	}
	return nil, false, fmt.Errorf("open node-origins %q: %w", relShard, openErr)
}

func openNodeOriginWithRetryInRoot(done <-chan struct{}, ctxErr func() error, dbRoot *os.Root, relShard string) (*os.File, error) {
	delay := time.Millisecond
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for retries := 0; ; retries++ {
		if ctxErr != nil {
			if cErr := ctxErr(); cErr != nil {
				return nil, cErr
			}
		}
		f, retry, err := openNodeOriginInDBRoot(dbRoot, relShard, retries)
		if !retry {
			return f, err
		}
		if sleepErr := sleepMetadataRetry(done, ctxErr, &timer, &delay); sleepErr != nil {
			return nil, sleepErr
		}
	}
}

func readNodeOriginBytesFromRoot(done <-chan struct{}, ctxErr func() error, dbRoot *os.Root, relShard, label string) ([]byte, error) {
	f, err := openNodeOriginWithRetryInRoot(done, ctxErr, dbRoot, relShard)
	if err != nil || f == nil {
		return nil, err
	}
	info, statErr := f.Stat()
	if statErr != nil {
		_ = f.Close()
		return nil, fmt.Errorf("stat node-origins %q: %w", label, statErr)
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, svn.NewError(svn.ErrFSCorrupt, "node-origins file is not a regular file")
	}
	if info.Size() > maxLockFileBytes {
		_ = f.Close()
		return nil, corruptIndex("node-origins file exceeds maximum size")
	}
	var reader io.Reader = f
	if maxLockFileBytes < math.MaxInt64 {
		reader = io.LimitReader(f, maxLockFileBytes+1)
	}
	raw, readErr := io.ReadAll(reader)
	closeErr := f.Close()
	if readErr != nil {
		return nil, fmt.Errorf("read node-origins %q: %w", label, readErr)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("close node-origins %q: %w", label, closeErr)
	}
	if int64(len(raw)) > maxLockFileBytes {
		return nil, corruptIndex("node-origins file exceeds maximum size")
	}
	return raw, nil
}

func readNodeOriginBytes(done <-chan struct{}, ctxErr func() error, shardPath string) ([]byte, error) {
	cleanPath := filepath.Clean(shardPath)
	originsDir := filepath.Dir(cleanPath)
	dbDir := filepath.Dir(originsDir)
	relShard := filepath.Join(filepath.Base(originsDir), filepath.Base(cleanPath))
	dbRoot, err := os.OpenRoot(dbDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open repository db root: %w", err)
	}
	data, readErr := readNodeOriginBytesFromRoot(done, ctxErr, dbRoot, relShard, shardPath)
	_ = dbRoot.Close()
	return data, readErr
}

func parseNodeOriginHash(raw []byte) (svn.Props, error) {
	var src bytes.Reader
	src.Reset(raw)
	reader := acquireRepBufReader(&src)
	defer releaseRepBufReader(reader)
	values, err := hashfile.Read(reader)
	if err != nil {
		return nil, svn.Wrap(svn.ErrFSCorrupt, "malformed node origin data: "+err.Error(), err)
	}
	return values, nil
}

func readNodeOriginFromFile(done <-chan struct{}, ctxErr func() error, shardPath, canonicalKey string, current ID) (svn.Revnum, bool, error) {
	raw, err := readNodeOriginBytes(done, ctxErr, shardPath)
	if err != nil || raw == nil {
		return svn.InvalidRevnum, false, err
	}
	values, err := parseNodeOriginHash(raw)
	if err != nil {
		return svn.InvalidRevnum, false, err
	}
	entry, ok := values[canonicalKey]
	if !ok {
		return svn.InvalidRevnum, false, nil
	}
	originID, err := ParseID(string(entry))
	if err != nil || originID.Node != current.Node || !originID.Revision.IsValid() || originID.Revision > current.Revision {
		return svn.InvalidRevnum, false, svn.NewError(svn.ErrFSCorrupt, "invalid cached node origin "+string(entry))
	}
	return originID.Revision, true, nil
}

func isReadOnlyOriginCacheError(err error) bool {
	return errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EROFS)
}

func (filesystem *FS) persistNodeOriginLocked(ctx context.Context, shardPath, canonicalKey, originIDStr string) error {
	err := filesystem.withDBLock(ctx, "write-lock", func() error {
		return persistNodeOriginWithCtx(ctx.Done(), ctx.Err, shardPath, canonicalKey, originIDStr)
	})
	if err != nil && isReadOnlyOriginCacheError(err) {
		return nil
	}
	return err
}

func stageNodeOriginTemp(tmp *os.File, data []byte, perm os.FileMode) (os.FileInfo, error) {
	tmpInfo, err := tmp.Stat()
	if err == nil {
		_, err = tmp.Write(data)
	}
	if err == nil && perm != 0 {
		err = tmp.Chmod(perm)
	}
	if err != nil {
		_ = tmp.Close()
		return tmpInfo, fmt.Errorf("write node-origins temp file: %w", err)
	}
	return tmpInfo, nil
}

func publishPinnedNodeOriginInRoot(dbRoot *os.Root, tmpRel, relShard string, tmp *os.File, tmpInfo os.FileInfo) error {
	const corruptMsg = "staged node-origins file changed during publication"
	pin, err := preparePinnedForRename(dbRoot, tmpRel, tmp, tmpInfo, corruptMsg)
	if err != nil {
		cleanupStagedTempInRoot(dbRoot, tmpRel, tmpInfo)
		return err
	}
	if err = verifyStagedEntryInRoot(dbRoot, tmpRel, tmpInfo, corruptMsg); err != nil {
		_ = pin.Close()
		cleanupStagedTempInRoot(dbRoot, tmpRel, tmpInfo)
		return err
	}
	if err = renameInDBRootRetry(dbRoot, tmpRel, relShard); err != nil {
		_ = pin.Close()
		cleanupStagedTempInRoot(dbRoot, tmpRel, tmpInfo)
		return err
	}
	if err = verifyStagedEntryInRoot(dbRoot, relShard, tmpInfo, corruptMsg); err != nil {
		_ = pin.Close()
		cleanupStagedTempInRoot(dbRoot, tmpRel, tmpInfo)
		return err
	}
	if closeErr := pin.Close(); closeErr != nil {
		return fmt.Errorf("finalize node-origins %s: %w", relShard, closeErr)
	}
	return nil
}

func writeNodeOriginAtomicInRoot(dbRoot *os.Root, originsName, relShard string, values svn.Props) error {
	buf := acquireTxnScratchBuf()
	defer releaseTxnScratchBuf(buf)
	if err := hashfile.Write(buf, values); err != nil {
		return fmt.Errorf("encode node-origins %s: %w", relShard, err)
	}
	mode := os.FileMode(txnHashFileMode)
	if curInfo, statErr := dbRoot.Lstat("current"); statErr == nil && curInfo.Mode()&os.ModeSymlink == 0 && curInfo.Mode().IsRegular() {
		mode = curInfo.Mode().Perm()
	}
	if dstInfo, statErr := dbRoot.Lstat(relShard); statErr == nil {
		if dstInfo.Mode()&os.ModeSymlink != 0 || !dstInfo.Mode().IsRegular() {
			return svn.NewError(svn.ErrFSCorrupt, "node-origins file is not a regular file")
		}
		mode = dstInfo.Mode().Perm()
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return fmt.Errorf("stat node-origins %s: %w", relShard, statErr)
	}
	openMode := mode
	if openMode&0o200 == 0 {
		openMode |= 0o200
	}
	tmp, tmpRel, err := openTempInDBRoot(dbRoot, originsName, openMode)
	if err != nil {
		return err
	}
	tmpInfo, err := stageNodeOriginTemp(tmp, buf.Bytes(), mode)
	if err != nil {
		cleanupStagedTempInRoot(dbRoot, tmpRel, tmpInfo)
		return err
	}
	return publishPinnedNodeOriginInRoot(dbRoot, tmpRel, relShard, tmp, tmpInfo)
}

func persistNodeOriginToFile(shardPath, canonicalKey, originIDStr string) error {
	return persistNodeOriginWithCtx(nil, nil, shardPath, canonicalKey, originIDStr)
}

func persistNodeOriginWithCtx(done <-chan struct{}, ctxErr func() error, shardPath, canonicalKey, originIDStr string) error {
	cleanShard := filepath.Clean(shardPath)
	originsDir := filepath.Dir(cleanShard)
	dbDir := filepath.Dir(originsDir)
	originsName := filepath.Base(originsDir)
	relShard := filepath.Join(originsName, filepath.Base(cleanShard))
	dbRoot, rootErr := os.OpenRoot(dbDir)
	if rootErr != nil {
		if isReadOnlyOriginCacheError(rootErr) {
			return nil
		}
		return fmt.Errorf("open repository db root: %w", rootErr)
	}
	defer func() { _ = dbRoot.Close() }()
	if mkErr := dbRoot.MkdirAll(originsName, repoDirMode); mkErr != nil {
		if isReadOnlyOriginCacheError(mkErr) {
			return nil
		}
		return fmt.Errorf("create node-origins directory: %w", mkErr)
	}
	raw, err := readNodeOriginBytesFromRoot(done, ctxErr, dbRoot, relShard, shardPath)
	if err != nil {
		return err
	}
	var values svn.Props
	if raw != nil {
		values, err = parseNodeOriginHash(raw)
		if err != nil {
			return err
		}
	}
	if values == nil {
		values = make(svn.Props, 1)
	} else if existing, ok := values[canonicalKey]; ok {
		if string(existing) != originIDStr {
			return svn.NewError(svn.ErrFSCorrupt, fmt.Sprintf("node origin for '%s' exists with conflicting value %q vs %q", canonicalKey, existing, originIDStr))
		}
		return nil
	}
	values[canonicalKey] = []byte(originIDStr)
	if writeErr := writeNodeOriginAtomicInRoot(dbRoot, originsName, relShard, values); writeErr != nil && !isReadOnlyOriginCacheError(writeErr) {
		return writeErr
	}
	return nil
}

func (root *Root) walkLegacyOriginNode(ctx context.Context, curPath string, startNode NodeRevision) (NodeRevision, error) {
	curRoot := root
	node := startNode
	for {
		if err := ctx.Err(); err != nil {
			return NodeRevision{}, err
		}
		nextRoot, nextPath, nextNode, stepped, err := curRoot.stepOriginCopySource(ctx, curPath)
		if err != nil {
			return NodeRevision{}, err
		}
		if !stepped {
			break
		}
		curRoot, curPath, node = nextRoot, nextPath, nextNode
	}
	seen := make(map[ID]struct{})
	for node.Predecessor != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return NodeRevision{}, ctxErr
		}
		var err error
		node, err = root.filesystem.readPredecessor(ctx, node.ID.Revision, *node.Predecessor, seen)
		if err != nil {
			return NodeRevision{}, err
		}
	}
	return node, nil
}

func (root *Root) stepOriginCopySource(ctx context.Context, curPath string) (*Root, string, NodeRevision, bool, error) {
	_, copyPath, copyRev, err := root.walkClosestCopy(ctx, curPath, curPath)
	if err != nil || !copyRev.IsValid() {
		return nil, "", NodeRevision{}, false, err
	}
	if copyRev > root.revision {
		return nil, "", NodeRevision{}, false, svn.NewError(svn.ErrFSCorrupt, "future closest-copy revision")
	}
	copyRoot, err := root.ancestorRoot(ctx, copyRev)
	if err != nil {
		return nil, "", NodeRevision{}, false, err
	}
	srcRev, srcRootPath, err := copyRoot.copySourceAt(ctx, copyPath)
	if err != nil {
		return nil, "", NodeRevision{}, false, err
	}
	suffix := strings.TrimPrefix(strings.TrimPrefix(curPath, copyPath), "/")
	srcPath := path.Join(srcRootPath, suffix)
	srcRoot, err := root.ancestorRoot(ctx, srcRev)
	if err != nil {
		return nil, "", NodeRevision{}, false, err
	}
	srcNode, err := srcRoot.nodeAt(ctx, srcPath)
	if err != nil {
		return nil, "", NodeRevision{}, false, err
	}
	return srcRoot, srcPath, srcNode, true, nil
}

func (filesystem *FS) readPredecessor(ctx context.Context, curRev svn.Revnum, id ID, seen map[ID]struct{}) (NodeRevision, error) {
	if !id.Revision.IsValid() || id.Revision >= curRev {
		return NodeRevision{}, svn.NewError(svn.ErrFSCorrupt, "cyclic or future node predecessor "+id.String())
	}
	if _, duplicate := seen[id]; duplicate {
		return NodeRevision{}, svn.NewError(svn.ErrFSCorrupt, "cyclic node predecessor chain")
	}
	seen[id] = struct{}{}
	return filesystem.readNode(ctx, id)
}

// ClosestCopy returns the youngest copy affecting nodePath, or svn.InvalidRevnum if none exists.
// Ported from subversion/libsvn_fs_fs/tree.c (1.15.0): fs_closest_copy, find_youngest_copyroot.
func (root *Root) ClosestCopy(ctx context.Context, nodePath string) (string, svn.Revnum, error) {
	if root == nil || root.filesystem == nil {
		return "", svn.InvalidRevnum, svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	cleaned, err := cleanPath(nodePath)
	if err != nil {
		return "", svn.InvalidRevnum, err
	}
	_, closestPath, closestRev, err := root.walkClosestCopy(ctx, cleaned, nodePath)
	return closestPath, closestRev, err
}

// walkClosestCopy resolves cleaned in a single O(depth) top-down walk while
// tracking the youngest ancestor copyroot (instead of walking from "/" once
// per ancestor depth).
func (root *Root) walkClosestCopy(ctx context.Context, cleaned, rawPath string) (NodeRevision, string, svn.Revnum, error) {
	if err := ctx.Err(); err != nil {
		return NodeRevision{}, "", svn.InvalidRevnum, err
	}
	node := root.root
	if node.CopyRootRev > root.revision || node.CopyRootRev > node.ID.Revision {
		return NodeRevision{}, "", svn.InvalidRevnum, svn.NewError(svn.ErrFSCorrupt, "future closest-copy revision")
	}
	closestPath := ""
	closestRevision := svn.InvalidRevnum
	if node.CopyRootRev > closestRevision && node.CopyRootRev > 0 {
		closestPath, closestRevision = node.CopyRootPath, node.CopyRootRev
	}
	if cleaned != "/" {
		var err error
		node, closestPath, closestRevision, err = root.descendClosestCopy(ctx, node, cleaned, rawPath, closestPath, closestRevision)
		if err != nil {
			return NodeRevision{}, "", svn.InvalidRevnum, err
		}
	}
	if !closestRevision.IsValid() {
		return node, "", svn.InvalidRevnum, nil
	}
	dst, err := root.ancestorRoot(ctx, closestRevision)
	if err != nil {
		return NodeRevision{}, "", svn.InvalidRevnum, err
	}
	copied, err := dst.wasCopied(ctx, cleaned, node.ID.Node)
	if err != nil || !copied {
		return node, "", svn.InvalidRevnum, err
	}
	return node, closestPath, closestRevision, nil
}

func (root *Root) descendClosestCopy(ctx context.Context, node NodeRevision, cleaned, rawPath, closestPath string, closestRevision svn.Revnum) (NodeRevision, string, svn.Revnum, error) {
	for name := range strings.SplitSeq(strings.TrimPrefix(cleaned, "/"), "/") {
		if err := ctx.Err(); err != nil {
			return NodeRevision{}, "", svn.InvalidRevnum, err
		}
		if node.Kind != svn.NodeDir {
			return NodeRevision{}, "", svn.InvalidRevnum, svn.NewError(svn.ErrFSNotDirectory, rawPath)
		}
		entries, err := root.directoryEntries(ctx, node)
		if err != nil {
			return NodeRevision{}, "", svn.InvalidRevnum, err
		}
		entry, ok := entries[name]
		if !ok {
			return NodeRevision{}, "", svn.InvalidRevnum, svn.NewError(svn.ErrFSNotFound, fmt.Sprintf("File not found: revision %d, path '/%s'", root.revision, strings.Trim(rawPath, "/")))
		}
		node, err = root.filesystem.readNode(ctx, entry.id)
		if err != nil {
			return NodeRevision{}, "", svn.InvalidRevnum, err
		}
		if node.CopyRootRev > root.revision || node.CopyRootRev > node.ID.Revision {
			return NodeRevision{}, "", svn.InvalidRevnum, svn.NewError(svn.ErrFSCorrupt, "future closest-copy revision")
		}
		if node.CopyRootRev >= closestRevision && node.CopyRootRev > 0 {
			closestPath, closestRevision = node.CopyRootPath, node.CopyRootRev
		}
	}
	return node, closestPath, closestRevision, nil
}

// Exclude later additions, replacements and children created alongside the copy.
func (root *Root) wasCopied(ctx context.Context, nodePath, nodeID string) (bool, error) {
	node, found, err := root.findNode(ctx, nodePath)
	if err != nil || !found {
		return false, err
	}
	return node.ID.Node == nodeID && (node.ID.Revision != root.revision || node.Predecessor != nil), nil
}

// NodeHistory lists node revisions newest first, optionally following copy sources.
func (root *Root) NodeHistory(ctx context.Context, nodePath string, crossCopies bool) ([]fsapi.HistoryEntry, error) {
	if root == nil || root.filesystem == nil {
		return nil, svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	cleaned, err := cleanPath(nodePath)
	if err != nil {
		return nil, err
	}
	return root.nodeHistory(ctx, cleaned, crossCopies, make(map[ID]struct{}))
}

func (root *Root) nodeHistory(ctx context.Context, nodePath string, crossCopies bool, seen map[ID]struct{}) ([]fsapi.HistoryEntry, error) {
	node, copyPath, copyRevision, err := root.walkClosestCopy(ctx, nodePath, nodePath)
	if err != nil {
		return nil, err
	}
	history, err := root.historySinceCopy(ctx, node, copyRevision, seen)
	if err != nil {
		return nil, err
	}
	if !copyRevision.IsValid() {
		return history, nil
	}
	history = append(history, fsapi.HistoryEntry{Path: nodePath, Revision: copyRevision})
	if !crossCopies {
		return history, nil
	}
	copyRoot, err := root.ancestorRoot(ctx, copyRevision)
	if err != nil {
		return nil, err
	}
	srcRev, srcRootPath, err := copyRoot.copySourceAt(ctx, copyPath)
	if err != nil {
		return nil, err
	}
	suffix := strings.TrimPrefix(strings.TrimPrefix(nodePath, copyPath), "/")
	sourcePath := path.Join(srcRootPath, suffix)
	sourceRoot, err := root.ancestorRoot(ctx, srcRev)
	if err != nil {
		return nil, err
	}
	sourceHistory, err := sourceRoot.nodeHistory(ctx, sourcePath, true, seen)
	if err != nil {
		return nil, err
	}
	return append(history, sourceHistory...), nil
}

func (root *Root) historySinceCopy(ctx context.Context, node NodeRevision, copyRevision svn.Revnum, seen map[ID]struct{}) ([]fsapi.HistoryEntry, error) {
	// Clamp node.Count before +1 so corrupt MaxInt64/MinInt64 "count:" headers
	// on disk cannot overflow int64+1 or trigger an out-of-memory allocation.
	initCap := int(min(max(node.Count, 0), maxInitialHistoryCap-1) + 1)
	history := make([]fsapi.HistoryEntry, 0, initCap)
	for {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if copyRevision.IsValid() && node.ID.Revision <= copyRevision {
			break
		}
		history = append(history, fsapi.HistoryEntry{Path: node.CreatedPath, Revision: node.ID.Revision})
		if node.Predecessor == nil {
			break
		}
		var err error
		node, err = root.filesystem.readPredecessor(ctx, node.ID.Revision, *node.Predecessor, seen)
		if err != nil {
			return nil, err
		}
	}
	return history, nil
}
