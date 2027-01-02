package fsfs

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/otuschhoff/go-svn/delta"
	fsapi "github.com/otuschhoff/go-svn/fs"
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
