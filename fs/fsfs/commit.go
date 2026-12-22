package fsfs

import (
	"bytes"
	"context"
	"crypto/md5"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	fsapi "github.com/otuschhoff/go-svn/fs"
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

func (transaction *Transaction) Commit(ctx context.Context, lockTokens map[string]string, keepLocks bool) (svn.Revnum, error) {
	defer transaction.filesystem.Close()
	if err := ctx.Err(); err != nil {
		return svn.InvalidRevnum, err
	}
	if fs := transaction.filesystem; fs.config.EnableRepSharing {
		if _, err := resolveRepCacheDriver(fs.repCacheDriver); err != nil {
			return svn.InvalidRevnum, err
		}
	}
	committed := svn.InvalidRevnum
	err := transaction.withLock(ctx, func() error {
		if err := transaction.checkFresh(); err != nil {
			return err
		}
		var err error
		committed, err = transaction.commitLocked(ctx, lockTokens, keepLocks)
		return err
	})
	if committed.IsValid() {
		if cleanup := transaction.finishRemoval(); err == nil {
			err = cleanup
		}
	}
	return committed, err
}

func (transaction *Transaction) commitLocked(ctx context.Context, lockTokens map[string]string, keepLocks bool) (svn.Revnum, error) {
	committed := svn.InvalidRevnum
	var reps []*Representation
	err := transaction.filesystem.withDBLock(ctx, "write-lock", func() error {
		youngest, startNode, startCopy, err := transaction.filesystem.readCurrent(ctx)
		if err != nil {
			return err
		}
		if youngest != transaction.base {
			if mergeYoungestErr := transaction.mergeYoungest(ctx, youngest); mergeYoungestErr != nil {
				return mergeYoungestErr
			}
		}
		locked := make(map[string]*svn.Lock)
		for nodePath, change := range transaction.changes {
			if change.Kind == fsapi.ChangeReplace || change.Kind == fsapi.ChangeDelete && change.NodeKind == svn.NodeDir {
				// Removing a directory also touches locked descendants.
				locks, getLocksErr := transaction.filesystem.GetLocks(ctx, nodePath, svn.DepthInfinity)
				if getLocksErr != nil {
					return getLocksErr
				}
				maps.Copy(locked, locks)
				continue
			}
			lock, getLockErr := transaction.filesystem.GetLock(ctx, nodePath)
			if getLockErr != nil {
				return getLockErr
			}
			if lock != nil {
				locked[nodePath] = lock
			}
		}
		for nodePath, lock := range locked {
			if err := fsaccess.CheckOwner(ctx, lock); err != nil {
				return err
			}
			if lockTokens[nodePath] != lock.Token {
				return fmt.Errorf("%w: %s", svn.ErrFSBadLockToken, nodePath)
			}
		}
		next := youngest + 1
		builder := &commitBuilder{transaction: transaction, revision: next, nextItem: 3 + int64(len(transaction.entries)), nodes: make(map[*txnNode]*commitNode), offset: transaction.protoSize, physical: transaction.filesystem.format.Addressing == AddressingPhysical}
		currentPath := filepath.Join(transaction.filesystem.path, "db", "current")
		current := strconv.FormatInt(int64(next), 10) + "\n"
		if transaction.filesystem.format.Number < 3 {
			// transaction.c:3509: count even IDs of nodes deleted in the transaction.
			builder.startNode, builder.startCopy = startNode, startCopy
			node, copyID := startNode+uint64(transaction.nextNode), startCopy+uint64(transaction.nextCopy)
			if node < startNode || copyID < startCopy {
				return svn.ErrFSCorrupt
			}
			current = fmt.Sprintf("%d %s %s\n", next, strconv.FormatUint(node, 36), strconv.FormatUint(copyID, 36))
		}
		if transaction.filesystem.config.EnableRepSharing {
			builder.props = make(map[string]repCandidate)
		}
		if buildNodeErr := builder.buildNode(ctx, transaction.root.node); buildNodeErr != nil {
			return buildNodeErr
		}
		reps = builder.reps
		changes, err := builder.buildChanges(ctx)
		if err != nil {
			return err
		}
		if builder.physical {
			changes = fmt.Appendf(changes, "%d %d\n", builder.nodes[transaction.root.node].id.Item, builder.offset)
		}
		builder.addItem(1, p2lChanges, changes)
		revisionData, err := builder.revisionSuffix()
		if err != nil {
			return err
		}
		revisionPath := transaction.filesystem.unpackedRevisionPath(next)
		if err := os.MkdirAll(filepath.Dir(revisionPath), 0o755); err != nil {
			return err
		}
		properties, err := transaction.Properties(ctx)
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
		revpropPath := transaction.filesystem.unpackedRevpropPath(next)
		if err := os.MkdirAll(filepath.Dir(revpropPath), 0o750); err != nil {
			return err
		}
		if err := writeHashAtomic(revpropPath, properties); err != nil {
			return err
		}
		if err := transaction.finalize(revisionPath, revisionData, youngest); err != nil {
			_ = os.Remove(revpropPath)
			return err
		}
		if err := replaceFile(currentPath, []byte(current), 0o666); err != nil {
			return err
		}
		// libsvn_fs_fs/transaction.c:3916-3926. The rename publishes the revision,
		// even if syncing the directory or cleaning up fails.
		committed = next
		syncDir := transaction.syncCurrentDir
		if syncDir == nil {
			syncDir = syncDirectory
		}
		if err := syncDir(filepath.Dir(currentPath)); err != nil {
			return err
		}
		if !keepLocks {
			for nodePath := range locked {
				digest := lockDigest(nodePath)
				_ = os.Remove(transaction.filesystem.lockPath(digest))
				_ = transaction.filesystem.updateLockParents(nodePath, digest, false)
			}
		}
		return transaction.removeData()
	})
	if err == nil && transaction.filesystem.config.EnableRepSharing {
		err = transaction.cacheReps(context.WithoutCancel(ctx), reps)
	}
	return committed, err
}

// transaction.c: write_final_rev. Append only metadata and publish the
// synced protorev before advancing current.
func (t *Transaction) finalize(dest string, suffix []byte, previous svn.Revnum) (err error) {
	// libsvn_fs_fs/transaction.c:3890-3895, util.c:631: inherit the previous revision (possibly packed).
	ref, _, _, err := t.filesystem.revisionPath(previous)
	if err != nil {
		return err
	}
	perms, err := os.Stat(ref)
	if err != nil {
		return err
	}
	name := t.protorevPath()
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	if err = t.prepareProto(f, info.Size()); err != nil {
		f.Close()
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
		return err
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

func (builder *commitBuilder) buildNode(ctx context.Context, node *txnNode) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	info := &commitNode{text: node.baseNode.Text, properties: node.baseNode.Properties}
	builder.nodes[node] = info
	var err error
	if node.kind == svn.NodeDir && node.childrenWritten {
		for _, name := range sortedTxnChildren(node.children) {
			if node.children[name].dirty {
				if buildNodeErr := builder.buildNode(ctx, node.children[name]); buildNodeErr != nil {
					return buildNodeErr
				}
			}
		}
		var directory bytes.Buffer
		values := make(svn.Props, len(node.children))
		for name, child := range node.children {
			childID := child.baseNode.ID
			if childInfo := builder.nodes[child]; childInfo != nil {
				childID = childInfo.id
			}
			values[name] = []byte(child.kind.String() + " " + childID.String())
		}
		if err := hashfile.Write(&directory, values); err != nil {
			return err
		}

		info.text, err = builder.container(ctx, node, p2lDirRepresentation, directory.Bytes())
		if err != nil {
			return err
		}
	} else if node.text != nil {
		rep := *node.text
		if !rep.Revision.IsValid() {
			rep.Revision = builder.revision
		}
		info.text = &rep
	}
	if node.propsModified {
		info.properties = nil
		if len(node.properties) != 0 {
			var properties bytes.Buffer
			if err := hashfile.Write(&properties, node.properties); err != nil {
				return err
			}
			kind := uint64(p2lFileProperties)
			if node.kind == svn.NodeDir {
				kind = p2lDirProperties
			}
			info.properties, err = builder.container(ctx, node, kind, properties.Bytes())
			if err != nil {
				return err
			}
		}
	}
	if builder.props != nil {
		for _, r := range []*Representation{info.text, info.properties} {
			if r != nil && r.SHA1 != "" && r.Revision == builder.revision {
				builder.reps = append(builder.reps, r)
			}
		}
	}
	item := int64(2)
	if builder.physical || node != builder.transaction.root.node {
		item = builder.nextNumber()
	}
	nodeID, copyID := node.baseNode.ID.Node, node.copyID()
	if strings.HasPrefix(copyID, "_") {
		copyID = builder.permanentIDPart(copyID, builder.startCopy)
	}
	if node.newNode {
		nodeID = builder.permanentIDPart(node.temporaryID, builder.startNode)
	}
	info.id = ID{Node: nodeID, Copy: copyID, Revision: builder.revision, Item: item}

	builder.addItem(item, p2lNodeRevision, builder.nodeRecord(node, info))
	return nil
}

func (builder *commitBuilder) nodeRecord(node *txnNode, info *commitNode) []byte {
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
		if builder.transaction.filesystem.format.Number >= 8 {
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

func (builder *commitBuilder) buildChanges(ctx context.Context) ([]byte, error) {
	paths := make([]string, 0, len(builder.transaction.changes))
	for nodePath := range builder.transaction.changes {
		paths = append(paths, nodePath)
	}
	sort.Strings(paths)
	var data bytes.Buffer
	for _, nodePath := range paths {
		change := builder.transaction.changes[nodePath]
		id := builder.transaction.legacyIDs[nodePath]
		if id == "" {
			id = "0.0.r0/2"
			if node, _, err := builder.transaction.root.lookup(ctx, nodePath); err == nil && node != nil {
				if info := builder.nodes[node]; info != nil {
					id = info.id.String()
				} else {
					id = node.baseNode.ID.String()
				}
			}
		}
		builder.transaction.writeChange(&data, id, change)
	}
	fmt.Fprintln(&data)
	return data.Bytes(), nil
}

func (builder *commitBuilder) revisionSuffix() ([]byte, error) {
	var data bytes.Buffer
	var entries []p2lEntry
	var start int64
	if builder.transaction != nil {
		start = builder.transaction.protoSize
		entries = append(entries, builder.transaction.entries...)
	}
	locations := make(map[int64]int64, len(entries)+len(builder.items))
	for i := range entries {
		entries[i].revision = builder.revision
		locations[entries[i].item] = entries[i].offset
	}
	for _, item := range builder.items {
		offset := start + int64(data.Len())
		data.Write(item.data)
		if !builder.physical {
			locations[item.number] = offset
			entries = append(entries, p2lEntry{offset: offset, size: int64(len(item.data)), kind: item.kind, checksum: fnv1a32x4(item.data), revision: builder.revision, item: item.number})
		}
	}
	if builder.physical {
		return data.Bytes(), nil
	}
	l2pOffset := start + int64(data.Len())
	config := defaultConfig(8)
	if builder.transaction != nil {
		config = builder.transaction.filesystem.config
	}
	l2p := encodeL2P(builder.revision, locations, config.L2PPageSize)
	p2l := encodeP2L(builder.revision, l2pOffset, entries, config.P2LPageSize)
	data.Write(l2p)
	p2lOffset := start + int64(data.Len())
	data.Write(p2l)
	l2pDigest, p2lDigest := md5.Sum(l2p), md5.Sum(p2l)
	footer := fmt.Sprintf("%d %x %d %x", l2pOffset, l2pDigest, p2lOffset, p2lDigest)
	if len(footer) > 255 {
		return nil, fmt.Errorf("%w: logical footer is too long", svn.ErrFSCorrupt)
	}
	data.WriteString(footer)
	data.WriteByte(byte(len(footer)))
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
	writeUnsigned(&index, uint64(revision))
	writeUnsigned(&index, uint64(pageSize))
	writeUnsigned(&index, 1)
	writeUnsigned(&index, uint64(pages))
	writeUnsigned(&index, uint64(pages))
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
		writeUnsigned(&index, uint64(page.Len()-start))
		writeUnsigned(&index, uint64(size))
	}
	index.Write(page.Bytes())
	return index.Bytes()
}

func encodeP2L(revision svn.Revnum, dataSize int64, entries []p2lEntry, pageSize int64) []byte {
	pages := (dataSize-1)/pageSize + 1
	entries = append(entries, p2lEntry{offset: dataSize, size: pages*pageSize - dataSize, revision: revision})
	var index, page bytes.Buffer
	index.WriteString("P2L-INDEX\n")
	writeUnsigned(&index, uint64(revision))
	writeUnsigned(&index, uint64(dataSize))
	writeUnsigned(&index, uint64(pageSize))
	writeUnsigned(&index, uint64(pages))
	start, end := 0, pageSize
	lastCompound, lastRevision := int64(0), int64(revision)
	for _, entry := range entries {
		// index.c:2043-2063: an item belongs to the page where it ends.
		for entry.offset+entry.size > end {
			writeUnsigned(&index, uint64(page.Len()-start))
			start = page.Len()
			end += pageSize
		}
		if page.Len() == start {
			writeUnsigned(&page, uint64(entry.offset))
			lastCompound, lastRevision = 0, int64(revision)
		}
		writeUnsigned(&page, uint64(entry.size))
		compound := entry.item*8 + int64(entry.kind)
		writeSigned(&page, compound-lastCompound)
		writeSigned(&page, int64(entry.revision)-lastRevision)
		writeUnsigned(&page, uint64(entry.checksum))
		lastCompound, lastRevision = compound, int64(entry.revision)
	}
	writeUnsigned(&index, uint64(page.Len()-start))
	index.Write(page.Bytes())
	return index.Bytes()
}

func writeUnsigned(writer *bytes.Buffer, value uint64) {
	for value >= 0x80 {
		writer.WriteByte(byte(value) | 0x80)
		value >>= 7
	}
	writer.WriteByte(byte(value))
}

func writeSigned(writer *bytes.Buffer, value int64) {
	encoded := uint64(value << 1)
	if value < 0 {
		encoded = uint64(-value<<1 - 1)
	}
	writeUnsigned(writer, encoded)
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
