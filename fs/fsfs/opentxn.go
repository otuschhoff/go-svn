package fsfs

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"

	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/hashfile"
)

var (
	txnName = regexp.MustCompile(`^[0-9]+-[0-9a-z]+$`)
	txnPart = regexp.MustCompile(`^(_[0-9a-z]+|[0-9a-z]+(-[0-9]+)?)$`)
)

// OpenTxn resumes a transaction from its FSFS files, not from a process cache.
// libsvn_fs_fs/transaction.c:4065-4104,1295-1315; tree.c:538-557.
func (f *FS) OpenTxn(ctx context.Context, name string) (fs.Txn, error) {
	if err := ctx.Err(); err != nil {
		return nil, errctx.Wrap("open FSFS transaction", err)
	}
	if !txnName.MatchString(name) {
		return nil, svn.ErrFSMalformedTxnID
	}
	t := &Transaction{filesystem: f, name: name, changes: make(map[string]fs.PathChange)}
	info, err := os.Stat(t.directory())
	if errors.Is(err, os.ErrNotExist) || err == nil && !info.IsDir() {
		return nil, svn.NewError(svn.ErrFSNoSuchTransaction, fmt.Sprintf("No such transaction '%s'", name)) //nolint:wrapcheck // OpenTxn returns the native SVN error for a missing transaction.
	}
	if err != nil {
		return nil, errctx.Wrap("inspect transaction directory", err)
	}
	if f.format.Number < 3 {
		t.legacyChanges, err = os.Stat(t.path("changes"))
		if err != nil {
			return nil, errctx.Wrap("identify legacy transaction changes", err)
		}
	}
	err = t.withLock(ctx, func() error { return t.load(ctx) })
	if err != nil {
		return nil, err
	}
	return t, nil
}

// The changes log is append-only (transaction.c:1693-1733). Every successful
// tree edit appends a record, even when folding will cancel the change.
func (t *Transaction) statChanges() (os.FileInfo, error) {
	info, err := os.Stat(t.path("changes"))
	if errors.Is(err, os.ErrNotExist) || err == nil && t.legacyChanges != nil && !os.SameFile(t.legacyChanges, info) {
		return nil, svn.ErrFSNoSuchTransaction
	}
	return info, errctx.Wrap("stat transaction changes", err)
}

func (t *Transaction) checkFresh() error {
	info, err := t.statChanges()
	if err != nil {
		return err
	}
	if info.Size() != t.changeSize {
		return fmt.Errorf("%w: reopen transaction %s", svn.ErrFSTxnOutOfDate, t.name)
	}
	return nil
}

func (t *Transaction) load(ctx context.Context) error {
	root, err := t.readMutable(ID{Node: "0", Copy: "0", Revision: -1})
	if err != nil {
		return err
	}
	if root.Kind != svn.NodeDir || root.Predecessor == nil {
		return svn.ErrFSCorrupt
	}
	t.base = root.Predecessor.Revision
	base, err := t.filesystem.revisionRoot(ctx, t.base)
	if err != nil {
		return err
	}
	// transaction.c:1354-1422 reserves node and copy IDs independently.
	data, err := os.ReadFile(t.path("next-ids"))
	if err != nil {
		return errctx.Wrap("read next node and copy IDs", err)
	}
	ids := strings.Fields(strings.TrimSuffix(string(data), "\x00"))
	if len(ids) != 2 {
		return svn.ErrFSCorrupt
	}
	for i, num := range []*int64{&t.nextNode, &t.nextCopy} {
		*num, err = strconv.ParseInt(ids[i], 36, 64)
		if err != nil || *num < 0 {
			return svn.ErrFSCorrupt
		}
	}
	if err = t.loadIndexes(); err != nil {
		return err
	}
	t.root = &TxnRoot{transaction: t}
	data, err = os.ReadFile(t.path("changes"))
	if err != nil {
		return errctx.Wrap("read transaction changes", err)
	}
	t.changeSize = int64(len(data))
	if _, err = readChanges(data, t.root); err != nil {
		return err
	}
	t.root.node, err = t.restoreNode(ctx, base, "/", "/", root)
	return err
}

func parseNodeID(value, txn string) (ID, error) {
	if txn != "" && strings.HasSuffix(value, ".t"+txn) {
		node, copyID, ok := strings.Cut(strings.TrimSuffix(value, ".t"+txn), ".")
		if !ok || !txnPart.MatchString(node) || !txnPart.MatchString(copyID) {
			return ID{}, svn.ErrFSCorrupt
		}
		return ID{Node: node, Copy: copyID, Revision: -1}, nil
	}
	return ParseID(value)
}

func (t *Transaction) readMutable(id ID) (NodeRevision, error) {
	data, err := os.ReadFile(t.path("node." + id.Node + "." + id.Copy))
	if err != nil {
		return NodeRevision{}, errctx.Wrap("read mutable node revision", err)
	}
	n, err := readNodeRevision(data, t.name)
	if err == nil && n.ID != id {
		return NodeRevision{}, svn.ErrFSCorrupt
	}
	return n, err
}

// Rebuild only the mutable subtree. Immutable descendants retain the source
// root and path so edits below a copy read the right predecessor.
func (t *Transaction) restoreNode(ctx context.Context, base *Root, source, dest string, r NodeRevision) (*txnNode, error) {
	if err := ctx.Err(); err != nil {
		return nil, errctx.Wrap("restore transaction node", err)
	}
	if r.CreatedPath != dest {
		return nil, svn.ErrFSCorrupt
	}
	if r.CopyFromRev.IsValid() {
		v, err := t.filesystem.revisionRoot(ctx, r.CopyFromRev)
		if err != nil {
			return nil, err
		}
		base, source = v, r.CopyFromPath
	}
	var pred NodeRevision
	var err error
	if r.Predecessor != nil {
		pred, err = t.filesystem.readNode(*r.Predecessor)
		if err != nil {
			return nil, err
		}
		if pred.Kind != r.Kind || pred.ID.Node != r.ID.Node {
			return nil, svn.ErrFSCorrupt
		}
	}
	n := newTxnNode(base, source, pred)
	n.kind, n.createdPath, n.dirty = r.Kind, dest, true
	if err = t.restoreNodeMetadata(n, &r); err != nil {
		return nil, err
	}
	switch {
	case n.kind == svn.NodeFile:
		err = t.restoreFileText(n, r.Text)
	case r.Text != nil && !r.Text.Revision.IsValid():
		err = t.restoreChildren(ctx, n)
	}
	if err != nil {
		return nil, err
	}
	return n, nil
}

func (t *Transaction) restoreNodeMetadata(n *txnNode, r *NodeRevision) error {
	if r.HasMergeinfoCount {
		n.baseNode.HasMergeinfoCount = true
		n.baseNode.MergeinfoCount = r.MergeinfoCount
		n.baseNode.MergeinfoHere = r.MergeinfoHere
	}
	// tree.c:1208-1255: the clone may have its own copy ID even without copyfrom.
	n.mutableCopy = r.ID.Copy
	n.baseNode.CopyRootRev, n.baseNode.CopyRootPath = r.CopyRootRev, r.CopyRootPath
	n.copyFromRev, n.copyFromPath = r.CopyFromRev, r.CopyFromPath
	if strings.HasPrefix(r.ID.Copy, "_") {
		id, err := strconv.ParseInt(r.ID.Copy[1:], 36, 64)
		if err != nil {
			return svn.ErrFSCorrupt
		}
		// Older Go transactions shared the node and copy sequence.
		t.nextCopy = max(t.nextCopy, id+1)
	}
	if r.Predecessor == nil {
		id, err := strconv.ParseInt(strings.TrimPrefix(r.ID.Node, "_"), 36, 64)
		if !strings.HasPrefix(r.ID.Node, "_") || err != nil || id >= t.nextNode {
			return fmt.Errorf("%w: invalid new node ID %s", svn.ErrFSCorrupt, r.ID.Node)
		}
		n.newNode = true
		n.temporaryID = r.ID.Node
		n.propsReady = true
		n.properties = make(svn.Props)
	}
	if r.Properties != nil && !r.Properties.Revision.IsValid() {
		f, err := os.Open(t.nodePath(n) + ".props")
		if err != nil {
			return errctx.Wrap("open transaction node properties", err)
		}
		n.properties, err = hashfile.Read(f)
		_ = f.Close()
		if err != nil {
			return errctx.Wrap("decode transaction node properties", err)
		}
		n.propsReady, n.propsModified = true, true
	}
	return nil
}

func (t *Transaction) restoreFileText(n *txnNode, rep *Representation) error {
	if rep == nil {
		return nil
	}
	if previous := n.baseNode.Text; previous == nil || *rep != *previous || t.changes[n.createdPath].TextModified {
		n.text = rep
	}
	if rep.Revision.IsValid() {
		return nil
	}
	if rep.MD5 == "" {
		return svn.ErrFSCorrupt
	}
	n.offset = rep.Item
	if t.filesystem.format.Addressing == AddressingLogical {
		if rep.Item < 3 || rep.Item-3 >= int64(len(t.entries)) {
			return svn.ErrFSCorrupt
		}
		n.offset = t.entries[rep.Item-3].offset
	}
	if n.offset >= t.protoSize || rep.Length > t.protoSize-n.offset {
		return svn.ErrFSCorrupt
	}
	if rep.SHA1 != "" && t.filesystem.config.EnableRepSharing {
		if t.textReps == nil {
			t.textReps = make(map[string]repCandidate)
		}
		t.textReps[rep.SHA1] = repCandidate{rep: rep, offset: n.offset, end: t.protoSize}
	}
	return nil
}

func (t *Transaction) restoreChildren(ctx context.Context, n *txnNode) error {
	entries, err := t.readChildren(t.nodePath(n) + ".children")
	if err != nil {
		return err
	}
	n.children = make(map[string]*txnNode, len(entries))
	n.childrenReady, n.childrenWritten = true, true
	for name, entry := range entries {
		if name == "" || name == "." || name == ".." || strings.Contains(name, "/") {
			return svn.ErrFSCorrupt
		}
		child, err := t.restoreChild(ctx, n, name, entry)
		if err != nil {
			return err
		}
		if child.kind != entry.kind {
			return svn.ErrFSCorrupt
		}
		n.children[name] = child
	}
	return nil
}

func (t *Transaction) restoreChild(ctx context.Context, parent *txnNode, name string, entry directoryEntry) (*txnNode, error) {
	if entry.id.Revision.IsValid() {
		return parent.immutableChild(name, entry), nil
	}
	rev, err := t.readMutable(entry.id)
	if err != nil {
		return nil, err
	}
	return t.restoreNode(ctx, parent.base, path.Join(parent.basePath, name), path.Join(parent.createdPath, name), rev)
}

func (t *Transaction) readChildren(name string) (map[string]directoryEntry, error) {
	f, err := os.Open(name) //nolint:gosec // The .children path uses validated transaction and node IDs.
	if err != nil {
		return nil, errctx.Wrap("open transaction directory entries", err)
	}
	defer f.Close()
	// cached_data.c:2603-2634. The initial hash ends at END; incremental K/D records end at EOF.
	reader := bufio.NewReader(f)
	values, err := hashfile.Read(reader)
	if err != nil {
		return nil, errctx.Wrap("decode transaction directory entries", err)
	}
	values, err = hashfile.ReadIncremental(io.MultiReader(reader, strings.NewReader("END\n")), values)
	if err != nil {
		return nil, errctx.Wrap("decode transaction directory updates", err)
	}
	return directoryValues(values, t.name)
}

// index.c:746,1836; transaction.c:1787-1839. Proto indexes contain fixed
// width records, not the packed varints of a committed revision.
func (t *Transaction) loadIndexes() error {
	info, err := os.Stat(t.protorevPath())
	if err != nil {
		return errctx.Wrap("stat transaction protorevision", err)
	}
	t.protoSize = info.Size()
	if t.filesystem.format.Addressing == AddressingPhysical {
		return nil
	}
	p, err := os.ReadFile(t.path("index.p2l"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return errctx.Wrap("read physical-to-logical transaction index", err)
	}
	if len(p) == 0 {
		t.protoSize = 0
		return nil
	}
	l, err := os.ReadFile(t.path("index.l2p"))
	if err != nil {
		return errctx.Wrap("read logical-to-physical transaction index", err)
	}
	next, err := readNumber(t.path("itemidx"))
	if err != nil {
		return err
	}
	if len(l)%16 != 0 || next != 3+int64(len(l)/16) {
		return svn.ErrFSCorrupt
	}
	return t.decodeProtoIndexes(p, l)
}

func (t *Transaction) decodeProtoIndexes(p, l []byte) error {
	// Earlier Go writers used a 32-bit type and checksum plus 12 padding bytes.
	legacyBytes := len(l)/16*48 - len(p)
	if legacyBytes < 0 || legacyBytes%4 != 0 || legacyBytes/4 > len(l)/16 {
		return svn.ErrFSCorrupt
	}
	u := binary.LittleEndian.Uint64
	var end int64
	for len(p) > 0 {
		width := 48
		if len(t.entries) < legacyBytes/4 {
			width = 44
		}
		item := int64(len(t.entries)) + 3
		checksum := binary.LittleEndian.Uint32(p[width-24:])
		rawSize := u(p[8:])
		if rawSize == 0 || rawSize > math.MaxInt64 {
			return svn.ErrFSCorrupt
		}
		size := int64(rawSize)
		if size > t.protoSize-end {
			return svn.ErrFSIndexInconsistent
		}
		if u(p) != uint64(end) || binary.LittleEndian.Uint32(p[16:]) != p2lFileRepresentation ||
			u(p[width-8:]) != uint64(item) || u(l) != uint64(end+1) || u(l[8:]) != uint64(item) {
			return svn.ErrFSCorrupt
		}
		t.entries = append(t.entries, p2lEntry{offset: end, size: size, kind: p2lFileRepresentation, checksum: checksum, item: item})
		end += size
		p = p[width:]
		l = l[16:]
	}
	t.protoSize = end
	return nil
}

// transaction.c:371-414: trim an interrupted, unindexed append only on
// acquiring a writable protorev. Recheck the index under the writer lock.
func (t *Transaction) prepareProto(file *os.File, actual int64) error {
	if actual == t.protoSize {
		return nil
	}
	if actual < t.protoSize || t.filesystem.format.Addressing == AddressingPhysical {
		return svn.ErrFSIndexInconsistent
	}
	current := Transaction{filesystem: t.filesystem, name: t.name}
	if err := current.loadIndexes(); err != nil {
		return err
	}
	if current.protoSize != t.protoSize {
		return svn.ErrFSTxnOutOfDate
	}
	return errctx.Wrap("trim interrupted protorevision append", file.Truncate(t.protoSize))
}
