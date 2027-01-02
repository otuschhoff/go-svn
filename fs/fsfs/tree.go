package fsfs

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/otuschhoff/go-svn/delta"
	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/mergeinfo"
	svnprops "github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/hashfile"
)

const (
	propEntryCacheCost             = 96
	nodeRevCacheBaseCost           = 640
	maxCachedFulltextBytes         = 128 << 10
	maxFulltextBudgetDivisor       = 8
	maxInitialHistoryCap     int64 = 256
	maxNodePropsBytes        int64 = 64 << 20
	maxDirectoryRepBytes     int64 = 256 << 20
	stackSortedDirKeySlots         = 16
)

type boundedBufferWriter struct {
	buf    *bytes.Buffer
	limit  int64
	errMsg string
}

func (w *boundedBufferWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > w.limit-int64(w.buf.Len()) {
		return 0, svn.NewError(svn.ErrFSCorrupt, w.errMsg)
	}
	_, _ = w.buf.Write(p)
	return len(p), nil
}

// CheckPath returns the node kind, or svn.NodeNone if the path is absent.
func (root *Root) CheckPath(ctx context.Context, nodePath string) (svn.NodeKind, error) {
	node, found, err := root.findNode(ctx, nodePath)
	if errors.Is(err, svn.ErrFSNotDirectory) { // libsvn_fs_fs/tree.c: svn_fs_fs__check_path.
		return svn.NodeNone, nil
	}
	if err != nil {
		return svn.NodeUnknown, err
	}
	if !found {
		return svn.NodeNone, nil
	}
	return node.Kind, nil
}

// NodeProps returns a private copy of the properties stored on the node.
func (root *Root) NodeProps(ctx context.Context, nodePath string) (svn.Props, error) {
	ctx = nonNilContext(ctx)
	node, err := root.nodeAt(ctx, nodePath)
	if err != nil {
		return nil, err
	}
	props, err := root.rawNodeProps(ctx, node)
	if err != nil {
		return nil, err
	}
	if props == nil {
		return make(svn.Props), nil
	}
	return props.Clone(), nil
}

// rawNodeProps returns the cached read-only property map for node (or nil when
// node has no property representation). Callers must treat the returned map as
// immutable or clone it before returning externally.
func (root *Root) rawNodeProps(ctx context.Context, node NodeRevision) (svn.Props, error) {
	if node.Properties == nil {
		return nil, nil
	}
	if node.Properties.logicalExpandedSize() > maxNodePropsBytes {
		return nil, svn.NewError(svn.ErrFSCorrupt, "node properties exceed maximum size")
	}
	cache := &root.filesystem.props
	key := repKey{root.filesystem.cachePrefix, *node.Properties}
	return cache.getOrLoad(ctx, key, func(loadCtx context.Context) (svn.Props, int, error) {
		data := acquireTxnScratchBuf()
		defer releaseTxnScratchBuf(data)
		dst := boundedBufferWriter{buf: data, limit: maxNodePropsBytes, errMsg: "node properties exceed maximum size"}
		if writeErr := root.filesystem.writeRepresentation(loadCtx, node.Properties, &dst); writeErr != nil {
			return nil, 0, writeErr
		}
		cost := key.cost() + data.Len()
		reader := acquireRepBufReader(data)
		defer releaseRepBufReader(reader)
		parsed, readErr := hashfile.Read(reader)
		if readErr != nil {
			return nil, 0, readErr
		}
		cost += propEntryCacheCost * len(parsed)
		return parsed, cost, nil
	})
}

// DirEntries lists immediate children in name order.
func (root *Root) DirEntries(ctx context.Context, nodePath string) ([]fsapi.DirEntry, error) {
	ctx = nonNilContext(ctx)
	node, err := root.nodeAt(ctx, nodePath)
	if err != nil {
		return nil, err
	}
	if node.Kind != svn.NodeDir {
		return nil, svn.NewError(svn.ErrFSNotDirectory, nodePath+" is not a directory")
	}
	entries, err := root.directoryEntries(ctx, node)
	if err != nil {
		return nil, err
	}
	result := make([]fsapi.DirEntry, 0, len(entries))
	for name, entry := range entries {
		result = append(result, fsapi.DirEntry{Name: name, Kind: entry.kind, ID: entry.id.String()})
	}
	slices.SortFunc(result, func(left, right fsapi.DirEntry) int { return cmp.Compare(left.Name, right.Name) })
	return result, nil
}

// SortDirEntries orders a subset of directory names by physical location
// (libsvn_fs_fs/pack.c:649) without opening each child node.
func (root *Root) SortDirEntries(ctx context.Context, nodePath string, names []string) error {
	ctx = nonNilContext(ctx)
	node, err := root.nodeAt(ctx, nodePath)
	if err != nil {
		return err
	}
	if node.Kind != svn.NodeDir {
		return svn.NewError(svn.ErrFSNotDirectory, nodePath+" is not a directory")
	}
	if len(names) <= 1 {
		return nil
	}
	entries, err := root.directoryEntries(ctx, node)
	if err != nil {
		return err
	}
	slices.SortFunc(names, func(x, y string) int {
		a, b := entries[x].id, entries[y].id
		return cmp.Or(cmp.Compare(b.Revision, a.Revision), cmp.Compare(a.Item, b.Item), cmp.Compare(x, y))
	})
	return nil
}

// FileContents writes the expanded file contents to writer.
func (root *Root) FileContents(ctx context.Context, nodePath string, writer io.Writer) error {
	if root == nil || root.filesystem == nil || isNilInterface(writer) {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	rep, err := root.fileRep(ctx, nodePath)
	if err != nil {
		return err
	}
	cache := &root.filesystem.texts
	expandedSize := rep.logicalExpandedSize()
	if rep == nil || expandedSize <= 0 || expandedSize > min(maxCachedFulltextBytes, int64(cache.budget)/maxFulltextBudgetDivisor) {
		return root.filesystem.writeRepresentation(ctx, rep, writer)
	}
	key := repKey{root.filesystem.cachePrefix, *rep}
	data, err := cache.getOrLoad(ctx, key, func(loadCtx context.Context) ([]byte, int, error) {
		buf := make([]byte, expandedSize)
		dst := textBuffer(buf)
		if writeErr := root.filesystem.writeRepresentation(loadCtx, rep, &dst); writeErr != nil {
			return nil, 0, writeErr
		}
		written := buf[:len(buf)-len(dst)]
		return written, key.cost() + cap(written), nil
	})
	if err != nil {
		return err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	n, err := writer.Write(data)
	if err == nil && n != len(data) {
		return io.ErrShortWrite
	}
	return err
}

// Bound the extra copy even if a corrupt rep understates its expanded size.
type textBuffer []byte

func (b *textBuffer) Write(p []byte) (int, error) {
	n := copy(*b, p)
	*b = (*b)[n:]
	if n < len(p) {
		return n, svn.ErrFSCorrupt
	}
	return n, nil
}

func (root *Root) fileRep(ctx context.Context, nodePath string) (*Representation, error) {
	node, err := root.nodeAt(ctx, nodePath)
	if err != nil {
		return nil, err
	}
	if node.Kind != svn.NodeFile {
		return nil, svn.NewError(svn.ErrFSNotFile, nodePath+" is not a file")
	}
	return node.Text, nil
}

// FileLength returns the expanded file size in bytes.
func (root *Root) FileLength(ctx context.Context, nodePath string) (int64, error) {
	ctx = nonNilContext(ctx)
	node, err := root.nodeAt(ctx, nodePath)
	if err != nil {
		return 0, err
	}
	if node.Kind != svn.NodeFile {
		return 0, svn.NewError(svn.ErrFSNotFile, nodePath+" is not a file")
	}
	return resolveRepExpandedSize(node.Text)
}

// FileChecksum returns a stored checksum when available or computes one from the file contents.
func (root *Root) FileChecksum(ctx context.Context, nodePath string, kind svn.ChecksumKind) (*svn.Checksum, error) {
	if root == nil || root.filesystem == nil {
		return nil, svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	switch kind {
	case svn.ChecksumMD5, svn.ChecksumSHA1, svn.ChecksumFNV1a32:
	default:
		return nil, svn.NewError(svn.ErrBadChecksumKind, kind.String())
	}
	node, err := root.nodeAt(ctx, nodePath)
	if err != nil {
		return nil, err
	}
	if node.Kind != svn.NodeFile {
		return nil, svn.NewError(svn.ErrFSNotFile, nodePath+" is not a file")
	}
	if node.Text == nil {
		checksum := svn.Sum(kind, nil)
		return &checksum, nil
	}
	var value string
	switch kind {
	case svn.ChecksumMD5:
		value = node.Text.MD5
	case svn.ChecksumSHA1:
		value = node.Text.SHA1
	case svn.ChecksumFNV1a32:
	}
	if hasKnownDigest(value) {
		checksum, parseErr := svn.ParseChecksumHex(kind, value)
		return &checksum, parseErr
	}
	digest, releaseDigest, err := acquireTxnChecksumHash(kind)
	if err != nil {
		return nil, err
	}
	defer releaseDigest()
	rep := node.Text
	if isAllZeroDigest(rep.MD5) || isAllZeroDigest(rep.SHA1) {
		copied := *rep
		if isAllZeroDigest(copied.MD5) {
			copied.MD5 = ""
		}
		if isAllZeroDigest(copied.SHA1) {
			copied.SHA1 = ""
		}
		rep = &copied
	}
	if err := root.filesystem.writeRepresentation(ctx, rep, digest); err != nil {
		return nil, err
	}
	checksum := svn.Checksum{Kind: kind, Digest: digest.Sum(nil)}
	return &checksum, nil
}

func isAllZeroDigest(hexDigest string) bool {
	if hexDigest == "" {
		return false
	}
	for i := range len(hexDigest) {
		if hexDigest[i] != '0' {
			return false
		}
	}
	return true
}

// PathsChanged returns this revision's path changes, including node kinds for legacy revisions.
func (root *Root) PathsChanged(ctx context.Context) (map[string]fsapi.PathChange, error) {
	if root == nil || root.filesystem == nil {
		return nil, svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	list, err := root.cachedChangedPathSlice(ctx)
	if err != nil {
		return nil, err
	}
	changes := make(map[string]fsapi.PathChange, len(list))
	for _, change := range list {
		changes[change.Path] = change
	}
	return changes, nil
}

func (root *Root) cachedChangedPathSlice(ctx context.Context) ([]fsapi.PathChange, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key := revCacheKey{repo: root.filesystem.cachePrefix, rev: root.revision}
	return root.filesystem.changes.getOrLoad(ctx, key, root.loadChangedPathSlice)
}

func (root *Root) loadChangedPathSlice(ctx context.Context) ([]fsapi.PathChange, int, error) {
	changes, err := root.readChangedPaths(ctx)
	if err != nil {
		return nil, 0, err
	}
	// libsvn_repos/log.c:299-334: pre-1.6 changes omit node kinds, even after upgrade.
	list := make([]fsapi.PathChange, 0, len(changes))
	cost := cachedSliceEntryOverhead + len(root.filesystem.cachePrefix) + pathChangeEntryCost*len(changes)
	for name, change := range changes {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, 0, ctxErr
		}
		if change.NodeKind == svn.NodeUnknown {
			change.NodeKind, err = root.resolveUnknownChangeKind(ctx, name, change, changes)
			if err != nil {
				return nil, 0, err
			}
		}
		list = append(list, change)
		cost += len(change.Path) + len(change.CopyFromPath)
	}
	return list, cost, nil
}

func (root *Root) resolveUnknownChangeKind(ctx context.Context, name string, change fsapi.PathChange, changes map[string]fsapi.PathChange) (svn.NodeKind, error) {
	if change.Kind != fsapi.ChangeDelete {
		return root.CheckPath(ctx, name)
	}
	rev, checkPath, err := root.deletedPathSource(name, changes)
	if err != nil {
		return svn.NodeUnknown, err
	}
	checkRoot, err := root.ancestorRoot(ctx, rev)
	if err != nil {
		return svn.NodeUnknown, err
	}
	return checkRoot.CheckPath(ctx, checkPath)
}

// copySourceAt resolves copyPath's (CopyFromRev, CopyFromPath) in O(depth)
// directly from its NodeRevision header (matching Apache Subversion 1.15.0
// libsvn_fs_fs/tree.c:prev_location -> fs_copied_from), avoiding loading or
// resolving unrelated changed paths in root.revision. If a synthetic fixture
// omitted copyfrom on the noderev, it falls back to raw changed-paths without
// running pre-1.6 NodeUnknown CheckPath resolution on unrelated entries.
func (root *Root) copySourceAt(ctx context.Context, copyPath string) (svn.Revnum, string, error) {
	copyNode, err := root.nodeAt(ctx, copyPath)
	if err != nil {
		return svn.InvalidRevnum, "", err
	}
	if copyNode.CopyFromRev.IsValid() || copyNode.CopyFromPath != "" {
		return validateCopySourcePair(copyPath, root.revision, copyNode.CopyFromRev, copyNode.CopyFromPath)
	}
	if cached, ok := root.filesystem.changes.get(revCacheKey{repo: root.filesystem.cachePrefix, rev: root.revision}); ok {
		ch, found := matchChangedPathSlice(cached, copyPath)
		if !found {
			return svn.InvalidRevnum, "", invalidCopySourceError(copyPath, root.revision)
		}
		return validateCopySourcePair(copyPath, root.revision, ch.CopyFromRev, ch.CopyFromPath)
	}
	rawChanges, err := root.readChangedPaths(ctx)
	if err != nil {
		return svn.InvalidRevnum, "", err
	}
	change, found := rawChanges[copyPath]
	if !found {
		change, found = rawChanges[strings.TrimPrefix(copyPath, "/")]
	}
	if !found {
		return svn.InvalidRevnum, "", invalidCopySourceError(copyPath, root.revision)
	}
	return validateCopySourcePair(copyPath, root.revision, change.CopyFromRev, change.CopyFromPath)
}

func validateCopySourcePair(copyPath string, copyRev, srcRev svn.Revnum, srcPath string) (svn.Revnum, string, error) {
	if !srcRev.IsValid() || srcRev >= copyRev || srcPath == "" {
		return svn.InvalidRevnum, "", invalidCopySourceError(copyPath, copyRev)
	}
	return srcRev, srcPath, nil
}

func invalidCopySourceError(copyPath string, copyRev svn.Revnum) error {
	return svn.NewError(svn.ErrFSCorrupt, fmt.Sprintf("copyroot %s@%d has invalid copy source", copyPath, copyRev))
}

func matchChangedPathSlice(list []fsapi.PathChange, target string) (fsapi.PathChange, bool) {
	trimmed := strings.TrimPrefix(target, "/")
	var fallback fsapi.PathChange
	hasFallback := false
	for _, ch := range list {
		if ch.Path == target {
			return ch, true
		}
		if !hasFallback && ch.Path == trimmed {
			fallback, hasFallback = ch, true
		}
	}
	return fallback, hasFallback
}

// A deletion below a directory copied in this revision refers to the copy source.
func (root *Root) deletedPathSource(name string, changes map[string]fsapi.PathChange) (svn.Revnum, string, error) {
	for parent := path.Dir(name); parent != "/"; parent = path.Dir(parent) {
		src, found := changes[parent]
		if !found {
			continue
		}
		if src.CopyFromPath != "" || src.CopyFromRev.IsValid() {
			if !src.CopyFromRev.IsValid() || src.CopyFromRev >= root.revision || src.CopyFromPath == "" {
				return svn.InvalidRevnum, "", invalidCopySourceError(parent, root.revision)
			}
			return src.CopyFromRev, path.Join(src.CopyFromPath, strings.TrimPrefix(name, parent)), nil
		}
		if src.Kind == fsapi.ChangeAdd || src.Kind == fsapi.ChangeReplace {
			break
		}
	}
	if root.revision <= 0 {
		return svn.InvalidRevnum, "", svn.NewError(svn.ErrFSCorrupt, "delete change in revision 0")
	}
	return root.revision - 1, name, nil
}

func (root *Root) readChangedPaths(ctx context.Context) (map[string]fsapi.PathChange, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	file, err := root.filesystem.openRevision(ctx, root.revision)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.close() }()
	if root.filesystem.format.Addressing == AddressingLogical {
		offset, itemErr := file.itemOffset(ctx, root.revision, logicalChangesItem)
		if itemErr != nil {
			return nil, itemErr
		}
		endOffset := file.index.footer.l2pOffset
		if offset < 0 || offset >= endOffset {
			return nil, corruptIndex("invalid changed paths offset")
		}
		return scanChanges(ctx, io.NewSectionReader(file.reader, offset, endOffset-offset))
	}
	_, offset, trailerOffset, trailerErr := file.physicalTrailerBounds(ctx)
	if trailerErr != nil {
		return nil, trailerErr
	}
	return scanChanges(ctx, io.NewSectionReader(file.reader, offset, trailerOffset-offset))
}

// NodeCreatedRevision returns the revision that created the current node version.
func (root *Root) NodeCreatedRevision(ctx context.Context, nodePath string) (svn.Revnum, error) {
	node, err := root.nodeAt(ctx, nodePath)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	return node.ID.Revision, nil
}

// NodeID returns the lineage identifier shared across revisions and copies.
func (root *Root) NodeID(ctx context.Context, nodePath string) (string, error) {
	node, err := root.nodeAt(ctx, nodePath)
	if err != nil {
		return "", err
	}
	return node.ID.Node, nil
}

// NodeCreatedPath returns the path where the current node version was created.
func (root *Root) NodeCreatedPath(ctx context.Context, nodePath string) (string, error) {
	node, err := root.nodeAt(ctx, nodePath)
	if err != nil {
		return "", err
	}
	return node.CreatedPath, nil
}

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

func projectInheritedMergeinfo(info mergeinfo.Mergeinfo, suffix string) mergeinfo.Mergeinfo {
	projected := make(mergeinfo.Mergeinfo)
	for source, ranges := range mergeinfo.InheritableMergeinfo(info) {
		projected[path.Join(source, suffix)] = ranges
	}
	return projected
}

type mergeinfoWalkState struct {
	nearestNode NodeRevision
	nearestPath string
	nearestRaw  []byte
	hasNearest  bool
	targetNode  NodeRevision
	targetRaw   []byte
	hasTarget   bool
}

func (root *Root) loadExplicitMergeinfoRaw(ctx context.Context, node NodeRevision, trustCounts bool) ([]byte, bool, error) {
	if trustCounts && !node.MergeinfoHere {
		return nil, false, nil
	}
	if node.Properties == nil {
		if trustCounts {
			return nil, false, svn.NewError(svn.ErrFSCorrupt, "missing properties on minfo-here node")
		}
		return nil, false, nil
	}
	props, err := root.rawNodeProps(ctx, node)
	if err != nil {
		return nil, false, err
	}
	raw, found := props[svnprops.Mergeinfo]
	if !found && trustCounts {
		return nil, false, svn.NewError(svn.ErrFSCorrupt, "missing svn:mergeinfo on minfo-here node")
	}
	return raw, found, nil
}

func (root *Root) stepMergeinfoChild(ctx context.Context, parent NodeRevision, name, cleaned string, trustCounts bool) (NodeRevision, error) {
	if parent.Kind != svn.NodeDir {
		return NodeRevision{}, svn.NewError(svn.ErrFSNotDirectory, cleaned)
	}
	entries, err := root.directoryEntries(ctx, parent)
	if err != nil {
		return NodeRevision{}, err
	}
	entry, ok := entries[name]
	if !ok {
		return NodeRevision{}, svn.NewError(svn.ErrFSNotFound, fmt.Sprintf("File not found: revision %d, path '%s'", root.revision, cleaned))
	}
	child, err := root.filesystem.readNode(ctx, entry.id)
	if err != nil {
		return NodeRevision{}, err
	}
	if trustCounts && !validNodeMergeinfoCounts(child) {
		return NodeRevision{}, svn.NewError(svn.ErrFSCorrupt, "inconsistent mergeinfo count in node-revision")
	}
	return child, nil
}

func (root *Root) walkMergeinfoAncestry(
	ctx context.Context,
	cleaned string,
	inheritance mergeinfo.Inheritance,
	trustCounts bool,
) (mergeinfoWalkState, error) {
	var st mergeinfoWalkState
	node := root.root
	if trustCounts && !validNodeMergeinfoCounts(node) {
		return st, svn.NewError(svn.ErrFSCorrupt, "inconsistent mergeinfo count in node-revision")
	}
	// Slice prefixes of cleaned directly instead of rebuilding curPath with
	// path.Join on every depth step (avoiding O(depth^2) string copying).
	for rest := cleaned[1:]; rest != ""; {
		if err := ctx.Err(); err != nil {
			return st, err
		}
		curPath := cleaned[:max(1, len(cleaned)-len(rest)-1)]
		if err := root.recordAncestorMergeinfo(ctx, node, curPath, inheritance, trustCounts, &st); err != nil {
			return st, err
		}
		var name string
		name, rest, _ = strings.Cut(rest, "/")
		var stepErr error
		node, stepErr = root.stepMergeinfoChild(ctx, node, name, cleaned, trustCounts)
		if stepErr != nil {
			return st, stepErr
		}
	}
	st.targetNode = node
	if inheritance != mergeinfo.InheritanceNearestAncestor {
		raw, found, err := root.loadExplicitMergeinfoRaw(ctx, node, trustCounts)
		if err != nil {
			return st, err
		}
		st.targetRaw, st.hasTarget = raw, found
	}
	return st, nil
}

func (root *Root) recordAncestorMergeinfo(
	ctx context.Context,
	node NodeRevision,
	curPath string,
	inheritance mergeinfo.Inheritance,
	trustCounts bool,
	st *mergeinfoWalkState,
) error {
	if inheritance == mergeinfo.InheritanceExplicit {
		return nil
	}
	if trustCounts {
		if node.MergeinfoHere {
			st.nearestNode, st.nearestPath, st.hasNearest = node, curPath, true
		}
		return nil
	}
	raw, found, err := root.loadExplicitMergeinfoRaw(ctx, node, false)
	if err != nil {
		return err
	}
	if found {
		st.nearestNode, st.nearestPath, st.nearestRaw, st.hasNearest = node, curPath, raw, true
	}
	return nil
}

func (root *Root) selectWalkedMergeinfo(
	ctx context.Context,
	cleaned string,
	st mergeinfoWalkState,
	inheritance mergeinfo.Inheritance,
	adjustInherited, trustCounts bool,
) (mergeinfo.Mergeinfo, error) {
	useTarget := false
	useNearest := false
	switch inheritance {
	case mergeinfo.InheritanceExplicit:
		useTarget = st.hasTarget
	case mergeinfo.InheritanceInherited:
		if st.hasTarget {
			useTarget = true
		} else {
			useNearest = st.hasNearest
		}
	case mergeinfo.InheritanceNearestAncestor:
		useNearest = st.hasNearest
	}
	if !useTarget && !useNearest {
		return nil, nil
	}
	raw := st.targetRaw
	chosenPath := cleaned
	if useNearest {
		chosenPath = st.nearestPath
		raw = st.nearestRaw
		if trustCounts {
			var found bool
			var err error
			raw, found, err = root.loadExplicitMergeinfoRaw(ctx, st.nearestNode, true)
			if err != nil || !found {
				return nil, err
			}
		}
	}
	parsed, err := mergeinfo.Parse(string(raw))
	if errors.Is(err, svn.ErrMergeinfoParseError) {
		return nil, nil // Subversion Issue #3896: malformed mergeinfo masks ancestors.
	}
	if err != nil {
		return nil, err
	}
	if chosenPath != cleaned && adjustInherited {
		suffix := strings.TrimPrefix(strings.TrimPrefix(cleaned, chosenPath), "/")
		return projectInheritedMergeinfo(parsed, suffix), nil
	}
	return parsed, nil
}

// MergeinfoForPaths resolves explicit, inherited, or nearest-ancestor mergeinfo
// across paths in a single O(depth) top-down DAG pass per target (porting
// Apache Subversion 1.15.0 libsvn_fs_fs/tree.c:svn_fs_fs__get_mergeinfo).
func (root *Root) MergeinfoForPaths(
	ctx context.Context,
	paths []string,
	inheritance mergeinfo.Inheritance,
	includeDescendants, adjustInherited bool,
) (mergeinfo.Catalog, error) {
	if root == nil || root.filesystem == nil || inheritance > mergeinfo.InheritanceNearestAncestor {
		return nil, svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cleanedPaths := make([]string, len(paths))
	for i, p := range paths {
		cleaned, err := cleanPath(p)
		if err != nil {
			return nil, err
		}
		cleanedPaths[i] = cleaned
	}
	trustCounts := root.filesystem.format.Number >= minMergeinfoFormat && root.filesystem.format.Layout == LayoutSharded
	catalog := make(mergeinfo.Catalog)
	for _, cleaned := range cleanedPaths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		st, err := root.walkMergeinfoAncestry(ctx, cleaned, inheritance, trustCounts)
		if err != nil {
			return nil, err
		}
		info, err := root.selectWalkedMergeinfo(ctx, cleaned, st, inheritance, adjustInherited, trustCounts)
		if err != nil {
			return nil, err
		}
		if info != nil {
			catalog[strings.TrimPrefix(cleaned, "/")] = info
		}
		if err = root.collectTargetDescendantsMergeinfo(ctx, cleaned, st.targetNode, includeDescendants, trustCounts, catalog); err != nil {
			return nil, err
		}
	}
	return catalog, nil
}

func (root *Root) collectTargetDescendantsMergeinfo(
	ctx context.Context,
	cleaned string,
	targetNode NodeRevision,
	includeDescendants, trustCounts bool,
	catalog mergeinfo.Catalog,
) error {
	if !includeDescendants || targetNode.Kind != svn.NodeDir {
		return nil
	}
	remaining := targetNode.MergeinfoCount
	if trustCounts {
		if targetNode.MergeinfoHere {
			remaining--
		}
		if remaining <= 0 {
			return nil
		}
	}
	// Apache Subversion 1.15.0 libsvn_fs_fs/tree.c:crawl_directory_dag_for_mergeinfo
	// suppresses SVN_ERR_MERGEINFO_PARSE_ERROR per descendant node (Issue #3896)
	// while continuing to collect valid siblings and deeper descendants.
	return root.collectChildrenMergeinfo(ctx, cleaned, targetNode, trustCounts, true, remaining, nil, catalog, 0)
}

// Mergeinfo returns explicit mergeinfo on nodePath and, when descendants is true, on its descendants.
func (root *Root) Mergeinfo(ctx context.Context, nodePath string, descendants bool) (map[string]mergeinfo.Mergeinfo, error) {
	return root.MergeinfoFiltered(ctx, nodePath, descendants, nil)
}

// MergeinfoFiltered returns explicit mergeinfo on readable nodes at nodePath and,
// when descendants is true, below it. When readable is non-nil, it is checked
// before loading or parsing a node's properties so unreadable nodes (including
// any with malformed svn:mergeinfo) are omitted without error while readable
// descendants under unreadable directories remain discoverable.
func (root *Root) MergeinfoFiltered(ctx context.Context, nodePath string, descendants bool, readable func(context.Context, string) (bool, error)) (map[string]mergeinfo.Mergeinfo, error) {
	if root == nil || root.filesystem == nil {
		return nil, svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	cleaned, err := cleanPath(nodePath)
	if err != nil {
		return nil, err
	}
	node, err := root.nodeAt(ctx, cleaned)
	if err != nil {
		return nil, err
	}
	result := make(map[string]mergeinfo.Mergeinfo)
	// Sharded repositories are always created at format >= 3 (in-place upgrades
	// from format 1/2 preserve LayoutLinear), where FSFS requires accurate
	// minfo-cnt and minfo-here headers on every noderev (enforced by Apache
	// verify.c E160004 and relied on unconditionally by libsvn_fs_fs/tree.c:3835-3960;
	// because low_level.c omits minfo-cnt when count == 0, zero-mergeinfo trees
	// have no minfo-cnt header on root and cannot fall back to O(N) full scans
	// without scanning every node on every merge/log -g query). Linear repositories
	// fall back to full scanning so pre-upgrade format 1/2 revisions work too.
	trustCounts := root.filesystem.format.Number >= minMergeinfoFormat && root.filesystem.format.Layout == LayoutSharded
	if err := root.collectMergeinfoDAG(ctx, cleaned, node, descendants, trustCounts, false, readable, result, 0); err != nil {
		return nil, err
	}
	return result, nil
}

func sortedDirectoryNames(entries map[string]directoryEntry, scratch *[stackSortedDirKeySlots]string) []string {
	var names []string
	if len(entries) <= len(scratch) {
		names = scratch[:0]
	} else {
		names = make([]string, 0, len(entries))
	}
	for name := range maps.Keys(entries) {
		names = append(names, name)
	}
	if len(names) > 1 {
		slices.Sort(names)
	}
	return names
}

func validNodeMergeinfoCounts(node NodeRevision) bool {
	if node.MergeinfoCount < 0 {
		return false
	}
	if node.Kind != svn.NodeDir {
		if node.MergeinfoHere {
			return node.MergeinfoCount == 1
		}
		return node.MergeinfoCount == 0
	}
	return !node.MergeinfoHere || node.MergeinfoCount >= 1
}

func (root *Root) collectMergeinfoDAG(
	ctx context.Context,
	nodePath string,
	node NodeRevision,
	descendants, trustCounts, ignoreParseErr bool,
	readable func(context.Context, string) (bool, error),
	result map[string]mergeinfo.Mergeinfo,
	depth int,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if depth > maxTxnTreeDepth {
		return svn.NewError(svn.ErrFSCorrupt, "mergeinfo traversal exceeds maximum directory depth")
	}
	if trustCounts {
		if !validNodeMergeinfoCounts(node) {
			return svn.NewError(svn.ErrFSCorrupt, "inconsistent mergeinfo count in node-revision")
		}
		if node.MergeinfoCount <= 0 {
			return nil
		}
	}
	if node.Properties != nil && (!trustCounts || node.MergeinfoHere) {
		if propErr := root.collectNodeMergeinfo(ctx, nodePath, node, ignoreParseErr, readable, result); propErr != nil {
			return propErr
		}
	}
	if !descendants || node.Kind != svn.NodeDir {
		return nil
	}
	remaining := node.MergeinfoCount
	if trustCounts {
		if node.MergeinfoHere {
			remaining--
		}
		if remaining <= 0 {
			return nil
		}
	}
	return root.collectChildrenMergeinfo(ctx, nodePath, node, trustCounts, ignoreParseErr, remaining, readable, result, depth)
}

func (root *Root) collectChildrenMergeinfo(
	ctx context.Context,
	nodePath string,
	node NodeRevision,
	trustCounts, ignoreParseErr bool,
	remaining int64,
	readable func(context.Context, string) (bool, error),
	result map[string]mergeinfo.Mergeinfo,
	depth int,
) error {
	entries, err := root.directoryEntries(ctx, node)
	if err != nil {
		return err
	}
	var scratch [stackSortedDirKeySlots]string
	for _, name := range sortedDirectoryNames(entries, &scratch) {
		if err := ctx.Err(); err != nil {
			return err
		}
		child, readErr := root.filesystem.readNode(ctx, entries[name].id)
		if readErr != nil {
			return readErr
		}
		skip, countErr := checkChildMergeinfoStep(child, trustCounts, remaining)
		if countErr != nil {
			return countErr
		}
		if skip {
			continue
		}
		if stepErr := root.collectMergeinfoDAG(ctx, path.Join(nodePath, name), child, true, trustCounts, ignoreParseErr, readable, result, depth+1); stepErr != nil {
			return stepErr
		}
		if trustCounts {
			remaining -= child.MergeinfoCount
			if remaining == 0 {
				break
			}
		}
	}
	if trustCounts && remaining != 0 {
		return svn.NewError(svn.ErrFSCorrupt, "inconsistent mergeinfo count in node-revision")
	}
	return nil
}

func checkChildMergeinfoStep(child NodeRevision, trustCounts bool, remaining int64) (bool, error) {
	if !trustCounts {
		return false, nil
	}
	if !validNodeMergeinfoCounts(child) || child.MergeinfoCount > remaining {
		return false, svn.NewError(svn.ErrFSCorrupt, "inconsistent mergeinfo count in node-revision")
	}
	return child.MergeinfoCount == 0, nil
}

func (root *Root) collectNodeMergeinfo(ctx context.Context, nodePath string, node NodeRevision, ignoreParseErr bool, readable func(context.Context, string) (bool, error), result map[string]mergeinfo.Mergeinfo) error {
	relPath := strings.TrimPrefix(nodePath, "/")
	if readable != nil {
		ok, err := readable(ctx, relPath)
		if err != nil || !ok {
			return err
		}
	}
	props, err := root.rawNodeProps(ctx, node)
	if err != nil || len(props) == 0 {
		return err
	}
	raw, found := props[svnprops.Mergeinfo]
	if !found {
		return nil
	}
	parsed, err := mergeinfo.Parse(string(raw))
	if err != nil {
		if ignoreParseErr && errors.Is(err, svn.ErrMergeinfoParseError) {
			return nil
		}
		return err
	}
	result[relPath] = parsed
	return nil
}

// GetFileDelta streams changes from the source file to targetPath, using an empty source when source is nil.
func (root *Root) GetFileDelta(ctx context.Context, source fsapi.Root, sourcePath, targetPath string) (delta.WindowReader, error) {
	if root == nil || root.filesystem == nil {
		return nil, svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	if isNilInterface(source) {
		source = nil
	}
	if source != nil {
		var cleanErr error
		sourcePath, cleanErr = cleanPath(sourcePath)
		if cleanErr != nil {
			return nil, cleanErr
		}
	}
	rep, err := root.fileRep(ctx, targetPath)
	if err != nil {
		return nil, err
	}
	target, err := root.filesystem.openBase(ctx, rep)
	if err != nil {
		return nil, err
	}
	reader := &cleanupWindowReader{target: target}
	var dest io.Reader
	if target != nil {
		if source == nil && target.windows != nil && target.parent == nil {
			reader.WindowReader = target
			return reader, nil
		}
		dest = target
	}
	if source != nil {
		if err = reader.attachDeltaSource(ctx, source, sourcePath, root.filesystem); err != nil {
			target.close()
			return nil, err
		}
		if reader.WindowReader != nil {
			return reader, nil
		}
	}
	reader.WindowReader = delta.NewTxDeltaStream(reader.source, dest)
	return reader, nil
}

func (reader *cleanupWindowReader) attachDeltaSource(ctx context.Context, source fsapi.Root, sourcePath string, targetFS *FS) error {
	if src, ok := source.(*Root); ok {
		return reader.openDeltaSource(ctx, src, sourcePath, targetFS)
	}
	if err := checkExternalDeltaSource(ctx, source, sourcePath); err != nil {
		return err
	}
	reader.source = pipeFileContents(ctx, source, sourcePath)
	return nil
}

func checkExternalDeltaSource(ctx context.Context, source fsapi.Root, sourcePath string) error {
	kind, err := source.CheckPath(ctx, sourcePath)
	if err != nil {
		return err
	}
	if kind == svn.NodeNone {
		return svn.NewError(svn.ErrFSNotFound, fmt.Sprintf("File not found: path '%s'", sourcePath))
	}
	if kind != svn.NodeFile {
		return svn.NewError(svn.ErrFSNotFile, sourcePath+" is not a file")
	}
	return nil
}

var errSourceStreamPanic = errors.New("fsfs: source stream panic")

type ctxPipeReader struct {
	ctxErr func() error
	pr     *io.PipeReader
	stop   func() bool
}

func (r *ctxPipeReader) Read(p []byte) (int, error) {
	if r.ctxErr != nil {
		if ctxErr := r.ctxErr(); ctxErr != nil {
			return 0, ctxErr
		}
	}
	n, err := r.pr.Read(p)
	if errors.Is(err, io.ErrClosedPipe) && r.ctxErr != nil {
		if ctxErr := r.ctxErr(); ctxErr != nil {
			return n, ctxErr
		}
	}
	return n, err
}

func (r *ctxPipeReader) Close() error {
	if r.stop != nil {
		r.stop()
	}
	return r.pr.Close()
}

func pipeFileContents(ctx context.Context, source fsapi.Root, sourcePath string) io.ReadCloser {
	pr, pw := io.Pipe()
	// pr.CloseWithError closes the pipe's shared done channel, waking both any
	// blocked pw.Write (with ctx.Err()) and any blocked pr.Read immediately;
	// ctxPipeReader translates pr.Read's io.ErrClosedPipe back to ctx.Err().
	stop := context.AfterFunc(ctx, func() {
		_ = pr.CloseWithError(ctx.Err())
	})
	go func() {
		var pipeErr error
		defer func() {
			stop()
			if recover() != nil {
				pipeErr = errSourceStreamPanic
			}
			_ = pw.CloseWithError(pipeErr)
		}()
		pipeErr = source.FileContents(ctx, sourcePath, pw)
	}()
	return &ctxPipeReader{ctxErr: ctx.Err, pr: pr, stop: stop}
}

type cleanupWindowReader struct {
	delta.WindowReader
	target *baseStream
	source io.Reader
}

func (reader *cleanupWindowReader) openDeltaSource(ctx context.Context, src *Root, sourcePath string, targetFS *FS) error {
	base, err := src.fileRep(ctx, sourcePath)
	if err != nil || base == nil {
		return err
	}
	// cached_data.c:2476: reuse the stored delta only for the same base.
	target := reader.target
	if target != nil && target.parent != nil && src.filesystem == targetFS {
		if b := target.header.base; b.Revision == base.Revision && b.Item == base.Item && b.Length == base.Length {
			if _, vErr := validateStreamRepExpandedSize(base); vErr != nil {
				return vErr
			}
			target.parent.verify(base)
			reader.WindowReader = target
			return nil
		}
	}
	stream, err := src.filesystem.openBase(ctx, base)
	if err != nil {
		return err
	}
	reader.source = stream
	return nil
}

func (reader *cleanupWindowReader) NextWindow() (*delta.Window, error) {
	if reader == nil || reader.WindowReader == nil {
		return nil, io.EOF
	}
	window, err := reader.WindowReader.NextWindow()
	if err != nil {
		if errors.Is(err, io.EOF) && reader.source != nil {
			if _, e := io.Copy(io.Discard, reader.source); e != nil {
				err = e
			}
		}
		_ = reader.Close()
	}
	return window, err
}

func (reader *cleanupWindowReader) Close() error {
	if reader == nil {
		return nil
	}
	if reader.target != nil {
		reader.target.close()
		reader.target = nil
	}
	switch s := reader.source.(type) {
	case *baseStream:
		s.close()
	case io.Closer:
		_ = s.Close()
	}
	reader.source = nil
	return nil
}

type directoryEntry struct {
	kind svn.NodeKind
	id   ID
}

// NodeRevisionAt returns read-only metadata for comparing node-revision and
// representation identities. NodeID alone identifies only the lineage.
func (root *Root) NodeRevisionAt(ctx context.Context, nodePath string) (NodeRevision, error) {
	node, err := root.nodeAt(ctx, nodePath)
	if err != nil {
		return NodeRevision{}, err
	}
	return cloneNode(node), nil
}

func (root *Root) nodeAt(ctx context.Context, nodePath string) (NodeRevision, error) {
	node, found, err := root.findNode(ctx, nodePath)
	if err != nil {
		return NodeRevision{}, err
	}
	if !found {
		return NodeRevision{}, svn.NewError(svn.ErrFSNotFound, fmt.Sprintf("File not found: revision %d, path '/%s'", root.revision, strings.Trim(nodePath, "/")))
	}
	return node, nil
}

func (root *Root) findNode(ctx context.Context, nodePath string) (NodeRevision, bool, error) {
	if root == nil || root.filesystem == nil {
		return NodeRevision{}, false, svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	cleaned, err := cleanPath(nodePath)
	if err != nil {
		return NodeRevision{}, false, err
	}
	if err := ctx.Err(); err != nil {
		return NodeRevision{}, false, err
	}
	node := root.root
	if cleaned == "/" {
		return node, true, nil
	}
	for name := range strings.SplitSeq(strings.TrimPrefix(cleaned, "/"), "/") {
		if err := ctx.Err(); err != nil {
			return NodeRevision{}, false, err
		}
		if node.Kind != svn.NodeDir {
			return NodeRevision{}, false, svn.NewError(svn.ErrFSNotDirectory, nodePath)
		}
		entries, err := root.directoryEntries(ctx, node)
		if err != nil {
			return NodeRevision{}, false, err
		}
		entry, ok := entries[name]
		if !ok {
			return NodeRevision{}, false, nil
		}
		node, err = root.filesystem.readNode(ctx, entry.id)
		if err != nil {
			return NodeRevision{}, false, err
		}
	}
	return node, true, nil
}

func (root *Root) directoryEntries(ctx context.Context, node NodeRevision) (map[string]directoryEntry, error) {
	if node.Kind != svn.NodeDir {
		return nil, svn.NewError(svn.ErrFSNotDirectory, "node is not a directory")
	}
	if node.Text == nil {
		return nil, nil
	}
	if node.Text.logicalExpandedSize() > maxDirectoryRepBytes {
		return nil, svn.NewError(svn.ErrFSCorrupt, "directory representation exceeds maximum size")
	}
	// libsvn_fs_fs/cached_data.c:2829-2833: immutable directory representation.
	key := repKey{root.filesystem.cachePrefix, *node.Text}
	cache := &root.filesystem.directories
	if cache.budget > 0 {
		if entries, ok := root.filesystem.largeDirs.Get(key); ok {
			return entries, nil
		}
	}
	return cache.getOrLoad(ctx, key, func(loadCtx context.Context) (map[string]directoryEntry, int, error) {
		data := acquireTxnScratchBuf()
		defer releaseTxnScratchBuf(data)
		dst := boundedBufferWriter{buf: data, limit: maxDirectoryRepBytes, errMsg: "directory representation exceeds maximum size"}
		if err := root.filesystem.writeRepresentation(loadCtx, node.Text, &dst); err != nil {
			return nil, 0, err
		}
		entries, err := parseDirectoryEntries(data.Bytes())
		if err != nil {
			return nil, 0, err
		}
		cost := key.cost() + data.Len() + dirEntryCost*len(entries)
		// Oversized listings exceed a single shard budget. Store them in the
		// dedicated bounded largeDirs slot so they coexist with ancestor
		// listings in directories without thrashing the shard.
		if _, budget := cache.shardSpec(); budget > 0 && cost > budget {
			root.filesystem.largeDirs.Put(key, entries, 1, maxLargeDirEntries)
			return entries, 0, nil
		}
		return entries, cost, nil
	})
}

func parseDirectoryEntries(data []byte) (map[string]directoryEntry, error) {
	var src bytes.Reader
	src.Reset(data)
	reader := acquireRepBufReader(&src)
	defer releaseRepBufReader(reader)
	values, err := hashfile.Read(reader)
	if err != nil {
		return nil, err
	}
	return directoryValues(values, "")
}

func directoryValues(values svn.Props, txn string) (map[string]directoryEntry, error) {
	entries := make(map[string]directoryEntry, len(values))
	for name, value := range values {
		if name == "" || name == "." || name == ".." || strings.IndexByte(name, '/') >= 0 || strings.IndexByte(name, 0) >= 0 {
			return nil, svn.NewError(svn.ErrFSCorrupt, fmt.Sprintf("invalid directory entry name %q", name))
		}
		kindBytes, idBytes, ok := bytes.Cut(value, []byte{' '})
		if !ok {
			return nil, svn.NewError(svn.ErrFSCorrupt, fmt.Sprintf("invalid directory entry %q", value))
		}
		var kind svn.NodeKind
		switch string(kindBytes) {
		case "file":
			kind = svn.NodeFile
		case "dir":
			kind = svn.NodeDir
		default:
			return nil, svn.NewError(svn.ErrFSCorrupt, fmt.Sprintf("invalid directory entry kind %q", kindBytes))
		}
		var (
			id  ID
			err error
		)
		if txn == "" {
			id, err = parseDiskIDBytes(idBytes)
			if err != nil {
				return nil, err
			}
		} else {
			id, err = parseNodeID(string(idBytes), txn)
			if err != nil {
				return nil, err
			}
		}
		entries[name] = directoryEntry{kind: kind, id: id}
	}
	return entries, nil
}

func (filesystem *FS) readNode(ctx context.Context, id ID) (NodeRevision, error) {
	file, err := filesystem.openRevision(ctx, id.Revision)
	if err != nil {
		return NodeRevision{}, err
	}
	defer func() { _ = file.close() }()
	offset, err := file.itemOffset(ctx, id.Revision, id.Item)
	if err != nil {
		return NodeRevision{}, err
	}
	if offset < 0 || offset >= file.size {
		return NodeRevision{}, corruptIndex("invalid node-revision offset")
	}
	if file.index == nil {
		return readNodeUncached(ctx, file, offset, id)
	}
	// Cached NodeRevision sub-pointers (Text, Properties, Predecessor) are
	// treated as immutable inside fsfs; exported NodeRevisionAt clones before
	// returning externally.
	key := pageKey{file.index.generation, offset}
	if node, ok := filesystem.nodes.get(key); ok && node.ID == id {
		return node, nil
	}
	node, err := filesystem.nodes.getOrLoad(ctx, key, func(loadCtx context.Context) (NodeRevision, int, error) {
		data, readErr := file.recordData(loadCtx, offset)
		if readErr != nil {
			return NodeRevision{}, 0, readErr
		}
		parsed, parseErr := parseNodeRevision(data)
		if parseErr != nil {
			return NodeRevision{}, 0, parseErr
		}
		return parsed, nodeRevCacheBaseCost + len(data), nil
	})
	if err != nil {
		return NodeRevision{}, err
	}
	if node.ID != id {
		return NodeRevision{}, corruptIndex("node-revision ID mismatch")
	}
	return node, nil
}

func readNodeUncached(ctx context.Context, file *revisionFile, offset int64, id ID) (NodeRevision, error) {
	data, err := file.recordData(ctx, offset)
	if err != nil {
		return NodeRevision{}, err
	}
	node, err := parseNodeRevision(data)
	if err != nil {
		return NodeRevision{}, err
	}
	if node.ID != id {
		return NodeRevision{}, corruptIndex("node-revision ID mismatch")
	}
	return node, nil
}

// NodeRevisionAt exposes mutable pointers; never lend the cached ones.
func cloneNode(n NodeRevision) NodeRevision {
	if n.Text != nil {
		v := *n.Text
		n.Text = &v
	}
	if n.Properties != nil {
		v := *n.Properties
		n.Properties = &v
	}
	if n.Predecessor != nil {
		v := *n.Predecessor
		n.Predecessor = &v
	}
	return n
}

// cleanPath normalizes an FSFS repository path. Like Apache's
// libsvn_fs/fs-loader.c, repository paths are POSIX-style '/' paths where
// backslashes are valid literal filename characters (e.g. Apache
// basic_tests.py 38: "c:\hi"); NUL bytes and root-escaping ".." are rejected,
// while historical pre-1.2 control bytes (such as '\t', SVN Issue #1954) remain
// readable and deletable.
func cleanPath(value string) (string, error) {
	if canonicalAbsolutePath(value) {
		return value, nil
	}
	if strings.IndexByte(value, 0) >= 0 || escapesFSRoot(value) {
		return "", svn.NewError(svn.ErrFSPathSyntax, fmt.Sprintf("invalid filesystem path %q", value))
	}
	if value != "" && value[0] == '/' {
		return path.Clean(value), nil
	}
	return path.Clean("/" + value), nil
}

func escapesFSRoot(value string) bool {
	depth := 0
	for seg := range strings.SplitSeq(value, "/") {
		switch seg {
		case "", ".":
			continue
		case "..":
			depth--
			if depth < 0 {
				return true
			}
		default:
			depth++
		}
	}
	return false
}

// cleanValidNewPath enforces Apache Subversion 1.15.0
// libsvn_fs/fs-loader.c:path_valid on newly created entries and locks,
// rejecting invalid UTF-8, ASCII control characters (0x00..0x1f, 0x7f), and
// "." / ".." segments before path.Clean can collapse them.
func cleanValidNewPath(value string) (string, error) {
	if !utf8.ValidString(value) || hasASCIIControl(value) || hasDotSegment(value) {
		return "", svn.NewError(svn.ErrFSPathSyntax, fmt.Sprintf("invalid filesystem path %q", value))
	}
	return cleanPath(value)
}

func hasDotSegment(value string) bool {
	for seg := range strings.SplitSeq(value, "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

func hasASCIIControl(value string) bool {
	for i := range len(value) {
		if b := value[i]; b < ' ' || b == 0x7f {
			return true
		}
	}
	return false
}
