package fsfs

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"path"
	"strconv"
	"strings"

	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/hashfile"
)

// transaction.c: svn_fs_fs__put_node_revision, set_entry and write_change_entry.
// Only the first mutation of a child changes its ID in the parent.
func (root *TxnRoot) persist(ctx context.Context, ancestors []*txnNode, node *txnNode, kind fsapi.ChangeKind, text, props bool) error {
	if err := ctx.Err(); err != nil {
		return errctx.Wrap("persist transaction change", err)
	}
	t := root.transaction
	name := node.createdPath
	copyPath, rev := "", svn.InvalidRevnum
	if kind == fsapi.ChangeAdd {
		copyPath, rev = node.copyFromPath, node.copyFromRev
	}
	nextCopy := t.nextCopy
	nodes := ancestors
	if kind != fsapi.ChangeDelete {
		nodes = append(nodes, node)
	}
	if err := t.assignCopyIDs(ctx, nodes); err != nil {
		return err
	}
	root.recordChange(name, kind, node.kind, text, props, copyPath, rev)
	update := !node.dirty || kind != fsapi.ChangeModify
	if kind != fsapi.ChangeDelete {
		node.dirty = true
		if err := t.putNode(node, props); err != nil {
			return err
		}
	}
	if update {
		if err := t.persistParents(ancestors, node, kind == fsapi.ChangeDelete); err != nil {
			return err
		}
	}
	if kind == fsapi.ChangeAdd || text || nextCopy != t.nextCopy {
		if err := os.WriteFile(t.path("next-ids"), []byte(strconv.FormatInt(t.nextNode, 36)+" "+strconv.FormatInt(t.nextCopy, 36)+"\n\x00"), 0o666); err != nil { //nolint:gosec // repository-internal txn file respecting umask
			return errctx.Wrap("write next transaction IDs", err)
		}
	}
	return t.appendChange(node, fsapi.PathChange{Path: name, Kind: kind, NodeKind: node.kind, TextModified: text, PropsModified: props, CopyFromPath: copyPath, CopyFromRev: rev})
}

func (t *Transaction) appendChange(node *txnNode, change fsapi.PathChange) error {
	var data bytes.Buffer
	// tree.c:2601 uses the deleted node's own ID so prior edits fold.
	id := t.currentNodeID(node)
	t.rememberLegacyID(change.Path, id)
	t.writeChange(&data, id, change)
	if err := appendFile(t.path("changes"), data.Bytes()); err != nil {
		return err
	}
	t.changeSize += int64(data.Len())
	return nil
}

// Propagate new child IDs up to and including the first already-dirty parent.
func (t *Transaction) persistParents(ancestors []*txnNode, child *txnNode, deleting bool) error {
	for i := len(ancestors) - 1; i >= 0; i-- {
		parent := ancestors[i]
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
		return errctx.Wrap("open transaction file for append", err)
	}
	if _, err = f.Write(data); err != nil {
		_ = f.Close()
		return errctx.Wrap("append transaction data", err)
	}
	return errctx.Wrap("close appended transaction file", f.Close())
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
	parts := strings.Split(t.txnNodeID(node), ".")
	return t.path("node." + parts[0] + "." + parts[1])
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
	node.writeMergeinfoHeaders(&record)
	fmt.Fprintln(&record)
	return record.Bytes()
}

func (node *txnNode) writeMergeinfoHeaders(record *bytes.Buffer) {
	if node.base == nil || node.base.filesystem.format.Number < 3 {
		return
	}
	if node.baseNode.HasMergeinfoCount {
		fmt.Fprintf(record, "minfo-cnt: %d\n", node.baseNode.MergeinfoCount)
	}
	if node.baseNode.MergeinfoHere {
		fmt.Fprintln(record, "minfo-here: true")
	}
}

func (t *Transaction) appendIndexes(e p2lEntry) error {
	var l2p, p2l bytes.Buffer
	if err := binary.Write(&l2p, binary.LittleEndian, [2]int64{e.offset + 1, e.item}); err != nil {
		return errctx.Wrap("encode transaction L2P entry", err)
	}
	// index.c:1836-1872 writes six uint64s, including revision + 1.
	if err := binary.Write(&p2l, binary.LittleEndian, [2]int64{e.offset, e.size}); err != nil {
		return errctx.Wrap("encode transaction P2L range", err)
	}
	if err := binary.Write(&p2l, binary.LittleEndian, [3]uint64{e.kind, uint64(e.checksum), 0}); err != nil {
		return errctx.Wrap("encode transaction P2L metadata", err)
	}
	if err := binary.Write(&p2l, binary.LittleEndian, e.item); err != nil {
		return errctx.Wrap("encode transaction P2L item", err)
	}
	if err := appendFile(t.path("index.l2p"), l2p.Bytes()); err != nil {
		return err
	}
	if err := appendFile(t.path("index.p2l"), p2l.Bytes()); err != nil {
		return err
	}
	if err := os.WriteFile(t.path("itemidx"), []byte(strconv.FormatInt(e.item+1, 10)), 0o666); err != nil { //nolint:gosec // repository-internal txn itemidx respecting umask
		return fmt.Errorf("write txn itemidx: %w", err)
	}
	return nil
}

func writeTxnHash(name string, values svn.Props) error {
	var data bytes.Buffer
	if err := hashfile.Write(&data, values); err != nil {
		return errctx.Wrap("encode transaction hash", err)
	}
	// transaction.c:1214: txn state needs atomic replacement, not durability.
	return replaceFileAtomic(name, data.Bytes(), 0o666, false)
}
