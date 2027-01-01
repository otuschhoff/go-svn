package fsfs

import (
	"bytes"
	"cmp"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"errors"
	"fmt"
	"hash"
	"hash/fnv"
	"io"
	"math"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/otuschhoff/go-svn/delta"
	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/svn"
)

var _ fsapi.TxnRootInspector = (*TxnRoot)(nil)

// TxnRoot provides a mutable view of the tree in an open FSFS transaction.
type TxnRoot struct {
	transaction      *Transaction
	node             *txnNode
	deletions        map[string]fsapi.PathChange
	descendantCounts map[string]int
}

type txnNode struct {
	base            *Root
	baseNode        NodeRevision
	basePath        string
	kind            svn.NodeKind
	createdPath     string
	children        map[string]*txnNode
	childrenReady   bool
	lazy            bool
	properties      svn.Props
	propsReady      bool
	text            *Representation
	offset          int64
	childrenWritten bool
	dirty           bool
	propsModified   bool
	newNode         bool
	copyFromPath    string
	copyFromRev     svn.Revnum
	temporaryID     string
	mutableCopy     string
}

func (root *TxnRoot) valid() bool {
	return root != nil && root.transaction != nil && root.transaction.filesystem != nil
}

func isWildcardTxnChecksum(sum *svn.Checksum) bool {
	if sum == nil {
		return true
	}
	var wantLen int
	switch sum.Kind {
	case svn.ChecksumMD5:
		wantLen = md5.Size
	case svn.ChecksumSHA1:
		wantLen = sha1.Size
	case svn.ChecksumFNV1a32:
		wantLen = 4
	default:
		return false
	}
	if len(sum.Digest) != wantLen {
		return false
	}
	for _, b := range sum.Digest {
		if b != 0 {
			return false
		}
	}
	return true
}

func newTxnNode(root *Root, nodePath string, node NodeRevision) *txnNode {
	return &txnNode{base: root, baseNode: node, basePath: nodePath, kind: node.Kind, createdPath: nodePath, copyFromRev: svn.InvalidRevnum}
}

// CheckPath returns the node kind, or svn.NodeNone if the path is absent.
func (root *TxnRoot) CheckPath(ctx context.Context, nodePath string) (svn.NodeKind, error) {
	if !root.valid() {
		return svn.NodeUnknown, svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	root.transaction.mu.Lock()
	defer root.transaction.mu.Unlock()
	node, _, err := root.lookupWithAncestors(ctx, nodePath, false)
	if errors.Is(err, svn.ErrFSNotDirectory) {
		return svn.NodeNone, nil
	}
	if err != nil {
		return svn.NodeUnknown, err
	}
	if node == nil {
		return svn.NodeNone, nil
	}
	return node.kind, nil
}

// NodeCreatedRevision mirrors svn_fs_node_created_rev for a working resource:
// mutable nodes have no revision yet (mod_dav_svn/repos.c:1930-1976).
func (root *TxnRoot) NodeCreatedRevision(ctx context.Context, nodePath string) (svn.Revnum, error) {
	if !root.valid() {
		return svn.InvalidRevnum, svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	root.transaction.mu.Lock()
	defer root.transaction.mu.Unlock()
	node, err := root.requireNode(ctx, nodePath)
	if err != nil || node.dirty {
		return svn.InvalidRevnum, err
	}
	return node.baseNode.ID.Revision, nil
}

// BaseNodeUnchanged compares full node-revision IDs, not just the common
// ancestor's node ID (libsvn_fs_fs/tree.c:1385-1467, mod_dav_svn/repos.c:1997-2048).
func (root *TxnRoot) BaseNodeUnchanged(ctx context.Context, p string, rev svn.Revnum) (bool, error) {
	if !root.valid() {
		return false, svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return false, err
	}
	t := root.transaction
	t.mu.Lock()
	baseRev := t.base
	var baseRoot *Root
	if t.root != nil && t.root.node != nil {
		baseRoot = t.root.node.base
	}
	t.mu.Unlock()
	if baseRoot == nil || baseRoot.revision != baseRev {
		var err error
		baseRoot, err = t.filesystem.revisionRoot(ctx, baseRev)
		if err != nil {
			return false, err
		}
	}
	aNode, err := baseRoot.nodeAt(ctx, p)
	if err != nil {
		return false, err
	}
	if rev == baseRev {
		return true, nil
	}
	otherRoot, err := t.filesystem.revisionRoot(ctx, rev)
	if err != nil {
		return false, err
	}
	bNode, err := otherRoot.nodeAt(ctx, p)
	if err != nil {
		return false, err
	}
	return aNode.ID == bNode.ID, nil
}

// NodeProps returns a copy of the current node properties.
func (root *TxnRoot) NodeProps(ctx context.Context, nodePath string) (svn.Props, error) {
	if !root.valid() {
		return nil, svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	root.transaction.mu.Lock()
	defer root.transaction.mu.Unlock()
	node, err := root.requireNode(ctx, nodePath)
	if err != nil {
		return nil, err
	}
	if err := node.loadProperties(ctx); err != nil {
		return nil, err
	}
	return node.properties.Clone(), nil
}

// DirEntries lists immediate children in name order, including each entry's
// committed or mutable transaction node-revision ID (matching Root.DirEntries
// and subversion/libsvn_fs_fs/tree.c:fs_dir_entries).
func (root *TxnRoot) DirEntries(ctx context.Context, nodePath string) ([]fsapi.DirEntry, error) {
	if !root.valid() {
		return nil, svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	t := root.transaction
	t.mu.Lock()
	defer t.mu.Unlock()
	node, err := root.requireNode(ctx, nodePath)
	if err != nil {
		return nil, err
	}
	if node.kind != svn.NodeDir {
		return nil, svn.NewError(svn.ErrFSNotDirectory, nodePath)
	}
	if err := node.loadChildren(ctx); err != nil {
		return nil, err
	}
	entries := make([]fsapi.DirEntry, 0, len(node.children))
	for name, child := range node.children {
		entries = append(entries, fsapi.DirEntry{
			Name: name,
			Kind: child.kind,
			ID:   t.currentNodeID(child),
		})
	}
	slices.SortFunc(entries, func(left, right fsapi.DirEntry) int { return cmp.Compare(left.Name, right.Name) })
	return entries, nil
}

// FileLength returns the expanded size of nodePath in the transaction in bytes.
func (root *TxnRoot) FileLength(ctx context.Context, nodePath string) (int64, error) {
	if !root.valid() {
		return 0, svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	root.transaction.mu.Lock()
	defer root.transaction.mu.Unlock()
	node, err := root.requireNode(ctx, nodePath)
	if err != nil {
		return 0, err
	}
	if node.kind != svn.NodeFile {
		return 0, svn.NewError(svn.ErrFSNotFile, nodePath)
	}
	rep := node.text
	if rep == nil {
		rep = node.baseNode.Text
	}
	return resolveRepExpandedSize(rep)
}

// FileContents writes the current full text of a file to writer.
func (root *TxnRoot) FileContents(ctx context.Context, nodePath string, writer io.Writer) error {
	if !root.valid() || isNilInterface(writer) {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	root.transaction.mu.Lock()
	defer root.transaction.mu.Unlock()
	node, err := root.requireNode(ctx, nodePath)
	if err != nil {
		return err
	}
	if node.kind != svn.NodeFile {
		return svn.NewError(svn.ErrFSNotFile, nodePath)
	}
	return root.transaction.fileContents(ctx, node, writer)
}

func acquireTxnChecksumHash(kind svn.ChecksumKind) (hash.Hash, func(), error) {
	switch kind {
	case svn.ChecksumMD5:
		h := acquireRepHash(&repMD5Pool, md5.New)
		return h, func() { releasePooledMD5(h) }, nil
	case svn.ChecksumSHA1:
		h := acquireRepHash(&repSHA1Pool, sha1.New)
		return h, func() { releasePooledSHA1(h) }, nil
	case svn.ChecksumFNV1a32:
		return fnv.New32a(), func() {}, nil
	default:
		return nil, func() {}, svn.NewError(svn.ErrBadChecksumKind, kind.String())
	}
}

// FileChecksum returns the stored or computed checksum of a file in the
// transaction without re-reading protorev or allocating a hasher when MD5/SHA-1
// is already recorded.
func (root *TxnRoot) FileChecksum(ctx context.Context, nodePath string, kind svn.ChecksumKind) (*svn.Checksum, error) {
	if !root.valid() {
		return nil, svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	switch kind {
	case svn.ChecksumMD5, svn.ChecksumSHA1, svn.ChecksumFNV1a32:
	default:
		return nil, svn.NewError(svn.ErrBadChecksumKind, kind.String())
	}
	root.transaction.mu.Lock()
	defer root.transaction.mu.Unlock()
	node, err := root.requireNode(ctx, nodePath)
	if err != nil {
		return nil, err
	}
	if node.kind != svn.NodeFile {
		return nil, svn.NewError(svn.ErrFSNotFile, nodePath)
	}
	rep := node.text
	if rep == nil {
		rep = node.baseNode.Text
	}
	if rep == nil {
		sum := svn.Sum(kind, nil)
		return &sum, nil
	}
	var hexValue string
	switch kind { //nolint:exhaustive // FNV-1a is not stored in noderev headers and falls through to streaming hash.
	case svn.ChecksumMD5:
		hexValue = rep.MD5
	case svn.ChecksumSHA1:
		hexValue = rep.SHA1
	}
	if hexValue != "" && !isAllZeroDigest(hexValue) {
		sum, parseErr := svn.ParseChecksumHex(kind, hexValue)
		return &sum, parseErr
	}
	digest, releaseDigest, err := acquireTxnChecksumHash(kind)
	if err != nil {
		return nil, err
	}
	defer releaseDigest()
	if err := root.transaction.streamNodeForChecksum(ctx, node, rep, digest); err != nil {
		return nil, err
	}
	sum := svn.Checksum{Kind: kind, Digest: digest.Sum(nil)}
	return &sum, nil
}

func (t *Transaction) streamNodeForChecksum(ctx context.Context, node *txnNode, rep *Representation, dst io.Writer) error {
	if !rep.Revision.IsValid() {
		return t.fileContents(ctx, node, dst)
	}
	cleanRep := *rep
	if isAllZeroDigest(cleanRep.MD5) {
		cleanRep.MD5 = ""
	}
	if isAllZeroDigest(cleanRep.SHA1) {
		cleanRep.SHA1 = ""
	}
	return t.filesystem.writeRepresentation(ctx, &cleanRep, dst)
}

// MakeDir creates an empty directory under an existing parent.
func (root *TxnRoot) MakeDir(ctx context.Context, nodePath string) error {
	return root.makeNode(ctx, nodePath, svn.NodeDir)
}

// MakeFile creates an empty file under an existing parent.
func (root *TxnRoot) MakeFile(ctx context.Context, nodePath string) error {
	return root.makeNode(ctx, nodePath, svn.NodeFile)
}

// libsvn_fs_fs/tree.c: open_path and include/private/svn_fs_util.h: SVN_FS__ALREADY_EXISTS.
func (root *TxnRoot) addParent(ctx context.Context, cleaned, parentPath, name string) (*txnNode, []*txnNode, error) {
	parent, ancestors, err := root.lookup(ctx, parentPath)
	if err != nil {
		return nil, nil, err
	}
	if parent == nil {
		return nil, nil, svn.NewError(svn.ErrFSNotFound, fmt.Sprintf("File not found: transaction '%s', path '%s'", root.transaction.name, cleaned))
	}
	if parent.kind != svn.NodeDir {
		return nil, nil, svn.NewError(svn.ErrFSNotDirectory, parentPath)
	}
	if err := parent.loadChildren(ctx); err != nil {
		return nil, nil, err
	}
	if parent.children[name] != nil {
		return nil, nil, svn.NewError(svn.ErrFSAlreadyExists, fmt.Sprintf("File already exists: filesystem '%s', transaction '%s', path '%s'", root.transaction.filesystem.currentUUID(), root.transaction.name, cleaned))
	}
	return parent, ancestors, nil
}

// nextTempNodeID and nextTempCopyID reject >= math.MaxInt64-1 so the persisted
// post-increment sequence stays strictly below math.MaxInt64 (matching OpenTxn
// and restoreNodeMetadata).
func (t *Transaction) nextTempNodeID() (string, error) {
	if t.nextNode < 0 || t.nextNode >= math.MaxInt64-1 {
		return "", svn.NewError(svn.ErrFSCorrupt, "transaction node sequence overflow")
	}
	id := "_" + strconv.FormatInt(t.nextNode, txnSequenceBase)
	t.nextNode++
	return id, nil
}

func (t *Transaction) nextTempCopyID() (string, error) {
	if t.nextCopy < 0 || t.nextCopy >= math.MaxInt64-1 {
		return "", svn.NewError(svn.ErrFSCorrupt, "transaction copy sequence overflow")
	}
	id := "_" + strconv.FormatInt(t.nextCopy, txnSequenceBase)
	t.nextCopy++
	return id, nil
}

func (root *TxnRoot) makeNode(ctx context.Context, nodePath string, kind svn.NodeKind) error {
	if !root.valid() {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	return root.transaction.withLock(ctx, func() error {
		cleaned, parentPath, name, err := splitNewTxnPath(nodePath)
		if err != nil {
			return err
		}
		parent, ancestors, err := root.addParent(ctx, cleaned, parentPath, name)
		if err != nil {
			return err
		}
		temporaryID, err := root.transaction.nextTempNodeID()
		if err != nil {
			return err
		}
		child := &txnNode{kind: kind, createdPath: cleaned, basePath: cleaned, newNode: true, propsReady: true, properties: make(svn.Props), copyFromRev: svn.InvalidRevnum, temporaryID: temporaryID}
		if kind == svn.NodeDir {
			child.childrenReady = true
			child.children = make(map[string]*txnNode)
		}
		parent.children[name] = child
		return root.persist(ctx, append(ancestors, parent), child, fsapi.ChangeAdd, kind == svn.NodeFile || root.transaction.filesystem.format.Number >= 4, "")
	})
}

// Delete removes a node and its descendants from the transaction.
func (root *TxnRoot) Delete(ctx context.Context, nodePath string) error {
	if !root.valid() {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	return root.transaction.withLock(ctx, func() error {
		cleaned, parentPath, name, err := splitTxnPath(nodePath)
		if err != nil {
			return err
		}
		parent, ancestors, err := root.require(ctx, parentPath)
		if err != nil {
			return err
		}
		if parent.kind != svn.NodeDir {
			return svn.NewError(svn.ErrFSNotDirectory, parentPath)
		}
		if err := parent.loadChildren(ctx); err != nil {
			return err
		}
		child := parent.children[name]
		if child == nil {
			return svn.NewError(svn.ErrFSNotFound, cleaned)
		}
		delete(parent.children, name)
		return root.persist(ctx, append(ancestors, parent), child, fsapi.ChangeDelete, false, "")
	})
}

// Copy adds a copy of a committed node, preserving its history.
func (root *TxnRoot) Copy(ctx context.Context, sourceRevision svn.Revnum, sourcePath, destinationPath string) error {
	if !root.valid() {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	return root.transaction.withLock(ctx, func() error {
		cleaned, parentPath, name, err := splitNewTxnPath(destinationPath)
		if err != nil {
			return err
		}
		cleanedSource, err := cleanPath(sourcePath)
		if err != nil {
			return err
		}
		parent, ancestors, err := root.addParent(ctx, cleaned, parentPath, name)
		if err != nil {
			return err
		}
		sourceRoot, err := root.transaction.filesystem.revisionRoot(ctx, sourceRevision)
		if err != nil {
			return err
		}
		sourceNode, err := sourceRoot.nodeAt(ctx, cleanedSource)
		if err != nil {
			return err
		}
		// libsvn_fs_fs/tree.c: copy_helper uses the requested path, not
		// the last changed path of a descendant shared with an older tree.
		copyNode := newTxnNode(sourceRoot, cleanedSource, sourceNode)
		copyNode.createdPath = cleaned
		copyNode.copyFromPath = cleanedSource
		copyNode.copyFromRev = sourceRevision
		copyNode.baseNode.CopyRootRev, copyNode.baseNode.CopyRootPath = svn.InvalidRevnum, cleaned
		parent.children[name] = copyNode
		return root.persist(ctx, append(ancestors, parent), copyNode, fsapi.ChangeAdd, false, "")
	})
}

// ChangeNodeProp sets a node property or deletes it when value is nil.
func (root *TxnRoot) ChangeNodeProp(ctx context.Context, nodePath, name string, value []byte) error {
	if !root.valid() {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	if name == "" || strings.ContainsAny(name, "\x00\r\n") {
		return svn.NewError(svn.ErrIncorrectParams, "invalid node property name")
	}
	return root.transaction.withLock(ctx, func() error {
		node, ancestors, err := root.require(ctx, nodePath)
		if err != nil {
			return err
		}
		if err := node.loadProperties(ctx); err != nil {
			return err
		}
		if value != nil && serializedPropsBytesAfterEdit(node.properties, name, value) > root.transaction.nodePropsByteLimit() {
			return svn.NewError(svn.ErrIncorrectParams, "node properties exceed maximum size")
		}
		if value == nil {
			delete(node.properties, name)
		} else {
			node.properties[name] = bytes.Clone(value)
		}
		node.propsModified = true
		return root.persist(ctx, ancestors, node, fsapi.ChangeModify, false, name)
	})
}

// ApplyText replaces the file contents with the full text from reader.
func (root *TxnRoot) ApplyText(ctx context.Context, nodePath string, reader io.Reader) error {
	if !root.valid() || isNilInterface(reader) {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	t := root.transaction
	t.mu.Lock()
	defer t.mu.Unlock()
	return root.applyTextLocked(ctx, nodePath, reader)
}

func (root *TxnRoot) applyTextLocked(ctx context.Context, nodePath string, reader io.Reader) error {
	t := root.transaction
	return t.filesystem.withRepoLock(ctx, t.protoRelative()+"-lock", true, func() error {
		if t.legacyChanges != nil {
			if _, err := t.statChanges(); err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		node, ancestors, err := root.require(ctx, nodePath)
		if err != nil {
			return err
		}
		if node.kind != svn.NodeFile {
			return svn.NewError(svn.ErrFSNotFile, nodePath)
		}
		if err = t.appendText(ctx, node, reader); err != nil {
			return err
		}
		return root.persist(ctx, ancestors, node, fsapi.ChangeModify, true, "")
	})
}

const (
	deltaTargetFilePerm     = 0o600
	maxPooledDeltaWindowCap = 2 * delta.MaxWindowSize
)

//nolint:gochecknoglobals // process-wide sync.Pool reusing <=200 KiB ApplyTextDelta window buffers
var txnDeltaWindowBufPool = sync.Pool{}

func acquireDeltaWindowBuf(minCap int) []byte {
	if minCap <= 0 {
		return nil
	}
	if minCap <= maxPooledDeltaWindowCap {
		if ptr, ok := txnDeltaWindowBufPool.Get().(*[]byte); ok && ptr != nil && cap(*ptr) >= minCap {
			return (*ptr)[:minCap]
		}
		allocCap := max(minCap, delta.MaxWindowSize)
		return make([]byte, minCap, allocCap)
	}
	return make([]byte, minCap)
}

func releaseDeltaWindowBuf(buf []byte) {
	if buf == nil || cap(buf) == 0 || cap(buf) > maxPooledDeltaWindowCap {
		return
	}
	reset := buf[:0]
	txnDeltaWindowBufPool.Put(&reset)
}

func openTxnStageTempFile(dir, prefix string) (*os.File, string, error) {
	basePrefix := filepath.Join(dir, prefix)
	var suffix [16]byte
	for range maxTxnTempRetries {
		target := basePrefix + string(strconv.AppendUint(suffix[:0], txnHashTmpSeq.Add(1), txnSequenceBase))
		f, err := os.OpenFile(target, os.O_RDWR|os.O_CREATE|os.O_EXCL, deltaTargetFilePerm) //nolint:gosec // repository-internal txn delta staging file
		if err == nil {
			return f, target, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, target, fmt.Errorf("create %sfile: %w", prefix, err)
		}
	}
	target := basePrefix + randomUUID()
	f, err := os.OpenFile(target, os.O_RDWR|os.O_CREATE|os.O_EXCL, deltaTargetFilePerm) //nolint:gosec // repository-internal txn delta staging file
	if err != nil {
		return nil, target, fmt.Errorf("create %sfile: %w", prefix, err)
	}
	return f, target, nil
}

func (t *Transaction) openTxnStageTempInDB(prefix string) (*os.File, string, error) {
	dbRoot, err := t.filesystem.openDBRoot()
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = dbRoot.Close() }()
	basePrefix := filepath.Join(t.txnRelative(), prefix)
	var suffix [16]byte
	for range maxTxnTempRetries {
		relTarget := basePrefix + string(strconv.AppendUint(suffix[:0], txnHashTmpSeq.Add(1), txnSequenceBase))
		f, openErr := dbRoot.OpenFile(relTarget, os.O_RDWR|os.O_CREATE|os.O_EXCL, deltaTargetFilePerm)
		if openErr == nil {
			return f, relTarget, nil
		}
		if !errors.Is(openErr, os.ErrExist) {
			return nil, relTarget, fmt.Errorf("create %sfile: %w", prefix, openErr)
		}
	}
	relTarget := basePrefix + randomUUID()
	f, openErr := dbRoot.OpenFile(relTarget, os.O_RDWR|os.O_CREATE|os.O_EXCL, deltaTargetFilePerm)
	if openErr != nil {
		return nil, relTarget, fmt.Errorf("create %sfile: %w", prefix, openErr)
	}
	return f, relTarget, nil
}

func (t *Transaction) removeTxnStageTempInDB(relTarget string) error {
	if relTarget == "" {
		return nil
	}
	dbRoot, err := t.filesystem.openDBRoot()
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	rmErr := removeInDBRootIfExists(dbRoot, relTarget)
	_ = dbRoot.Close()
	return rmErr
}

// ApplyTextDelta checks the optional base checksum and stages windows in the transaction directory.
// The handler owns the base descriptor until completion or a window error.
func (root *TxnRoot) ApplyTextDelta(ctx context.Context, nodePath string, checksum *svn.Checksum) (_ delta.WindowHandler, err error) {
	if !root.valid() {
		return nil, svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	t := root.transaction
	t.mu.Lock()
	defer t.mu.Unlock()
	node, err := root.requireNode(ctx, nodePath)
	if err != nil {
		return nil, err
	}
	if node.kind != svn.NodeFile {
		return nil, svn.NewError(svn.ErrFSNotFile, nodePath)
	}
	base, baseRel, size, err := t.stageDeltaBase(ctx, node, checksum)
	if err != nil {
		return nil, err
	}
	h := &txnWindowHandler{root: root, ctx: ctx, base: base, baseRel: baseRel, size: size, path: nodePath}
	ready := false
	defer func() {
		if !ready {
			err = h.removeFiles(err)
		}
	}()
	targetFile, targetRel, err := t.openTxnStageTempInDB("delta-")
	if err != nil {
		return nil, err
	}
	h.target = targetRel
	h.targetFile = targetFile
	if t.deltaHandlers == nil {
		t.deltaHandlers = make(map[*txnWindowHandler]struct{})
	}
	t.deltaHandlers[h] = struct{}{}
	ready = true
	return h, nil
}

type deltaBaseStageWriter struct {
	file  *os.File
	hash  hash.Hash
	count int64
}

func (w *deltaBaseStageWriter) Write(p []byte) (int, error) {
	n, err := w.file.Write(p)
	if n < 0 || n > len(p) {
		return 0, errors.New("fsfs: delta base stage writer returned invalid byte count")
	}
	if w.count > math.MaxInt64-int64(n) {
		return n, svn.NewError(svn.ErrFSCorrupt, "staged delta base size overflow")
	}
	w.count += int64(n)
	if n > 0 && w.hash != nil {
		_, _ = w.hash.Write(p[:n])
	}
	if err != nil {
		return n, fmt.Errorf("write staged delta base: %w", err)
	}
	return n, nil
}

// stageDeltaBase materializes a seekable base file only when the file already
// has content, avoiding temporary source-* file creation on newly added files.
func (t *Transaction) stageDeltaBase(ctx context.Context, node *txnNode, checksum *svn.Checksum) (*os.File, string, int64, error) {
	var (
		digest        hash.Hash
		releaseDigest func()
	)
	if checksum != nil {
		var err error
		digest, releaseDigest, err = acquireTxnChecksumHash(checksum.Kind)
		if err != nil {
			return nil, "", 0, svn.ErrChecksumMismatch
		}
		defer releaseDigest()
		if isWildcardTxnChecksum(checksum) {
			digest = nil
			checksum = nil
		}
	}
	if node.text == nil && node.baseNode.Text == nil {
		if checksum != nil && !checksum.IsEmpty() {
			return nil, "", 0, svn.NewError(svn.ErrChecksumMismatch, "base checksum")
		}
		return nil, "", 0, nil
	}
	base, baseRel, err := t.openTxnStageTempInDB("source-")
	if err != nil {
		return nil, "", 0, err
	}
	stage := deltaBaseStageWriter{file: base, hash: digest}
	var sumBuf [sha1.Size]byte
	if err = t.fileContents(ctx, node, &stage); err == nil && digest != nil && checksum != nil && !bytes.Equal(digest.Sum(sumBuf[:0]), checksum.Digest) {
		err = svn.NewError(svn.ErrChecksumMismatch, "base checksum")
	}
	if err != nil {
		_ = base.Close()
		_ = t.removeTxnStageTempInDB(baseRel)
		return nil, "", 0, err
	}
	return base, baseRel, stage.count, nil
}

type txnWindowHandler struct {
	root             *TxnRoot
	ctx              context.Context
	base             *os.File
	targetFile       *os.File
	sourceBuf        []byte
	targetBuf        []byte
	baseRel          string
	target, path     string
	size             int64
	writtenBytes     int64
	lastSourceOffset int64
	lastSourceLen    int
	hasView          bool
	closed           bool
	filesClosed      bool
}

func (h *txnWindowHandler) cleanupLocked(err error) error {
	delete(h.root.transaction.deltaHandlers, h)
	return h.removeFiles(err)
}

func (h *txnWindowHandler) removeFiles(err error) error {
	h.closed = true
	releaseDeltaWindowBuf(h.sourceBuf)
	h.sourceBuf = nil
	releaseDeltaWindowBuf(h.targetBuf)
	h.targetBuf = nil
	if h.filesClosed {
		return err
	}
	h.filesClosed = true
	var closeErr, targetCloseErr, baseErr, targetErr error
	t := h.root.transaction
	if h.base != nil {
		if cErr := h.base.Close(); cErr != nil {
			closeErr = fmt.Errorf("close delta source: %w", cErr)
		}
	}
	if h.baseRel != "" {
		baseErr = t.removeTxnStageTempInDB(h.baseRel)
		h.baseRel = ""
	}
	if h.targetFile != nil {
		if cErr := h.targetFile.Close(); cErr != nil {
			targetCloseErr = fmt.Errorf("close delta target: %w", cErr)
		}
	}
	if h.target != "" {
		targetErr = t.removeTxnStageTempInDB(h.target)
		h.target = ""
	}
	if closeErr != nil || targetCloseErr != nil || baseErr != nil || targetErr != nil {
		return errors.Join(err, closeErr, targetCloseErr, baseErr, targetErr)
	}
	return err
}

var (
	errDeltaClosed        = errors.New("text delta is closed")
	errDeltaAlreadyClosed = errors.New("text delta is already closed")
)

func (h *txnWindowHandler) Window(w *delta.Window) (err error) {
	if h == nil || !h.root.valid() {
		return svn.ErrIncorrectParams
	}
	if w == nil {
		return h.Close()
	}
	t := h.root.transaction
	t.mu.Lock()
	defer t.mu.Unlock()
	if h.closed {
		return errDeltaClosed
	}
	defer func() {
		if err != nil {
			err = h.cleanupLocked(err)
		}
	}()
	if err = h.ctx.Err(); err != nil {
		return err
	}
	if w.SourceLength < 0 || w.SourceLength > delta.MaxWindowSize || w.TargetLength < 0 || w.TargetLength > delta.MaxWindowSize || w.SourceOffset < 0 || w.SourceOffset > h.size-int64(w.SourceLength) {
		return svn.NewError(svn.ErrSvndiffInvalidOps, "source view")
	}
	source, err := h.loadSourceWindow(w.SourceOffset, w.SourceLength)
	if err != nil {
		return err
	}
	if cap(h.targetBuf) < w.TargetLength {
		releaseDeltaWindowBuf(h.targetBuf)
		h.targetBuf = acquireDeltaWindowBuf(w.TargetLength)[:0]
	}
	data, err := delta.ApplyWindowInto(h.targetBuf[:0], source, *w)
	if err != nil {
		return err
	}
	h.targetBuf = data
	if h.writtenBytes > math.MaxInt64-int64(len(data)) {
		return svn.NewError(svn.ErrFSCorrupt, "delta target size overflow")
	}
	h.writtenBytes += int64(len(data))
	if _, err = h.targetFile.Write(data); err != nil {
		return fmt.Errorf("write delta target: %w", err)
	}
	return nil
}

// loadSourceWindow enforces Apache Subversion's non-backwards-sliding source
// view invariant (svndiff.c:663-669, text_delta.c:650-656) while reusing any
// overlapping bytes already buffered in h.sourceBuf.
func (h *txnWindowHandler) loadSourceWindow(offset int64, length int) ([]byte, error) {
	if length == 0 {
		return nil, nil
	}
	if h.hasView && (offset < h.lastSourceOffset || offset+int64(length) < h.lastSourceOffset+int64(h.lastSourceLen)) {
		return nil, svn.NewError(svn.ErrSvndiffBackwardView, "backward-sliding delta source view")
	}
	overlap := 0
	if h.hasView {
		prevEnd := h.lastSourceOffset + int64(h.lastSourceLen)
		if offset < prevEnd {
			skip := int(offset - h.lastSourceOffset)
			overlap = min(h.lastSourceLen-skip, length)
			copy(h.sourceBuf[:overlap], h.sourceBuf[skip:skip+overlap])
		}
	}
	if cap(h.sourceBuf) < length {
		grown := acquireDeltaWindowBuf(length)
		copy(grown, h.sourceBuf[:overlap])
		releaseDeltaWindowBuf(h.sourceBuf)
		h.sourceBuf = grown
	}
	source := h.sourceBuf[:length]
	if overlap < length {
		if _, err := h.base.ReadAt(source[overlap:], offset+int64(overlap)); err != nil {
			return nil, fmt.Errorf("read delta source at offset %d: %w", offset+int64(overlap), err)
		}
	}
	h.hasView = true
	h.lastSourceOffset = offset
	h.lastSourceLen = length
	return source, nil
}

func (h *txnWindowHandler) Close() (err error) {
	if h == nil || !h.root.valid() {
		return svn.ErrIncorrectParams
	}
	t := h.root.transaction
	t.mu.Lock()
	defer t.mu.Unlock()
	if h.closed {
		return errDeltaAlreadyClosed
	}
	defer func() { err = h.cleanupLocked(err) }()
	if _, err = h.targetFile.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("seek delta target: %w", err)
	}
	return h.root.applyTextLocked(h.ctx, h.path, h.targetFile)
}

// findNodeNoStat resolves an already-canonical path inside a locked commit
// without re-statting the transaction changes file or allocating an ancestors
// slice.
func (root *TxnRoot) findNodeNoStat(ctx context.Context, cleaned string) (*txnNode, error) {
	current := root.node
	if cleaned == "/" || current == nil {
		return current, nil
	}
	for rest := cleaned[1:]; rest != ""; {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if current.kind != svn.NodeDir {
			return nil, svn.ErrFSNotDirectory
		}
		if err := current.loadChildren(ctx); err != nil {
			return nil, err
		}
		var name string
		name, rest, _ = strings.Cut(rest, "/")
		current = current.children[name]
		if current == nil {
			return nil, nil
		}
		if err := current.loadBaseNode(ctx); err != nil {
			return nil, err
		}
	}
	return current, nil
}

func (root *TxnRoot) lookup(ctx context.Context, nodePath string) (*txnNode, []*txnNode, error) {
	return root.lookupWithAncestors(ctx, nodePath, true)
}

func (root *TxnRoot) lookupWithAncestors(ctx context.Context, nodePath string, needAncestors bool) (*txnNode, []*txnNode, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if err := root.transaction.checkFresh(); err != nil {
		return nil, nil, err
	}
	cleaned, err := cleanPath(nodePath)
	if err != nil {
		return nil, nil, err
	}
	current := root.node
	if cleaned == "/" {
		return current, nil, nil
	}
	var ancestors []*txnNode
	if needAncestors {
		ancestors = make([]*txnNode, 0, strings.Count(cleaned, "/"))
	}
	for name := range strings.SplitSeq(strings.TrimPrefix(cleaned, "/"), "/") {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if current.kind != svn.NodeDir {
			return nil, nil, svn.NewError(svn.ErrFSNotDirectory, current.createdPath)
		}
		if err := current.loadChildren(ctx); err != nil {
			return nil, nil, err
		}
		if needAncestors {
			ancestors = append(ancestors, current)
		}
		current = current.children[name]
		if current == nil {
			return nil, ancestors, nil
		}
		if err := current.loadBaseNode(ctx); err != nil {
			return nil, nil, err
		}
	}
	return current, ancestors, nil
}

func (node *txnNode) loadBaseNode(ctx context.Context) error {
	if !node.lazy {
		return nil
	}
	child, err := node.base.filesystem.readNode(ctx, node.baseNode.ID)
	if err != nil {
		return err
	}
	if child.Kind != node.kind {
		return svn.ErrFSCorrupt
	}
	node.baseNode, node.lazy = child, false
	return nil
}

func (root *TxnRoot) requireNode(ctx context.Context, nodePath string) (*txnNode, error) {
	node, _, err := root.lookupWithAncestors(ctx, nodePath, false)
	if err == nil && node == nil {
		err = svn.NewError(svn.ErrFSNotFound, nodePath)
	}
	return node, err
}

func (root *TxnRoot) require(ctx context.Context, nodePath string) (*txnNode, []*txnNode, error) {
	node, ancestors, err := root.lookupWithAncestors(ctx, nodePath, true)
	if err == nil && node == nil {
		err = svn.NewError(svn.ErrFSNotFound, nodePath)
	}
	return node, ancestors, err
}

func (node *txnNode) loadChildren(ctx context.Context) error {
	if node.childrenReady {
		return nil
	}
	if node.kind != svn.NodeDir {
		return svn.NewError(svn.ErrFSNotDirectory, node.createdPath)
	}
	entries, err := node.base.directoryEntries(ctx, node.baseNode)
	if err != nil {
		return err
	}
	node.children = make(map[string]*txnNode, len(entries))
	for name, entry := range entries {
		node.children[name] = node.immutableChild(name, entry)
	}
	node.childrenReady = true
	return nil
}

func (node *txnNode) immutableChild(name string, entry directoryEntry) *txnNode {
	n := newTxnNode(node.base, path.Join(node.basePath, name), NodeRevision{ID: entry.id, Kind: entry.kind})
	n.lazy = true
	n.createdPath = path.Join(node.createdPath, name)
	return n
}

func (node *txnNode) resolveCopyRoot(ctx context.Context, fallback *FS) (*Root, error) {
	if node.base != nil {
		return node.base.ancestorRoot(ctx, node.baseNode.CopyRootRev)
	}
	return fallback.revisionRoot(ctx, node.baseNode.CopyRootRev)
}

// libsvn_fs_fs/tree.c:720-795,1205-1250. Compare IDs before cloning
// ancestors, but reserve new IDs in parent-to-child order.
func (t *Transaction) assignCopyIDs(ctx context.Context, nodes []*txnNode) error {
	if len(nodes) < 2 {
		return nil
	}
	child, parent := nodes[len(nodes)-1], nodes[len(nodes)-2]
	if child.dirty {
		return nil
	}
	base := &child.baseNode
	branch := child.copyFromRev.IsValid()
	if !branch && !child.newNode {
		root, err := child.resolveCopyRoot(ctx, t.filesystem)
		if err != nil {
			return err
		}
		copyRoot, err := root.nodeAt(ctx, base.CopyRootPath)
		if err != nil {
			return err
		}
		branch = copyRoot.ID.Node == base.ID.Node
	}
	parentCopy := parent.copyID()
	if err := t.assignCopyIDs(ctx, nodes[:len(nodes)-1]); err != nil {
		return err
	}
	// Copyroot follows node ancestry independently of the copy ID.
	if !branch {
		base.CopyRootRev, base.CopyRootPath = parent.baseNode.CopyRootRev, parent.baseNode.CopyRootPath
	}
	switch {
	case !child.copyFromRev.IsValid() && (!branch || base.ID.Copy == "0" || base.ID.Copy == parentCopy):
		child.mutableCopy = parent.copyID()
	case child.copyFromRev.IsValid() || child.createdPath != base.CreatedPath:
		copyID, allocErr := t.nextTempCopyID()
		if allocErr != nil {
			return allocErr
		}
		child.mutableCopy = copyID
	default:
		child.mutableCopy = base.ID.Copy
	}
	return nil
}

func (node *txnNode) copyID() string {
	id := node.mutableCopy
	if id == "" {
		id = node.baseNode.ID.Copy
	}
	return id
}

// Ported from subversion/libsvn_fs_fs/low_level.c (1.15.0): svn_fs_fs__write_noderev.
func (node *txnNode) writeCopyHeaders(record *bytes.Buffer, rev svn.Revnum) {
	if node.copyFromRev.IsValid() {
		record.WriteString("copyfrom: ")
		record.Write(strconv.AppendInt(record.AvailableBuffer(), int64(node.copyFromRev), 10))
		record.WriteByte(' ')
		record.WriteString(node.copyFromPath)
		record.WriteByte('\n')
		return // An explicit copy is its own implicit copyroot.
	}
	rootRev, rootPath := node.baseNode.CopyRootRev, node.baseNode.CopyRootPath
	if !rootRev.IsValid() {
		rootRev = rev
	}
	if rootRev != rev || rootPath != node.createdPath {
		record.WriteString("copyroot: ")
		record.Write(strconv.AppendInt(record.AvailableBuffer(), int64(rootRev), 10))
		record.WriteByte(' ')
		record.WriteString(rootPath)
		record.WriteByte('\n')
	}
}

func (node *txnNode) loadProperties(ctx context.Context) error {
	if node.propsReady {
		return nil
	}
	properties, err := node.base.NodeProps(ctx, node.basePath)
	if err != nil {
		return err
	}
	node.properties = properties
	node.propsReady = true
	return nil
}

// recordChange folds change into the transaction's changed-paths map and prunes
// invalidated descendant changes, porting Apache Subversion 1.15.0
// subversion/libsvn_fs_fs/transaction.c:fold_change and process_changes.
func (root *TxnRoot) recordChange(change fsapi.PathChange) error {
	nodePath := change.Path
	changes := root.transaction.changes
	if previous, found := changes[nodePath]; found {
		if err := foldExistingChange(root, nodePath, previous, change); err != nil {
			return err
		}
	} else if change.Kind == fsapi.ChangeReset {
		delete(root.deletions, nodePath)
		delete(root.transaction.legacyIDs, nodePath)
	} else {
		root.putChange(nodePath, change)
	}
	root.pruneDeletedDescendants(change)
	return nil
}

func parentCanonicalPath(p string) string {
	slash := strings.LastIndexByte(p, '/')
	if slash <= 0 {
		return "/"
	}
	return p[:slash]
}

func (root *TxnRoot) putChange(nodePath string, change fsapi.PathChange) {
	if _, exists := root.transaction.changes[nodePath]; !exists {
		if root.descendantCounts == nil {
			root.descendantCounts = make(map[string]int)
		}
		for p := nodePath; p != "/" && p != "." && p != ""; {
			p = parentCanonicalPath(p)
			root.descendantCounts[p]++
		}
	}
	root.transaction.changes[nodePath] = change
}

func (root *TxnRoot) removeChange(nodePath string) {
	if _, exists := root.transaction.changes[nodePath]; !exists {
		return
	}
	delete(root.transaction.changes, nodePath)
	for p := nodePath; p != "/" && p != "." && p != ""; {
		p = parentCanonicalPath(p)
		if n := root.descendantCounts[p] - 1; n <= 0 {
			delete(root.descendantCounts, p)
		} else {
			root.descendantCounts[p] = n
		}
	}
}

func foldExistingChange(root *TxnRoot, nodePath string, previous, change fsapi.PathChange) error {
	if previous.Kind == fsapi.ChangeDelete &&
		change.Kind != fsapi.ChangeAdd && change.Kind != fsapi.ChangeReplace && change.Kind != fsapi.ChangeReset {
		return svn.NewError(svn.ErrFSCorrupt, "invalid change ordering: non-add change on deleted path")
	}
	if change.Kind == fsapi.ChangeAdd && previous.Kind != fsapi.ChangeDelete && previous.Kind != fsapi.ChangeReset {
		return svn.NewError(svn.ErrFSCorrupt, "invalid change ordering: add change on preexisting path")
	}
	switch change.Kind {
	case fsapi.ChangeReset:
		root.removeChange(nodePath)
		delete(root.deletions, nodePath)
		delete(root.transaction.legacyIDs, nodePath)
	case fsapi.ChangeModify:
		previous.TextModified = previous.TextModified || change.TextModified
		previous.PropsModified = previous.PropsModified || change.PropsModified
		previous.MergeinfoModified = previous.MergeinfoModified || change.MergeinfoModified
		root.putChange(nodePath, previous)
	case fsapi.ChangeDelete:
		if previous.Kind == fsapi.ChangeAdd {
			root.removeChange(nodePath)
			return nil
		}
		if previous.Kind == fsapi.ChangeReplace {
			if orig, hasOrig := root.deletions[nodePath]; hasOrig {
				change = orig
			}
			delete(root.deletions, nodePath)
		}
		root.putChange(nodePath, change)
	case fsapi.ChangeAdd, fsapi.ChangeReplace:
		if previous.Kind == fsapi.ChangeDelete {
			if root.deletions == nil {
				root.deletions = make(map[string]fsapi.PathChange)
			}
			root.deletions[nodePath] = previous
			change.Kind = fsapi.ChangeReplace
		}
		root.putChange(nodePath, change)
	}
	return nil
}

func (root *TxnRoot) pruneDeletedDescendants(change fsapi.PathChange) {
	if change.Kind != fsapi.ChangeDelete && change.Kind != fsapi.ChangeReplace {
		return
	}
	// Skip scanning changes in O(1) when no recorded path has change.Path as a
	// proper ancestor (preserving O(N) performance across large file-deletion
	// batches while still pruning directory-to-file replacements).
	if root.descendantCounts[change.Path] == 0 {
		return
	}
	prefix := change.Path + "/"
	if change.Path == "/" {
		prefix = "/"
	}
	for p := range root.transaction.changes {
		if p != change.Path && strings.HasPrefix(p, prefix) {
			root.removeChange(p)
			delete(root.deletions, p)
		}
	}
}

func splitTxnPath(value string) (string, string, string, error) {
	cleaned, err := cleanPath(value)
	if err != nil {
		return "", "", "", err
	}
	if cleaned == "/" {
		return "", "", "", svn.NewError(svn.ErrIncorrectParams, "cannot replace transaction root")
	}
	return cleaned, path.Dir(cleaned), path.Base(cleaned), nil
}

func splitNewTxnPath(value string) (string, string, string, error) {
	cleaned, err := cleanValidNewPath(value)
	if err != nil {
		return "", "", "", err
	}
	if cleaned == "/" {
		return "", "", "", svn.NewError(svn.ErrIncorrectParams, "cannot replace transaction root")
	}
	return cleaned, path.Dir(cleaned), path.Base(cleaned), nil
}
