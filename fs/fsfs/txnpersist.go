package fsfs

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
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

const maxPooledTxnHashCap = 64 << 10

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
	root.recordChange(change)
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
		if err := os.WriteFile(t.path(txnNextIDsFile), []byte(strconv.FormatInt(t.nextNode, 36)+" "+strconv.FormatInt(t.nextCopy, 36)+"\n\x00"), 0o666); err != nil { //nolint:gosec // repository-internal txn file respecting umask
			return fmt.Errorf("write next transaction IDs: %w", err)
		}
		t.persistedNextNode = t.nextNode
		t.persistedNextCopy = t.nextCopy
	}
	return t.appendChange(node, change)
}

func (t *Transaction) appendChange(node *txnNode, change fsapi.PathChange) error {
	var data bytes.Buffer
	// tree.c:2601 uses the deleted node's own ID so prior edits fold.
	id := t.currentNodeID(node)
	t.rememberLegacyID(change.Path, id)
	t.writeChange(&data, id, change)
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
	file := t.nodePath(parent) + ".children"
	if deleting {
		return appendFile(file, fmt.Appendf(nil, "D %d\n%s\n", len(key), key))
	}
	value := child.kind.String() + " " + t.txnNodeID(child)
	return appendFile(file, fmt.Appendf(nil, "K %d\n%s\nV %d\n%s\n", len(key), key, len(value), value))
}

func (t *Transaction) putNode(node *txnNode, props bool) error {
	file := t.nodePath(node)
	if node.kind == svn.NodeDir && node.childrenReady && !node.childrenWritten {
		values := make(svn.Props, len(node.children))
		for name, child := range node.children {
			values[name] = []byte(child.kind.String() + " " + t.currentNodeID(child))
		}
		if err := writeTxnHash(file+".children", values); err != nil {
			return err
		}
		node.childrenWritten = true
	}
	if node.propsModified && props {
		if err := writeTxnHash(file+".props", node.properties); err != nil {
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
	if err := os.WriteFile(file, t.nodeRecord(node, text, properties), 0o666); err != nil { //nolint:gosec // repository-internal txn node record respecting umask
		return fmt.Errorf("write txn node record: %w", err)
	}
	return nil
}

func appendFile(name string, data []byte) error {
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o666) //nolint:gosec // repository-internal txn append respecting umask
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
	return fmt.Sprintf("%s.%s.t%s", nodeID, copyID, t.name)
}

func (t *Transaction) nodePath(node *txnNode) string {
	nodeID := node.baseNode.ID.Node
	if node.newNode {
		nodeID = node.temporaryID
	}
	return t.path("node." + nodeID + "." + node.copyID())
}

func (t *Transaction) nodeRecord(node *txnNode, text, properties *Representation) []byte {
	var record bytes.Buffer
	fmt.Fprintf(&record, "id: %s\ntype: %s\n", t.txnNodeID(node), node.kind.String())
	if !node.newNode {
		fmt.Fprintf(&record, "pred: %s\ncount: %d\n", node.baseNode.ID.String(), node.baseNode.Count+1)
	} else {
		fmt.Fprintln(&record, "count: 0")
	}
	if node.kind == svn.NodeDir && node.childrenReady {
		fmt.Fprintln(&record, "text: -1")
	} else if text != nil {
		fmt.Fprintf(&record, "text: %s\n", formatRepresentation(text))
	}
	if (node.propsModified || node.newNode) && properties != nil {
		fmt.Fprintln(&record, "props: -1")
	} else if properties != nil {
		fmt.Fprintf(&record, "props: %s\n", formatRepresentation(properties))
	}
	fmt.Fprintf(&record, "cpath: %s\n", node.createdPath)
	node.writeCopyHeaders(&record, svn.InvalidRevnum)
	writeMergeinfoHeaders(&record, node.baseNode.MergeinfoCount, node.baseNode.MergeinfoHere)
	fmt.Fprintln(&record)
	return record.Bytes()
}

// Ported from subversion/libsvn_fs_fs/low_level.c (1.15.0): svn_fs_fs__write_noderev.
func writeMergeinfoHeaders(record *bytes.Buffer, count int64, here bool) {
	if count > 0 {
		fmt.Fprintf(record, "minfo-cnt: %d\n", count)
	}
	if here {
		fmt.Fprintln(record, "minfo-here: y")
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
	if runtime.GOOS == "windows" {
		return appendFile(t.path(name), data)
	}
	if *slot == nil {
		f, err := os.OpenFile(t.path(name), os.O_CREATE|os.O_WRONLY|os.O_APPEND, txnFileMode)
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
	if runtime.GOOS == "windows" {
		if err := os.WriteFile(t.path(txnItemIdxFile), data, txnFileMode); err != nil {
			return fmt.Errorf("write txn itemidx: %w", err)
		}
		return nil
	}
	if t.itemIdxFile == nil {
		f, err := os.OpenFile(t.path(txnItemIdxFile), os.O_CREATE|os.O_WRONLY, txnFileMode)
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

const maxTxnTempRetries = 16

func openTxnHashTemp(name string, createMode os.FileMode) (*os.File, string, error) {
	var suffix [16]byte
	for range maxTxnTempRetries {
		tmpName := name + ".t" + string(strconv.AppendUint(suffix[:0], txnHashTmpSeq.Add(1), 36))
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
	buf, _ := txnHashBufPool.Get().(*bytes.Buffer)
	if buf == nil {
		buf = new(bytes.Buffer)
	}
	buf.Reset()
	defer func() {
		if buf.Cap() <= maxPooledTxnHashCap {
			buf.Reset()
			txnHashBufPool.Put(buf)
		}
	}()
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
