package fsfs

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"errors"
	"fmt"
	"hash"
	"hash/fnv"
	"io"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"

	"github.com/otuschhoff/go-svn/delta"
	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/svn"
)

// TxnRoot provides a mutable view of the tree in an open FSFS transaction.
type TxnRoot struct {
	transaction *Transaction
	node        *txnNode
	deletions   map[string]fsapi.PathChange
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

func newTxnNode(root *Root, nodePath string, node NodeRevision) *txnNode {
	return &txnNode{base: root, baseNode: node, basePath: nodePath, kind: node.Kind, createdPath: nodePath, copyFromRev: svn.InvalidRevnum}
}

// CheckPath returns the node kind, or svn.NodeNone if the path is absent.
func (root *TxnRoot) CheckPath(ctx context.Context, nodePath string) (svn.NodeKind, error) {
	root.transaction.mu.Lock()
	defer root.transaction.mu.Unlock()
	node, _, err := root.lookup(ctx, nodePath)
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
	root.transaction.mu.Lock()
	defer root.transaction.mu.Unlock()
	node, _, err := root.require(ctx, nodePath)
	if err != nil || node.dirty {
		return svn.InvalidRevnum, err
	}
	return node.baseNode.ID.Revision, nil
}

// BaseNodeUnchanged compares full node-revision IDs, not just the common
// ancestor's node ID (libsvn_fs_fs/tree.c:1385-1467, mod_dav_svn/repos.c:1997-2048).
func (root *TxnRoot) BaseNodeUnchanged(ctx context.Context, p string, rev svn.Revnum) (bool, error) {
	t := root.transaction
	id := func(r svn.Revnum) (ID, error) {
		base, e := t.filesystem.revisionRoot(ctx, r)
		if e != nil {
			return ID{}, e
		}
		n, e := base.NodeRevisionAt(ctx, p)
		return n.ID, e
	}
	a, e := id(t.BaseRevision())
	if e != nil {
		return false, e
	}
	b, e := id(rev)
	return a == b, e
}

// NodeProps returns a copy of the current node properties.
func (root *TxnRoot) NodeProps(ctx context.Context, nodePath string) (svn.Props, error) {
	root.transaction.mu.Lock()
	defer root.transaction.mu.Unlock()
	node, _, err := root.require(ctx, nodePath)
	if err != nil {
		return nil, err
	}
	if err := node.loadProperties(ctx); err != nil {
		return nil, err
	}
	return node.properties.Clone(), nil
}

// DirEntries lists immediate children in name order.
func (root *TxnRoot) DirEntries(ctx context.Context, nodePath string) ([]fsapi.DirEntry, error) {
	root.transaction.mu.Lock()
	defer root.transaction.mu.Unlock()
	node, _, err := root.require(ctx, nodePath)
	if err != nil {
		return nil, err
	}
	if node.kind != svn.NodeDir {
		return nil, fmt.Errorf("%w: %s", svn.ErrFSNotDirectory, nodePath)
	}
	if err := node.loadChildren(ctx); err != nil {
		return nil, err
	}
	entries := make([]fsapi.DirEntry, 0, len(node.children))
	for name, child := range node.children {
		entries = append(entries, fsapi.DirEntry{Name: name, Kind: child.kind})
	}
	sort.Slice(entries, func(left, right int) bool { return entries[left].Name < entries[right].Name })
	return entries, nil
}

// FileContents writes the current full text of a file to writer.
func (root *TxnRoot) FileContents(ctx context.Context, nodePath string, writer io.Writer) error {
	root.transaction.mu.Lock()
	defer root.transaction.mu.Unlock()
	node, _, err := root.require(ctx, nodePath)
	if err != nil {
		return err
	}
	if node.kind != svn.NodeFile {
		return fmt.Errorf("%w: %s", svn.ErrFSNotFile, nodePath)
	}
	return root.transaction.fileContents(ctx, node, writer)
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
		return nil, nil, fmt.Errorf("%w: %s", svn.ErrFSNotDirectory, parentPath)
	}
	if err := parent.loadChildren(ctx); err != nil {
		return nil, nil, err
	}
	if parent.children[name] != nil {
		return nil, nil, svn.NewError(svn.ErrFSAlreadyExists, fmt.Sprintf("File already exists: filesystem '%s', transaction '%s', path '%s'", root.transaction.filesystem.currentUUID(), root.transaction.name, cleaned))
	}
	return parent, ancestors, nil
}

func (root *TxnRoot) makeNode(ctx context.Context, nodePath string, kind svn.NodeKind) error {
	return root.transaction.withLock(ctx, func() error {
		cleaned, parentPath, name, err := splitTxnPath(nodePath)
		if err != nil {
			return err
		}
		parent, ancestors, err := root.addParent(ctx, cleaned, parentPath, name)
		if err != nil {
			return err
		}
		temporaryID := "_" + strconv.FormatInt(root.transaction.nextNode, 36)
		root.transaction.nextNode++
		child := &txnNode{kind: kind, createdPath: cleaned, basePath: cleaned, newNode: true, propsReady: true, properties: make(svn.Props), copyFromRev: svn.InvalidRevnum, temporaryID: temporaryID}
		if kind == svn.NodeDir {
			child.childrenReady = true
			child.children = make(map[string]*txnNode)
		}
		parent.children[name] = child
		return root.persist(ctx, append(ancestors, parent), child, fsapi.ChangeAdd, kind == svn.NodeFile || root.transaction.filesystem.format.Number >= 4, false)
	})
}

// Delete removes a node and its descendants from the transaction.
func (root *TxnRoot) Delete(ctx context.Context, nodePath string) error {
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
			return fmt.Errorf("%w: %s", svn.ErrFSNotDirectory, parentPath)
		}
		if err := parent.loadChildren(ctx); err != nil {
			return err
		}
		child := parent.children[name]
		if child == nil {
			return fmt.Errorf("%w: %s", svn.ErrFSNotFound, cleaned)
		}
		delete(parent.children, name)
		return root.persist(ctx, append(ancestors, parent), child, fsapi.ChangeDelete, false, false)
	})
}

// Copy adds a copy of a committed node, preserving its history.
func (root *TxnRoot) Copy(ctx context.Context, sourceRevision svn.Revnum, sourcePath, destinationPath string) error {
	return root.transaction.withLock(ctx, func() error {
		cleaned, parentPath, name, err := splitTxnPath(destinationPath)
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
		sourceNode, err := sourceRoot.nodeAt(ctx, sourcePath)
		if err != nil {
			return err
		}
		// libsvn_fs_fs/tree.c: copy_helper uses the requested path, not
		// the last changed path of a descendant shared with an older tree.
		sourcePath = path.Join("/", sourcePath)
		copyNode := newTxnNode(sourceRoot, sourcePath, sourceNode)
		copyNode.createdPath = cleaned
		copyNode.copyFromPath = sourcePath
		copyNode.copyFromRev = sourceRevision
		copyNode.baseNode.CopyRootRev, copyNode.baseNode.CopyRootPath = svn.InvalidRevnum, cleaned
		parent.children[name] = copyNode
		return root.persist(ctx, append(ancestors, parent), copyNode, fsapi.ChangeAdd, false, false)
	})
}

// ChangeNodeProp sets a node property or deletes it when value is nil.
func (root *TxnRoot) ChangeNodeProp(ctx context.Context, nodePath, name string, value []byte) error {
	if name == "" {
		return fmt.Errorf("%w: empty node property name", svn.ErrIncorrectParams)
	}
	return root.transaction.withLock(ctx, func() error {
		node, ancestors, err := root.require(ctx, nodePath)
		if err != nil {
			return err
		}
		if err := node.loadProperties(ctx); err != nil {
			return err
		}
		if value == nil {
			delete(node.properties, name)
		} else {
			node.properties[name] = append([]byte(nil), value...)
		}
		node.propsModified = true
		return root.persist(ctx, ancestors, node, fsapi.ChangeModify, false, true)
	})
}

// ApplyText replaces the file contents with the full text from reader.
func (root *TxnRoot) ApplyText(ctx context.Context, nodePath string, reader io.Reader) error {
	t := root.transaction
	return root.transaction.withLock(ctx, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		node, ancestors, err := root.require(ctx, nodePath)
		if err != nil {
			return err
		}
		if node.kind != svn.NodeFile {
			return fmt.Errorf("%w: %s", svn.ErrFSNotFile, nodePath)
		}
		if err = t.appendText(ctx, node, reader); err != nil {
			return err
		}
		return root.persist(ctx, ancestors, node, fsapi.ChangeModify, true, false)
	})
}

// ApplyTextDelta checks the optional base checksum and stages windows in the transaction directory.
// The handler owns the base descriptor until completion or a window error.
func (root *TxnRoot) ApplyTextDelta(ctx context.Context, nodePath string, checksum *svn.Checksum) (_ delta.WindowHandler, err error) {
	t := root.transaction
	t.mu.Lock()
	defer t.mu.Unlock()
	node, _, err := root.require(ctx, nodePath)
	if err != nil {
		return nil, err
	}
	if node.kind != svn.NodeFile {
		return nil, fmt.Errorf("%w: %s", svn.ErrFSNotFile, nodePath)
	}
	h := &txnWindowHandler{root: root, ctx: ctx, path: nodePath, target: t.path("delta-" + randomUUID())}
	base, err := os.CreateTemp(t.directory(), "source-")
	if err != nil {
		return nil, fmt.Errorf("create delta source: %w", err)
	}
	h.base = base
	ready := false
	defer func() {
		if !ready {
			err = h.removeFiles(err)
		}
	}()
	var out io.Writer = base
	var digest hash.Hash
	if checksum != nil {
		switch checksum.Kind {
		case svn.ChecksumMD5:
			digest = md5.New()
		case svn.ChecksumSHA1:
			digest = sha1.New()
		case svn.ChecksumFNV1a32:
			digest = fnv.New32a()
		default:
			return nil, svn.ErrChecksumMismatch
		}
		out = io.MultiWriter(base, digest)
	}
	counted := &countingWriter{writer: out}
	err = t.fileContents(ctx, node, counted)
	if err != nil {
		return nil, err
	}
	h.size = counted.count
	if checksum != nil && !bytes.Equal(digest.Sum(nil), checksum.Digest) {
		return nil, fmt.Errorf("%w: base checksum", svn.ErrChecksumMismatch)
	}
	if err = os.WriteFile(h.target, nil, 0o600); err != nil {
		return nil, fmt.Errorf("create delta target: %w", err)
	}
	if t.deltaBases == nil {
		t.deltaBases = make(map[*os.File]struct{})
	}
	t.deltaBases[base] = struct{}{}
	ready = true
	return h, nil
}

type txnWindowHandler struct {
	root         *TxnRoot
	ctx          context.Context
	base         *os.File
	target, path string
	size         int64
	closed       bool
}

func (h *txnWindowHandler) cleanup(err error) error {
	t := h.root.transaction
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.deltaBases, h.base)
	return h.removeFiles(err)
}

func (h *txnWindowHandler) removeFiles(err error) error {
	h.closed = true
	closeErr := h.base.Close()
	if closeErr != nil {
		closeErr = fmt.Errorf("close delta source: %w", closeErr)
	}
	baseErr := removeIfExists(h.base.Name())
	targetErr := removeIfExists(h.target)
	if closeErr != nil || baseErr != nil || targetErr != nil {
		return errors.Join(err, closeErr, baseErr, targetErr)
	}
	return err
}

var (
	errDeltaClosed        = errors.New("text delta is closed")
	errDeltaAlreadyClosed = errors.New("text delta is already closed")
)

func (h *txnWindowHandler) Window(w *delta.Window) (err error) {
	if w == nil {
		return h.Close()
	}
	if h.closed {
		return errDeltaClosed
	}
	defer func() {
		if err != nil {
			err = h.cleanup(err)
		}
	}()
	if err = h.ctx.Err(); err != nil {
		return err
	}
	if w.SourceLength < 0 || w.SourceLength > delta.MaxWindowSize || w.TargetLength > delta.MaxWindowSize || w.SourceOffset < 0 || w.SourceOffset > h.size-int64(w.SourceLength) {
		return fmt.Errorf("%w: source view", svn.ErrSvndiffInvalidOps)
	}
	source := make([]byte, w.SourceLength)
	if len(source) > 0 {
		if _, err = h.base.ReadAt(source, w.SourceOffset); err != nil {
			return fmt.Errorf("read delta source at offset %d: %w", w.SourceOffset, err)
		}
	}
	data, err := delta.ApplyWindow(source, *w)
	if err != nil {
		return err
	}
	return appendFile(h.target, data)
}

func (h *txnWindowHandler) Close() (err error) {
	if h.closed {
		return errDeltaAlreadyClosed
	}
	defer func() { err = h.cleanup(err) }()
	f, err := os.Open(h.target)
	if err != nil {
		return fmt.Errorf("open delta target: %w", err)
	}
	defer f.Close()
	return h.root.ApplyText(h.ctx, h.path, f)
}

func (root *TxnRoot) lookup(ctx context.Context, nodePath string) (*txnNode, []*txnNode, error) {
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
	ancestors := make([]*txnNode, 0)
	for _, name := range strings.Split(strings.TrimPrefix(cleaned, "/"), "/") {
		if current.kind != svn.NodeDir {
			return nil, nil, fmt.Errorf("%w: %s", svn.ErrFSNotDirectory, current.createdPath)
		}
		if err := current.loadChildren(ctx); err != nil {
			return nil, nil, err
		}
		ancestors = append(ancestors, current)
		current = current.children[name]
		if current == nil {
			return nil, ancestors, nil
		}
		if err := current.loadBaseNode(); err != nil {
			return nil, nil, err
		}
	}
	return current, ancestors, nil
}

func (node *txnNode) loadBaseNode() error {
	if !node.lazy {
		return nil
	}
	child, err := node.base.filesystem.readNode(node.baseNode.ID)
	if err != nil {
		return err
	}
	if child.Kind != node.kind {
		return svn.ErrFSCorrupt
	}
	node.baseNode, node.lazy = child, false
	return nil
}

func (root *TxnRoot) require(ctx context.Context, nodePath string) (*txnNode, []*txnNode, error) {
	node, ancestors, err := root.lookup(ctx, nodePath)
	if err == nil && node == nil {
		err = fmt.Errorf("%w: %s", svn.ErrFSNotFound, nodePath)
	}
	return node, ancestors, err
}

func (node *txnNode) loadChildren(ctx context.Context) error {
	if node.childrenReady {
		return nil
	}
	if node.kind != svn.NodeDir {
		return fmt.Errorf("%w: %s", svn.ErrFSNotDirectory, node.createdPath)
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
		root, err := t.filesystem.revisionRoot(ctx, base.CopyRootRev)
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
		child.mutableCopy = "_" + strconv.FormatInt(t.nextCopy, 36)
		t.nextCopy++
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
		fmt.Fprintf(record, "copyfrom: %d %s\n", node.copyFromRev, node.copyFromPath)
		return // An explicit copy is its own implicit copyroot.
	}
	rootRev, rootPath := node.baseNode.CopyRootRev, node.baseNode.CopyRootPath
	if !rootRev.IsValid() {
		rootRev = rev
	}
	if rootRev != rev || rootPath != node.createdPath {
		fmt.Fprintf(record, "copyroot: %d %s\n", rootRev, rootPath)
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

func (root *TxnRoot) recordChange(nodePath string, kind fsapi.ChangeKind, nodeKind svn.NodeKind, text, properties bool, copyPath string, copyRevision svn.Revnum) {
	change := fsapi.PathChange{Path: nodePath, Kind: kind, NodeKind: nodeKind, TextModified: text, PropsModified: properties, CopyFromPath: copyPath, CopyFromRev: copyRevision}
	changes := root.transaction.changes
	root.pruneDeletedDescendants(change)
	if previous, found := changes[nodePath]; found {
		switch kind {
		case fsapi.ChangeModify:
			change = previous
			change.TextModified = previous.TextModified || text
			change.PropsModified = previous.PropsModified || properties
		case fsapi.ChangeDelete:
			if previous.Kind == fsapi.ChangeAdd {
				delete(changes, nodePath)
				return
			}
			if previous.Kind == fsapi.ChangeReplace {
				change = root.deletions[nodePath]
				delete(root.deletions, nodePath)
			}
		case fsapi.ChangeAdd:
			if root.deletions == nil {
				root.deletions = make(map[string]fsapi.PathChange)
			}
			root.deletions[nodePath] = previous
			change.Kind = fsapi.ChangeReplace
		case fsapi.ChangeReplace, fsapi.ChangeReset:
			// These records supersede the prior change without folding.
		}
	}
	changes[nodePath] = change
}

func (root *TxnRoot) pruneDeletedDescendants(change fsapi.PathChange) {
	if change.Kind != fsapi.ChangeDelete || change.NodeKind == svn.NodeFile {
		return
	}
	prefix := change.Path + "/"
	for p := range root.transaction.changes {
		if strings.HasPrefix(p, prefix) {
			delete(root.transaction.changes, p)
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
		return "", "", "", fmt.Errorf("%w: cannot replace transaction root", svn.ErrIncorrectParams)
	}
	return cleaned, path.Dir(cleaned), path.Base(cleaned), nil
}
