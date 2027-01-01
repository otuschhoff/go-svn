package fsfs

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"

	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/svnio"
	svnprops "github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/hashfile"
)

const (
	maxPooledTxnHashCap       = 64 << 10
	dirEntrySlabBytesPerChild = 28
)

//nolint:gochecknoglobals // reusable encoding buffer pool and monotonic temp suffix for writeTxnHash
var (
	txnHashBufPool = sync.Pool{
		New: func() any { return new(bytes.Buffer) },
	}
	txnHashTmpSeq atomic.Uint64
)

const (
	txnChangesFile = "changes"
	txnNextIDsFile = "next-ids"
	txnL2PFile     = "index.l2p"
	txnP2LFile     = "index.p2l"
	txnItemIdxFile = "itemidx"
)

func acquireTxnScratchBuf() *bytes.Buffer {
	buf, _ := txnHashBufPool.Get().(*bytes.Buffer)
	if buf == nil {
		buf = new(bytes.Buffer)
	}
	buf.Reset()
	return buf
}

func releaseTxnScratchBuf(buf *bytes.Buffer) {
	if buf != nil && buf.Cap() <= maxPooledTxnHashCap {
		buf.Reset()
		txnHashBufPool.Put(buf)
	}
}

// detachTxnScratchBytes returns an owned slice of buf's contents. Buffers within
// maxPooledTxnHashCap are cloned and returned to txnHashBufPool; oversized
// buffers (> 64 KiB) would be discarded by releaseTxnScratchBuf anyway, so their
// backing slice is transferred directly without a second allocation or copy.
func detachTxnScratchBytes(buf *bytes.Buffer) []byte {
	raw := buf.Bytes()
	if buf.Cap() > maxPooledTxnHashCap {
		return slices.Clip(raw)
	}
	out := bytes.Clone(raw)
	releaseTxnScratchBuf(buf)
	return out
}

// transaction.c: svn_fs_fs__put_node_revision, set_entry and write_change_entry.
// Only the first mutation of a child changes its ID in the parent.
func (root *TxnRoot) persist(ctx context.Context, ancestors []*txnNode, node *txnNode, kind fsapi.ChangeKind, text bool, propName string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	t := root.transaction
	change := fsapi.PathChange{Path: node.createdPath, Kind: kind, NodeKind: node.kind, TextModified: text, PropsModified: propName != "", MergeinfoModified: propName == svnprops.Mergeinfo, CopyFromRev: svn.InvalidRevnum}
	if kind == fsapi.ChangeAdd {
		change.CopyFromPath, change.CopyFromRev = node.copyFromPath, node.copyFromRev
	}
	nodes := ancestors
	if kind != fsapi.ChangeDelete {
		nodes = append(nodes, node)
	}
	if err := t.assignCopyIDs(ctx, nodes); err != nil {
		return err
	}
	if err := root.recordChange(change); err != nil {
		return err
	}
	update := !node.dirty || kind != fsapi.ChangeModify
	if kind != fsapi.ChangeDelete {
		node.dirty = true
		if err := t.putNode(node, change.PropsModified); err != nil {
			return err
		}
	}
	if update {
		if err := t.persistParents(ancestors, node, kind == fsapi.ChangeDelete); err != nil {
			return err
		}
	}
	if t.nextNode != t.persistedNextNode || t.nextCopy != t.persistedNextCopy {
		var nextBuf [48]byte
		nextBytes := strconv.AppendInt(nextBuf[:0], t.nextNode, txnSequenceBase)
		nextBytes = append(nextBytes, ' ')
		nextBytes = strconv.AppendInt(nextBytes, t.nextCopy, txnSequenceBase)
		nextBytes = append(nextBytes, '\n', 0)
		if err := t.overwriteTxnFileInDB(t.txnFileRelative(txnNextIDsFile), nextBytes); err != nil {
			return fmt.Errorf("write next transaction IDs: %w", err)
		}
		t.persistedNextNode = t.nextNode
		t.persistedNextCopy = t.nextCopy
	}
	return t.appendChange(node, change)
}

func (t *Transaction) appendChange(node *txnNode, change fsapi.PathChange) error {
	data := acquireTxnScratchBuf()
	defer releaseTxnScratchBuf(data)
	// tree.c:2601 uses the deleted node's own ID so prior edits fold.
	id := t.currentNodeID(node)
	t.rememberLegacyID(change.Path, id)
	t.writeChange(data, id, change)
	if err := t.appendTxnFile(&t.changesFile, txnChangesFile, data.Bytes()); err != nil {
		return err
	}
	t.changeSize += int64(data.Len())
	return nil
}

// Propagate new child IDs up to and including the first already-dirty parent.
func (t *Transaction) persistParents(ancestors []*txnNode, child *txnNode, deleting bool) error {
	for _, parent := range slices.Backward(ancestors) {

		wasDirty := parent.dirty
		parent.dirty = true
		if err := t.updateChild(parent, child, deleting); err != nil {
			return err
		}
		if wasDirty {
			break
		}
		child, deleting = parent, false
	}
	return nil
}

func (t *Transaction) updateChild(parent, child *txnNode, deleting bool) error {
	if !parent.childrenWritten {
		return t.putNode(parent, false)
	}
	key := path.Base(child.createdPath)
	relChildren := t.nodeRelative(parent) + ".children"
	buf := acquireTxnScratchBuf()
	defer releaseTxnScratchBuf(buf)
	if deleting {
		buf.WriteString("D ")
		buf.Write(strconv.AppendInt(buf.AvailableBuffer(), int64(len(key)), 10))
		buf.WriteByte('\n')
		buf.WriteString(key)
		buf.WriteByte('\n')
		return t.appendInDB(relChildren, buf.Bytes())
	}
	kindStr := child.kind.String()
	nodeID, copyID := child.baseNode.ID.Node, child.copyID()
	if child.newNode {
		nodeID = child.temporaryID
	}
	valLen := len(kindStr) + 1 + len(nodeID) + 1 + len(copyID) + 2 + len(t.name)
	buf.WriteString("K ")
	buf.Write(strconv.AppendInt(buf.AvailableBuffer(), int64(len(key)), 10))
	buf.WriteByte('\n')
	buf.WriteString(key)
	buf.WriteString("\nV ")
	buf.Write(strconv.AppendInt(buf.AvailableBuffer(), int64(valLen), 10))
	buf.WriteByte('\n')
	buf.WriteString(kindStr)
	buf.WriteByte(' ')
	buf.WriteString(nodeID)
	buf.WriteByte('.')
	buf.WriteString(copyID)
	buf.WriteString(".t")
	buf.WriteString(t.name)
	buf.WriteByte('\n')
	return t.appendInDB(relChildren, buf.Bytes())
}

func (t *Transaction) putNode(node *txnNode, props bool) error {
	if !node.newNode && (node.baseNode.Count < 0 || node.baseNode.Count == math.MaxInt64) {
		return svn.NewError(svn.ErrFSCorrupt, "invalid predecessor count")
	}
	relNode := t.nodeRelative(node)
	if node.kind == svn.NodeDir && node.childrenReady && !node.childrenWritten {
		values := make(svn.Props, len(node.children))
		slab := make([]byte, 0, len(node.children)*dirEntrySlabBytesPerChild)
		for name, child := range node.children {
			start := len(slab)
			slab = append(slab, child.kind.String()...)
			slab = append(slab, ' ')
			slab = t.appendCurrentNodeID(slab, child)
			values[name] = slab[start:len(slab):len(slab)]
		}
		if err := t.writeTxnHashInDB(relNode+".children", values); err != nil {
			return err
		}
		node.childrenWritten = true
	}
	if node.propsModified && props {
		if err := t.writeTxnHashInDB(relNode+".props", node.properties); err != nil {
			return err
		}
	}
	properties := node.baseNode.Properties
	if node.propsModified {
		properties = &Representation{Revision: -1}
	}
	text := node.baseNode.Text
	if node.text != nil {
		text = node.text
	}
	buf := acquireTxnScratchBuf()
	defer releaseTxnScratchBuf(buf)
	t.writeNodeRecordInto(buf, node, text, properties)
	if err := t.overwriteTxnFileInDB(relNode, buf.Bytes()); err != nil {
		return fmt.Errorf("write txn node record: %w", err)
	}
	return nil
}

func appendFile(name string, data []byte) error {
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_APPEND, txnFileMode) //nolint:gosec // repository-internal txn append respecting umask
	if err != nil {
		return fmt.Errorf("open transaction file for append: %w", err)
	}
	_, err = f.Write(data)
	if err = errors.Join(err, f.Close()); err != nil {
		return fmt.Errorf("append transaction data: %w", err)
	}
	return nil
}

func (t *Transaction) currentNodeID(node *txnNode) string {
	if node.dirty {
		return t.txnNodeID(node)
	}
	return node.baseNode.ID.String()
}

func (t *Transaction) txnNodeID(node *txnNode) string {
	nodeID, copyID := node.baseNode.ID.Node, node.copyID()
	if node.newNode {
		nodeID = node.temporaryID
	}
	return nodeID + "." + copyID + ".t" + t.name
}

func (t *Transaction) nodeFileName(node *txnNode) string {
	nodeID := node.baseNode.ID.Node
	if node.newNode {
		nodeID = node.temporaryID
	}
	return "node." + nodeID + "." + node.copyID()
}

func (t *Transaction) nodeRelative(node *txnNode) string {
	return t.txnFileRelative(t.nodeFileName(node))
}

func (t *Transaction) nodePath(node *txnNode) string {
	return t.path(t.nodeFileName(node))
}

func (t *Transaction) nodeRecord(node *txnNode, text, properties *Representation) []byte {
	buf := acquireTxnScratchBuf()
	defer releaseTxnScratchBuf(buf)
	t.writeNodeRecordInto(buf, node, text, properties)
	return bytes.Clone(buf.Bytes())
}

func (t *Transaction) writeNodeRecordInto(record *bytes.Buffer, node *txnNode, text, properties *Representation) {
	nodeID, copyID := node.baseNode.ID.Node, node.copyID()
	if node.newNode {
		nodeID = node.temporaryID
	}
	record.WriteString("id: ")
	record.WriteString(nodeID)
	record.WriteByte('.')
	record.WriteString(copyID)
	record.WriteString(".t")
	record.WriteString(t.name)
	record.WriteString("\ntype: ")
	record.WriteString(node.kind.String())
	record.WriteByte('\n')
	if !node.newNode {
		record.WriteString("pred: ")
		appendIDInto(record, node.baseNode.ID)
		record.WriteString("\ncount: ")
		record.Write(strconv.AppendInt(record.AvailableBuffer(), node.baseNode.Count+1, 10))
		record.WriteByte('\n')
	} else {
		record.WriteString("count: 0\n")
	}
	if node.kind == svn.NodeDir && node.childrenReady {
		record.WriteString("text: -1\n")
	} else if text != nil {
		record.WriteString("text: ")
		appendRepresentationInto(record, text)
		record.WriteByte('\n')
	}
	if (node.propsModified || node.newNode) && properties != nil {
		record.WriteString("props: -1\n")
	} else if properties != nil {
		record.WriteString("props: ")
		appendRepresentationInto(record, properties)
		record.WriteByte('\n')
	}
	record.WriteString("cpath: ")
	record.WriteString(node.createdPath)
	record.WriteByte('\n')
	node.writeCopyHeaders(record, svn.InvalidRevnum)
	writeMergeinfoHeaders(record, node.baseNode.MergeinfoCount, node.baseNode.MergeinfoHere)
	record.WriteByte('\n')
}

func appendCommittedID(dst []byte, id ID) []byte {
	dst = append(dst, id.Node...)
	dst = append(dst, '.')
	dst = append(dst, id.Copy...)
	dst = append(dst, '.', 'r')
	dst = strconv.AppendInt(dst, int64(id.Revision), 10)
	dst = append(dst, '/')
	return strconv.AppendInt(dst, id.Item, 10)
}

func (t *Transaction) appendCurrentNodeID(dst []byte, node *txnNode) []byte {
	if !node.dirty {
		return appendCommittedID(dst, node.baseNode.ID)
	}
	nodeID := node.baseNode.ID.Node
	if node.newNode {
		nodeID = node.temporaryID
	}
	dst = append(dst, nodeID...)
	dst = append(dst, '.')
	dst = append(dst, node.copyID()...)
	dst = append(dst, '.', 't')
	return append(dst, t.name...)
}

func appendIDInto(dst *bytes.Buffer, id ID) {
	dst.Write(appendCommittedID(dst.AvailableBuffer(), id))
}

func appendRepresentationInto(dst *bytes.Buffer, rep *Representation) {
	md5Value := rep.MD5
	if md5Value == "" {
		md5Value = zeroMD5Hex
	}
	dst.Write(strconv.AppendInt(dst.AvailableBuffer(), int64(rep.Revision), 10))
	dst.WriteByte(' ')
	dst.Write(strconv.AppendInt(dst.AvailableBuffer(), rep.Item, 10))
	dst.WriteByte(' ')
	dst.Write(strconv.AppendInt(dst.AvailableBuffer(), rep.Length, 10))
	dst.WriteByte(' ')
	dst.Write(strconv.AppendInt(dst.AvailableBuffer(), rep.ExpandedSize, 10))
	dst.WriteByte(' ')
	dst.WriteString(md5Value)
	if rep.SHA1 == "" && rep.Uniquifier == "" {
		return
	}
	dst.WriteByte(' ')
	if rep.SHA1 == "" {
		dst.WriteByte('-')
	} else {
		dst.WriteString(rep.SHA1)
	}
	dst.WriteByte(' ')
	if rep.Uniquifier == "" {
		dst.WriteByte('-')
	} else {
		dst.WriteString(rep.Uniquifier)
	}
}

// Ported from subversion/libsvn_fs_fs/low_level.c (1.15.0): svn_fs_fs__write_noderev.
func writeMergeinfoHeaders(record *bytes.Buffer, count int64, here bool) {
	if count > 0 {
		record.WriteString("minfo-cnt: ")
		record.Write(strconv.AppendInt(record.AvailableBuffer(), count, 10))
		record.WriteByte('\n')
	}
	if here {
		record.WriteString("minfo-here: y\n")
	}
}

func (t *Transaction) appendIndexes(e p2lEntry) error {
	if e.offset < 0 || e.size < 0 || e.item < 0 {
		return svn.ErrFSCorrupt
	}
	var l2p [protoL2PEntrySize]byte
	put := binary.LittleEndian.PutUint64
	put(l2p[:], uint64(e.offset)+1)
	put(l2p[protoL2PItemOffset:], uint64(e.item))
	// index.c:1836-1872 writes six uint64s; revision + 1 at byte 32 stays zero.
	var p2l [protoP2LEntrySize]byte
	put(p2l[:], uint64(e.offset))
	put(p2l[protoP2LSizeOffset:], uint64(e.size))
	put(p2l[protoP2LKindOffset:], e.kind)
	put(p2l[protoP2LChecksumOffset:], uint64(e.checksum))
	put(p2l[protoP2LItemOffset:], uint64(e.item))
	if err := t.appendTxnFile(&t.l2pFile, txnL2PFile, l2p[:]); err != nil {
		return err
	}
	if err := t.appendTxnFile(&t.p2lFile, txnP2LFile, p2l[:]); err != nil {
		return err
	}
	return t.writeItemIdx(e.item + 1)
}

// appendTxnFile appends directly without userspace buffering so external
// pre-commit hooks and OpenTxn observe each write immediately. On POSIX, the
// handle stays open across writes to avoid N open/close syscalls; on Windows,
// files are closed per write so abandoned test transactions never block
// TempDir cleanup.
func (t *Transaction) appendTxnFile(slot **os.File, name string, data []byte) error {
	rel := t.txnFileRelative(name)
	if runtime.GOOS == "windows" {
		return t.appendInDB(rel, data)
	}
	if *slot == nil {
		f, err := t.openTxnWriteHandleInDB(rel, true)
		if err != nil {
			return fmt.Errorf("open txn %s: %w", name, err)
		}
		*slot = f
	}
	if _, err := (*slot).Write(data); err != nil {
		return fmt.Errorf("append txn %s: %w", name, err)
	}
	return nil
}

func (t *Transaction) writeItemIdx(next int64) error {
	var buf [24]byte
	data := strconv.AppendInt(buf[:0], next, 10)
	rel := t.txnFileRelative(txnItemIdxFile)
	if runtime.GOOS == "windows" {
		if err := t.overwriteTxnFileInDB(rel, data); err != nil {
			return fmt.Errorf("write txn itemidx: %w", err)
		}
		return nil
	}
	if t.itemIdxFile == nil {
		f, err := t.openTxnWriteHandleInDB(rel, false)
		if err != nil {
			return fmt.Errorf("open txn itemidx: %w", err)
		}
		t.itemIdxFile = f
	}
	if _, err := t.itemIdxFile.WriteAt(data, 0); err != nil {
		return fmt.Errorf("write txn itemidx: %w", err)
	}
	if err := t.itemIdxFile.Truncate(int64(len(data))); err != nil {
		return fmt.Errorf("truncate txn itemidx: %w", err)
	}
	return nil
}

// openTxnWriteHandleInDB opens an existing regular transaction file without
// O_TRUNC (verifying os.SameFile against Lstat so an in-root symlink planted
// after Lstat can never truncate db/current) or creates a missing file with O_EXCL.
func (t *Transaction) openTxnWriteHandleInDB(rel string, appendMode bool) (*os.File, error) {
	dbRoot, err := t.filesystem.openDBRoot()
	if err != nil {
		return nil, err
	}
	defer func() { _ = dbRoot.Close() }()
	baseFlag := os.O_WRONLY | openRevFileFlags
	if appendMode {
		baseFlag |= os.O_APPEND
	}
	for range 2 {
		lstatInfo, stErr := dbRoot.Lstat(rel)
		if stErr == nil {
			return openExistingTxnHandleInRoot(dbRoot, rel, lstatInfo, baseFlag)
		}
		if !errors.Is(stErr, os.ErrNotExist) {
			return nil, fmt.Errorf("stat %s: %w", rel, stErr)
		}
		f, openErr := dbRoot.OpenFile(rel, baseFlag|os.O_CREATE|os.O_EXCL, txnFileMode)
		if errors.Is(openErr, os.ErrExist) {
			continue
		}
		if openErr != nil {
			return nil, openErr //nolint:wrapcheck // callers wrap with transaction file role
		}
		if _, statErr := statRegularMetadataHandle(f); statErr != nil {
			if errors.Is(statErr, errNotRegularMetadataFile) {
				return nil, svn.NewError(svn.ErrFSCorrupt, "transaction file "+rel+" is not a regular file")
			}
			return nil, statErr
		}
		return f, nil
	}
	return nil, svn.NewError(svn.ErrFSCorrupt, "concurrent replacement of "+rel)
}

func openExistingTxnHandleInRoot(dbRoot *os.Root, rel string, lstatInfo os.FileInfo, baseFlag int) (*os.File, error) {
	if lstatInfo.Mode()&os.ModeSymlink != 0 || !lstatInfo.Mode().IsRegular() {
		return nil, svn.NewError(svn.ErrFSCorrupt, "transaction file "+rel+" is not a regular file")
	}
	f, err := dbRoot.OpenFile(rel, baseFlag, txnFileMode)
	if err != nil {
		return nil, err //nolint:wrapcheck // callers wrap with transaction file role
	}
	info, statErr := statRegularMetadataHandle(f)
	if statErr != nil {
		if errors.Is(statErr, errNotRegularMetadataFile) {
			return nil, svn.NewError(svn.ErrFSCorrupt, "transaction file "+rel+" is not a regular file")
		}
		return nil, statErr
	}
	if !os.SameFile(lstatInfo, info) {
		_ = f.Close()
		return nil, svn.NewError(svn.ErrFSCorrupt, "transaction file "+rel+" is not a regular file")
	}
	return f, nil
}

func (t *Transaction) overwriteTxnFileInDB(rel string, data []byte) error {
	f, err := t.openTxnWriteHandleInDB(rel, false)
	if err != nil {
		return err
	}
	if truncErr := f.Truncate(0); truncErr != nil {
		_ = f.Close()
		return fmt.Errorf("truncate %s: %w", rel, truncErr)
	}
	_, writeErr := f.Write(data)
	return errors.Join(writeErr, f.Close())
}

func (t *Transaction) appendInDB(rel string, data []byte) error {
	f, err := t.openTxnWriteHandleInDB(rel, true)
	if err != nil {
		return fmt.Errorf("open transaction file for append: %w", err)
	}
	_, writeErr := f.Write(data)
	if err = errors.Join(writeErr, f.Close()); err != nil {
		return fmt.Errorf("append transaction data: %w", err)
	}
	return nil
}

func openTxnHashTempInRoot(dbRoot *os.Root, relTarget string, createMode os.FileMode) (*os.File, string, error) {
	var suffix [16]byte
	for range maxTxnTempRetries {
		tmpRel := relTarget + ".t" + string(strconv.AppendUint(suffix[:0], txnHashTmpSeq.Add(1), txnSequenceBase))
		f, err := dbRoot.OpenFile(tmpRel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, createMode)
		if err == nil {
			return f, tmpRel, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, tmpRel, fmt.Errorf("open txn temp %s: %w", tmpRel, err)
		}
	}
	tmpRel := relTarget + ".t" + randomUUID()
	f, err := dbRoot.OpenFile(tmpRel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, createMode)
	if err != nil {
		return nil, tmpRel, fmt.Errorf("open txn temp %s: %w", tmpRel, err)
	}
	return f, tmpRel, nil
}

func (t *Transaction) writeTxnHashInDB(rel string, values svn.Props) error {
	buf := acquireTxnScratchBuf()
	defer releaseTxnScratchBuf(buf)
	if err := hashfile.Write(buf, values); err != nil {
		return err
	}
	dbRoot, err := t.filesystem.openDBRoot()
	if err != nil {
		return err
	}
	defer func() { _ = dbRoot.Close() }()
	info, statErr := dbRoot.Lstat(rel)
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return fmt.Errorf("stat txn hash %s: %w", rel, statErr)
	}
	createMode := os.FileMode(txnFileMode)
	if info != nil {
		if !info.Mode().IsRegular() {
			return svn.NewError(svn.ErrFSCorrupt, "transaction hashfile "+rel+" is not a regular file")
		}
		createMode = txnTempFileMode
	}
	f, tmpRel, err := openTxnHashTempInRoot(dbRoot, rel, createMode)
	if err != nil {
		return err
	}
	_, err = f.Write(buf.Bytes())
	if err == nil && info != nil {
		err = f.Chmod(info.Mode().Perm())
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = dbRoot.Remove(tmpRel)
		return fmt.Errorf("write txn temp %s: %w", tmpRel, err)
	}
	if err := renameInDBRootRetry(dbRoot, tmpRel, rel); err != nil {
		_ = dbRoot.Remove(tmpRel)
		return err
	}
	return nil
}

const maxTxnTempRetries = 16

func openTxnHashTemp(name string, createMode os.FileMode) (*os.File, string, error) {
	var suffix [16]byte
	for range maxTxnTempRetries {
		tmpName := name + ".t" + string(strconv.AppendUint(suffix[:0], txnHashTmpSeq.Add(1), txnSequenceBase))
		f, err := os.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, createMode) //nolint:gosec // repository-internal txn staging file
		if err == nil {
			return f, tmpName, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, tmpName, fmt.Errorf("open txn temp %s: %w", tmpName, err)
		}
	}
	tmpName := name + ".t" + randomUUID()
	f, err := os.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, createMode) //nolint:gosec // repository-internal txn staging file
	if err != nil {
		return nil, tmpName, fmt.Errorf("open txn temp %s: %w", tmpName, err)
	}
	return f, tmpName, nil
}

// writeTxnHash atomically replaces an uncommitted transaction hashfile without
// fsync (transaction.c:1214). When replacing an existing file it stages with
// private 0600 permissions and restores the target's mode before renaming so
// previously private transaction files are never widened by umask; on first
// creation it retains standard umask permissions. Collisions with stale .t<seq>
// files left behind by a crashed process retry automatically.
func writeTxnHash(name string, values svn.Props) error {
	buf := acquireTxnScratchBuf()
	defer releaseTxnScratchBuf(buf)
	if err := hashfile.Write(buf, values); err != nil {
		return err
	}
	info, statErr := os.Stat(name)
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return fmt.Errorf("stat txn hash %s: %w", name, statErr)
	}
	createMode := os.FileMode(txnFileMode)
	if info != nil {
		createMode = txnTempFileMode
	}
	f, tmpName, err := openTxnHashTemp(name, createMode)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(buf.Bytes())
	var chmodErr error
	if writeErr == nil && info != nil {
		chmodErr = f.Chmod(info.Mode().Perm())
	}
	closeErr := f.Close()
	if writeErr != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("write txn temp %s: %w", tmpName, writeErr)
	}
	if chmodErr != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("chmod txn temp %s: %w", tmpName, chmodErr)
	}
	if closeErr != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("close txn temp %s: %w", tmpName, closeErr)
	}
	if err := svnio.Rename(tmpName, name); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("replace txn hash %s: %w", name, err)
	}
	return nil
}
