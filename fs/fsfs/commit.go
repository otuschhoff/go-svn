package fsfs

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/binary"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/internal/fsaccess"
	"github.com/otuschhoff/go-svn/internal/svnio"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/hashfile"
)

const (
	p2lFileRepresentation = 1
	p2lDirRepresentation  = 2
	p2lFileProperties     = 3
	p2lDirProperties      = 4
	p2lNodeRevision       = 5
	p2lChanges            = 6
)

type revisionItem struct {
	number int64
	kind   uint64
	data   []byte
}

type commitNode struct {
	id         ID
	text       *Representation
	properties *Representation
}

type commitBuilder struct {
	transaction *Transaction
	revision    svn.Revnum
	nextItem    int64
	nodes       map[*txnNode]*commitNode
	items       []*revisionItem
	offset      int64
	physical    bool
	startNode   uint64
	startCopy   uint64
	props       map[string]repCandidate
	reps        []*Representation
}

// Commit publishes the transaction as a new revision. A valid revision means
// publication succeeded even if a later sync or cleanup returned an error.
func (t *Transaction) Commit(ctx context.Context, lockTokens map[string]string, keepLocks bool) (svn.Revnum, error) {
	defer func() { _ = t.filesystem.Close() }()
	if err := ctx.Err(); err != nil {
		return svn.InvalidRevnum, errctx.Wrap("commit transaction", err)
	}
	if fs := t.filesystem; fs.config.EnableRepSharing {
		if _, err := resolveRepCacheDriver(fs.repCacheDriver); err != nil {
			return svn.InvalidRevnum, err
		}
	}
	committed := svn.InvalidRevnum
	err := t.withLock(ctx, func() error {
		if err := t.checkFresh(); err != nil {
			return err
		}
		var err error
		committed, err = t.commitLocked(ctx, lockTokens, keepLocks)
		return err
	})
	if committed.IsValid() {
		if cleanup := t.finishRemoval(); err == nil {
			err = cleanup
		}
	}
	return committed, err
}

func (t *Transaction) commitLocked(ctx context.Context, lockTokens map[string]string, keepLocks bool) (svn.Revnum, error) {
	committed := svn.InvalidRevnum
	var reps []*Representation
	err := t.filesystem.withDBLock(ctx, "write-lock", func() error {
		youngest, startNode, startCopy, err := t.filesystem.readCurrent(ctx)
		if err != nil {
			return err
		}
		if youngest != t.base {
			if err = t.mergeYoungest(ctx, youngest); err != nil {
				return err
			}
		}
		locked, err := t.commitLocks(ctx, lockTokens)
		if err != nil {
			return err
		}
		builder := &commitBuilder{
			transaction: t, revision: youngest + 1, nextItem: 3 + int64(len(t.entries)),
			nodes: make(map[*txnNode]*commitNode), offset: t.protoSize,
			physical: t.filesystem.format.Addressing == AddressingPhysical,
		}
		currentPath := filepath.Join(t.filesystem.path, "db", "current")
		if err = builder.publish(ctx, currentPath, startNode, startCopy); err != nil {
			return err
		}
		// libsvn_fs_fs/transaction.c:3916-3926. The rename publishes the revision,
		// even if syncing the directory or cleaning up fails.
		committed, reps = builder.revision, builder.reps
		return t.finishCommit(currentPath, locked, keepLocks)
	})
	if err == nil && t.filesystem.config.EnableRepSharing {
		err = t.cacheReps(context.WithoutCancel(ctx), reps)
	}
	return committed, err
}

func (t *Transaction) commitLocks(ctx context.Context, lockTokens map[string]string) (map[string]*svn.Lock, error) {
	locked := make(map[string]*svn.Lock)
	for nodePath, change := range t.changes {
		if change.Kind == fsapi.ChangeReplace || change.Kind == fsapi.ChangeDelete && change.NodeKind == svn.NodeDir {
			// Removing a directory also touches locked descendants.
			locks, err := t.filesystem.GetLocks(ctx, nodePath, svn.DepthInfinity)
			if err != nil {
				return nil, err
			}
			maps.Copy(locked, locks)
			continue
		}
		lock, err := t.filesystem.GetLock(ctx, nodePath)
		if err != nil {
			return nil, err
		}
		if lock != nil {
			locked[nodePath] = lock
		}
	}
	return locked, validateCommitLocks(ctx, locked, lockTokens)
}

func validateCommitLocks(ctx context.Context, locked map[string]*svn.Lock, lockTokens map[string]string) error {
	for nodePath, lock := range locked {
		if err := fsaccess.CheckOwner(ctx, lock); err != nil {
			return err //nolint:wrapcheck // Preserve the ErrFSNoUser sentinel and the owner's typed SVN error.
		}
		if lockTokens[nodePath] != lock.Token {
			return fmt.Errorf("%w: %s", svn.ErrFSBadLockToken, nodePath)
		}
	}
	return nil
}

func (b *commitBuilder) publish(ctx context.Context, currentPath string, startNode, startCopy uint64) error {
	t := b.transaction
	current := strconv.FormatInt(int64(b.revision), 10) + "\n"
	if t.filesystem.format.Number < legacyTxnFormatCutoff {
		// transaction.c:3509: count even IDs of nodes deleted in the transaction.
		b.startNode, b.startCopy = startNode, startCopy
		if t.nextNode < 0 || t.nextCopy < 0 {
			return svn.ErrFSCorrupt
		}
		node, copyID := startNode+uint64(t.nextNode), startCopy+uint64(t.nextCopy)
		if node < startNode || copyID < startCopy {
			return svn.ErrFSCorrupt
		}
		current = fmt.Sprintf("%d %s %s\n", b.revision, strconv.FormatUint(node, 36), strconv.FormatUint(copyID, 36))
	}
	if t.filesystem.config.EnableRepSharing {
		b.props = make(map[string]repCandidate)
	}
	if err := b.buildNode(ctx, t.root.node); err != nil {
		return err
	}
	changes := b.buildChanges(ctx)
	if b.physical {
		changes = fmt.Appendf(changes, "%d %d\n", b.nodes[t.root.node].id.Item, b.offset)
	}
	b.addItem(1, p2lChanges, changes)
	revisionData, err := b.revisionSuffix()
	if err != nil {
		return err
	}
	if err := t.writeRevision(ctx, b.revision, revisionData); err != nil {
		return err
	}
	return replaceFile(currentPath, []byte(current), txnFileMode)
}

func (t *Transaction) writeRevision(ctx context.Context, next svn.Revnum, revisionData []byte) error {
	revisionPath := t.filesystem.unpackedRevisionPath(next)
	if err := os.MkdirAll(filepath.Dir(revisionPath), 0o755); err != nil { //nolint:gosec // Revision shards must remain traversable by read-only repository users, subject to umask.
		return errctx.Wrap("create revision shard", err)
	}
	properties, err := t.Properties(ctx)
	if err != nil {
		return err
	}
	// transaction.c:3614-3630: flags are not revision properties.
	delete(properties, "svn:check-ood")
	delete(properties, "svn:check-locks")
	if string(properties["svn:client-date"]) != "1" {
		properties["svn:date"] = []byte(svn.FormatDate(time.Now().UTC()))
	}
	delete(properties, "svn:client-date")
	revpropPath := t.filesystem.unpackedRevpropPath(next)
	if err := os.MkdirAll(filepath.Dir(revpropPath), 0o750); err != nil {
		return errctx.Wrap("create revision property shard", err)
	}
	if err := writeHashAtomic(revpropPath, properties); err != nil {
		return err
	}
	if err := t.finalize(revisionPath, revisionData, next-1); err != nil {
		_ = os.Remove(revpropPath)
		return err
	}
	return nil
}

func (t *Transaction) finishCommit(currentPath string, locked map[string]*svn.Lock, keepLocks bool) error {
	syncDir := t.syncCurrentDir
	if syncDir == nil {
		syncDir = syncDirectory
	}
	if err := syncDir(filepath.Dir(currentPath)); err != nil {
		return err
	}
	if !keepLocks {
		for nodePath := range locked {
			digest := lockDigest(nodePath)
			_ = os.Remove(t.filesystem.lockPath(digest))
			_ = t.filesystem.updateLockParents(nodePath, digest, false)
		}
	}
	return t.removeData()
}

// transaction.c: write_final_rev. Append only metadata and publish the
// synced protorev before advancing current.
func (t *Transaction) finalize(dest string, suffix []byte, previous svn.Revnum) error {
	// libsvn_fs_fs/transaction.c:3890-3895, util.c:631: inherit the previous revision (possibly packed).
	ref, _, _, err := t.filesystem.revisionPath(previous)
	if err != nil {
		return err
	}
	perms, err := os.Stat(ref)
	if err != nil {
		return errctx.Wrap("stat previous revision", err)
	}
	name := t.protorevPath()
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_APPEND, 0) //nolint:gosec // protorevPath derives this path from the repository and transaction ID.
	if err != nil {
		return errctx.Wrap("open prototype revision", err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return errctx.Wrap("stat prototype revision", err)
	}
	if err = t.prepareProto(f, info.Size()); err != nil {
		_ = f.Close()
		return err
	}
	if _, err = f.Write(suffix); err == nil {
		err = f.Chmod(perms.Mode().Perm())
	}
	if err == nil {
		err = syncFile(f)
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = svnio.Rename(name, dest)
	}
	if err != nil {
		_ = os.Chmod(name, info.Mode().Perm())
		_ = os.Truncate(name, t.protoSize)
		return errctx.Wrap("finalize revision", err)
	}
	return syncDirectory(filepath.Dir(dest))
}

func (b *commitBuilder) nextNumber() int64 {
	if b.physical {
		return b.offset
	}
	n := b.nextItem
	b.nextItem++
	return n
}

func (b *commitBuilder) addItem(number int64, kind uint64, data []byte) {
	b.items = append(b.items, &revisionItem{number: number, kind: kind, data: data})
	b.offset += int64(len(data))
}

func (b *commitBuilder) buildNode(ctx context.Context, node *txnNode) error {
	if err := ctx.Err(); err != nil {
		return errctx.Wrap("build revision node", err)
	}
	info := &commitNode{text: node.baseNode.Text, properties: node.baseNode.Properties}
	b.nodes[node] = info
	if node.kind == svn.NodeDir && node.childrenWritten {
		text, err := b.buildDirectory(ctx, node)
		if err != nil {
			return err
		}
		info.text = text
	} else if node.text != nil {
		rep := *node.text
		if !rep.Revision.IsValid() {
			rep.Revision = b.revision
		}
		info.text = &rep
	}
	if node.propsModified {
		properties, err := b.buildProperties(ctx, node)
		if err != nil {
			return err
		}
		info.properties = properties
	}
	b.rememberRep(info.text)
	b.rememberRep(info.properties)
	info.id = b.permanentID(node)
	b.addItem(info.id.Item, p2lNodeRevision, b.nodeRecord(node, info))
	return nil
}

func (b *commitBuilder) rememberRep(rep *Representation) {
	if b.props != nil && rep != nil && rep.SHA1 != "" && rep.Revision == b.revision {
		b.reps = append(b.reps, rep)
	}
}

func (b *commitBuilder) permanentID(node *txnNode) ID {
	item := int64(2)
	if b.physical || node != b.transaction.root.node {
		item = b.nextNumber()
	}
	nodeID, copyID := node.baseNode.ID.Node, node.copyID()
	if strings.HasPrefix(copyID, "_") {
		copyID = b.permanentIDPart(copyID, b.startCopy)
	}
	if node.newNode {
		nodeID = b.permanentIDPart(node.temporaryID, b.startNode)
	}
	return ID{Node: nodeID, Copy: copyID, Revision: b.revision, Item: item}
}

func (b *commitBuilder) buildDirectory(ctx context.Context, node *txnNode) (*Representation, error) {
	for _, name := range sortedTxnChildren(node.children) {
		child := node.children[name]
		if !child.dirty {
			continue
		}
		if err := b.buildNode(ctx, child); err != nil {
			return nil, err
		}
	}
	var directory bytes.Buffer
	values := make(svn.Props, len(node.children))
	for name, child := range node.children {
		values[name] = []byte(child.kind.String() + " " + b.nodeID(child).String())
	}
	if err := hashfile.Write(&directory, values); err != nil {
		return nil, errctx.Wrap("encode revision directory", err)
	}
	return b.container(ctx, node, p2lDirRepresentation, directory.Bytes())
}

func (b *commitBuilder) buildProperties(ctx context.Context, node *txnNode) (*Representation, error) {
	if len(node.properties) == 0 {
		return nil, nil
	}
	var properties bytes.Buffer
	if err := hashfile.Write(&properties, node.properties); err != nil {
		return nil, errctx.Wrap("encode revision node properties", err)
	}
	kind := uint64(p2lFileProperties)
	if node.kind == svn.NodeDir {
		kind = p2lDirProperties
	}
	return b.container(ctx, node, kind, properties.Bytes())
}

func (b *commitBuilder) nodeID(node *txnNode) ID {
	if info := b.nodes[node]; info != nil {
		return info.id
	}
	return node.baseNode.ID
}

func (b *commitBuilder) nodeRecord(node *txnNode, info *commitNode) []byte {
	var record bytes.Buffer
	fmt.Fprintf(&record, "id: %s\ntype: %s\n", info.id.String(), node.kind.String())
	if !node.newNode {
		fmt.Fprintf(&record, "pred: %s\ncount: %d\n", node.baseNode.ID.String(), node.baseNode.Count+1)
	} else {
		fmt.Fprintln(&record, "count: 0")
	}
	if info.text != nil {
		fmt.Fprintf(&record, "text: %s\n", formatRepresentation(info.text))
	}
	if info.properties != nil {
		props := *info.properties
		if b.transaction.filesystem.format.Number >= 8 {
			props.SHA1 = ""
		}
		fmt.Fprintf(&record, "props: %s\n", formatRepresentation(&props))
	}
	fmt.Fprintf(&record, "cpath: %s\n", node.createdPath)
	node.writeCopyHeaders(&record, info.id.Revision)
	node.writeMergeinfoHeaders(&record)
	fmt.Fprintln(&record)
	return record.Bytes()
}

func formatRepresentation(representation *Representation) string {
	if representation.SHA1 == "" && representation.Uniquifier == "" {
		return fmt.Sprintf("%d %d %d %d %s", representation.Revision, representation.Item, representation.Length, representation.ExpandedSize, representation.MD5)
	}
	sha1Value, uniquifier := representation.SHA1, representation.Uniquifier
	if sha1Value == "" {
		sha1Value = "-"
	}
	if uniquifier == "" {
		uniquifier = "-"
	}
	return fmt.Sprintf("%d %d %d %d %s %s %s", representation.Revision, representation.Item, representation.Length, representation.ExpandedSize, representation.MD5, sha1Value, uniquifier)
}

func (b *commitBuilder) buildChanges(ctx context.Context) []byte {
	paths := make([]string, 0, len(b.transaction.changes))
	for nodePath := range b.transaction.changes {
		paths = append(paths, nodePath)
	}
	sort.Strings(paths)
	var data bytes.Buffer
	for _, nodePath := range paths {
		change := b.transaction.changes[nodePath]
		id := b.transaction.legacyIDs[nodePath]
		if id == "" {
			id = "0.0.r0/2"
			if node, _, err := b.transaction.root.lookup(ctx, nodePath); err == nil && node != nil {
				id = b.nodeID(node).String()
			}
		}
		b.transaction.writeChange(&data, id, change)
	}
	fmt.Fprintln(&data)
	return data.Bytes()
}

func (b *commitBuilder) revisionSuffix() ([]byte, error) {
	var data bytes.Buffer
	var entries []p2lEntry
	var start int64
	if b.transaction != nil {
		start = b.transaction.protoSize
		entries = append(entries, b.transaction.entries...)
	}
	locations := make(map[int64]int64, len(entries)+len(b.items))
	for i := range entries {
		entries[i].revision = b.revision
		locations[entries[i].item] = entries[i].offset
	}
	for _, item := range b.items {
		offset := start + int64(data.Len())
		data.Write(item.data)
		if !b.physical {
			locations[item.number] = offset
			entries = append(entries, p2lEntry{offset: offset, size: int64(len(item.data)), kind: item.kind, checksum: fnv1a32x4(item.data), revision: b.revision, item: item.number})
		}
	}
	if b.physical {
		return data.Bytes(), nil
	}
	l2pOffset := start + int64(data.Len())
	config := defaultConfig(8)
	if b.transaction != nil {
		config = b.transaction.filesystem.config
	}
	l2p := encodeL2P(b.revision, locations, config.L2PPageSize)
	p2l := encodeP2L(b.revision, l2pOffset, entries, config.P2LPageSize)
	data.Write(l2p)
	p2lOffset := start + int64(data.Len())
	data.Write(p2l)
	l2pDigest, p2lDigest := md5.Sum(l2p), md5.Sum(p2l)
	footer := fmt.Sprintf("%d %x %d %x", l2pOffset, l2pDigest, p2lOffset, p2lDigest)
	footerSize := len(footer)
	if footerSize > 255 {
		return nil, fmt.Errorf("%w: logical footer is too long", svn.ErrFSCorrupt)
	}
	data.WriteString(footer)
	data.WriteByte(byte(footerSize))
	return data.Bytes(), nil
}

func encodeL2P(revision svn.Revnum, locations map[int64]int64, pageSize int64) []byte {
	maximum := int64(0)
	for item := range locations {
		if item > maximum {
			maximum = item
		}
	}
	// index.c:845-860: offsets are delta-coded independently per page.
	pages := maximum/pageSize + 1
	var index, page bytes.Buffer
	index.WriteString("L2P-INDEX\n")
	writeUnsigned(&index, int64(revision))
	writeUnsigned(&index, pageSize)
	writeUnsigned(&index, 1)
	writeUnsigned(&index, pages)
	writeUnsigned(&index, pages)
	for first := int64(0); first <= maximum; first += pageSize {
		size := min(pageSize, maximum+1-first)
		start := page.Len()
		var previous int64
		for item := first; item < first+size; item++ {
			var current int64
			if offset, ok := locations[item]; ok {
				current = offset + 1
			}
			writeSigned(&page, current-previous)
			previous = current
		}
		writeUnsigned(&index, int64(page.Len()-start))
		writeUnsigned(&index, size)
	}
	index.Write(page.Bytes())
	return index.Bytes()
}

func encodeP2L(revision svn.Revnum, dataSize int64, entries []p2lEntry, pageSize int64) []byte {
	pages := (dataSize-1)/pageSize + 1
	entries = append(entries, p2lEntry{offset: dataSize, size: pages*pageSize - dataSize, revision: revision})
	var index, page bytes.Buffer
	index.WriteString("P2L-INDEX\n")
	writeUnsigned(&index, int64(revision))
	writeUnsigned(&index, dataSize)
	writeUnsigned(&index, pageSize)
	writeUnsigned(&index, pages)
	start, end := 0, pageSize
	lastCompound, lastRevision := int64(0), int64(revision)
	for _, entry := range entries {
		// index.c:2043-2063: an item belongs to the page where it ends.
		for entry.offset+entry.size > end {
			writeUnsigned(&index, int64(page.Len()-start))
			start = page.Len()
			end += pageSize
		}
		if page.Len() == start {
			writeUnsigned(&page, entry.offset)
			lastCompound, lastRevision = 0, int64(revision)
		}
		writeUnsigned(&page, entry.size)
		compound := entry.item*8 + int64(entry.kind) //nolint:gosec // FSFS reserves the low three bits for the item kind (0 through 6).
		writeSigned(&page, compound-lastCompound)
		writeSigned(&page, int64(entry.revision)-lastRevision)
		writeUnsigned(&page, int64(entry.checksum))
		lastCompound, lastRevision = compound, int64(entry.revision)
	}
	writeUnsigned(&index, int64(page.Len()-start))
	index.Write(page.Bytes())
	return index.Bytes()
}

func writeUnsigned(writer *bytes.Buffer, value int64) {
	writer.Write(binary.AppendUvarint(writer.AvailableBuffer(), uint64(value))) //nolint:gosec // FSFS index counts, sizes, revisions and offsets are nonnegative.
}

func writeSigned(writer *bytes.Buffer, value int64) {
	writer.Write(binary.AppendVarint(writer.AvailableBuffer(), value))
}

func sortedTxnChildren(children map[string]*txnNode) []string {
	names := make([]string, 0, len(children))
	for name := range children {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// transaction.c:3091: global base-36 IDs before format 3, revision-local thereafter.
func (b *commitBuilder) permanentIDPart(temporary string, start uint64) string {
	counter := strings.TrimPrefix(temporary, "_")
	if counter == "" {
		counter = "0"
	}
	if start != 0 {
		n, _ := strconv.ParseUint(counter, 36, 64) // validated when restoring mutable IDs
		return strconv.FormatUint(start+n, 36)
	}
	// Apache libsvn_fs_fs/id.c:171-175 uses a base-36 counter but a decimal revision.
	return counter + "-" + strconv.FormatInt(int64(b.revision), 10)
}

func (filesystem *FS) unpackedRevisionPath(revision svn.Revnum) string {
	base := filepath.Join(filesystem.path, "db", "revs")
	if filesystem.format.Layout == LayoutLinear {
		return filepath.Join(base, strconv.FormatInt(int64(revision), 10))
	}
	return filepath.Join(base, strconv.FormatInt(int64(revision)/filesystem.format.ShardSize, 10), strconv.FormatInt(int64(revision), 10))
}

func (filesystem *FS) unpackedRevpropPath(revision svn.Revnum) string {
	base := filepath.Join(filesystem.path, "db", "revprops")
	if filesystem.format.Layout == LayoutLinear {
		return filepath.Join(base, strconv.FormatInt(int64(revision), 10))
	}
	return filepath.Join(base, strconv.FormatInt(int64(revision)/filesystem.format.ShardSize, 10), strconv.FormatInt(int64(revision), 10))
}
