package fsfs

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/svn"
)

var (
	_ fsapi.OptimalDirOrderRoot = (*Root)(nil)
	_ fsapi.CopiedFromRoot      = (*Root)(nil)
	_ fsapi.NodeComparatorRoot  = (*Root)(nil)
	_ fsapi.StoredFileInfoRoot  = (*Root)(nil)
)

// Logical item numbers matching SVN_FS_FS__ITEM_INDEX_* in libsvn_fs_fs/index.h.
const (
	logicalChangesItem  int64 = 1
	logicalRootNodeItem int64 = 2
)

// Root provides a read-only view of a committed FSFS revision.
type Root struct {
	filesystem *FS
	revision   svn.Revnum
	root       NodeRevision
}

// RevisionRoot opens the directory tree at revision.
func (filesystem *FS) RevisionRoot(ctx context.Context, revision svn.Revnum) (fsapi.Root, error) {
	return filesystem.revisionRoot(ctx, revision)
}

func (filesystem *FS) revisionRoot(ctx context.Context, revision svn.Revnum) (*Root, error) {
	if filesystem == nil {
		return nil, svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	youngest, err := filesystem.YoungestRevision(ctx)
	if err != nil {
		return nil, err
	}
	if revision < 0 || revision > youngest {
		return nil, svn.NewError(svn.ErrFSNoSuchRevision, fmt.Sprintf("No such revision %d", revision))
	}
	return filesystem.revisionRootChecked(ctx, revision)
}

func (filesystem *FS) revisionRootChecked(ctx context.Context, revision svn.Revnum) (*Root, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	file, err := filesystem.openRevision(ctx, revision)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.close() }()
	var offset int64
	if filesystem.format.Addressing == AddressingLogical {
		offset, err = file.itemOffset(ctx, revision, logicalRootNodeItem)
	} else {
		offset, _, err = file.physicalTrailer(ctx)
	}
	if err != nil {
		return nil, err
	}
	if offset < 0 || offset >= file.size {
		return nil, corruptIndex("invalid root node offset")
	}
	node, err := filesystem.readRootNodeAt(ctx, file, offset, revision)
	if err != nil {
		return nil, err
	}
	return &Root{filesystem: filesystem, revision: revision, root: node}, nil
}

func validRevisionRootNode(node NodeRevision, revision svn.Revnum) bool {
	return node.Kind == svn.NodeDir && node.ID.Revision == revision && node.CreatedPath == "/"
}

func (filesystem *FS) readRootNodeAt(ctx context.Context, file *revisionFile, offset int64, revision svn.Revnum) (NodeRevision, error) {
	if file.index == nil {
		data, err := file.recordData(ctx, offset)
		if err != nil {
			return NodeRevision{}, err
		}
		node, err := parseNodeRevision(data)
		if err != nil {
			return NodeRevision{}, err
		}
		if !validRevisionRootNode(node, revision) {
			return NodeRevision{}, corruptIndex("revision root is invalid")
		}
		return node, nil
	}
	// Cached NodeRevision sub-pointers (Text, Properties, Predecessor) are
	// read-only inside fsfs; exported NodeRevisionAt clones before returning.
	key := pageKey{file.index.generation, offset}
	if cached, ok := filesystem.nodes.get(key); ok && validRevisionRootNode(cached, revision) {
		return cached, nil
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
		if !validRevisionRootNode(parsed, revision) {
			return NodeRevision{}, 0, corruptIndex("revision root is invalid")
		}
		return parsed, nodeRevCacheBaseCost + len(data), nil
	})
	if err != nil {
		return NodeRevision{}, err
	}
	if !validRevisionRootNode(node, revision) {
		return NodeRevision{}, corruptIndex("revision root is invalid")
	}
	return node, nil
}

// OptimalDirOrder orders a slice of directory child names under nodePath for
// sequential backend reads (porting Apache Subversion 1.15.0
// libsvn_fs_fs/tree.c:fs_dir_optimal_order): logical-addressed repositories
// sort lexicographically (compare_dir_entries_format7), whereas physical-
// addressed repositories sort by descending revision and ascending file offset
// (compare_dir_entries_format6).
func (root *Root) OptimalDirOrder(ctx context.Context, nodePath string, names []string) error {
	if root == nil || root.filesystem == nil {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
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
	if root.filesystem.format.Addressing == AddressingLogical {
		slices.Sort(names)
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

func (root *Root) ancestorRoot(ctx context.Context, revision svn.Revnum) (*Root, error) {
	if revision == root.revision {
		return root, nil
	}
	if revision >= 0 && revision < root.revision {
		return root.filesystem.revisionRootChecked(ctx, revision)
	}
	return root.filesystem.revisionRoot(ctx, revision)
}

// Revision returns the revision number of this snapshot.
func (root *Root) Revision() svn.Revnum {
	if root == nil {
		return svn.InvalidRevnum
	}
	return root.revision
}

// CopiedFrom returns the direct copyfrom revision and path recorded on
// nodePath's node-revision (porting Apache Subversion 1.15.0
// libsvn_fs_fs/tree.c:fs_copied_from), or (svn.InvalidRevnum, "", nil) when
// nodePath's node-revision has no copyfrom header.
func (root *Root) CopiedFrom(ctx context.Context, nodePath string) (svn.Revnum, string, error) {
	if root == nil || root.filesystem == nil {
		return svn.InvalidRevnum, "", svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return svn.InvalidRevnum, "", err
	}
	node, err := root.nodeAt(ctx, nodePath)
	if err != nil {
		return svn.InvalidRevnum, "", err
	}
	if !node.CopyFromRev.IsValid() && node.CopyFromPath == "" {
		return svn.InvalidRevnum, "", nil
	}
	return validateCopySourcePair(nodePath, node.ID.Revision, node.CopyFromRev, node.CopyFromPath)
}

// CompareNode compares nodePath in root against otherPath in other within the
// same *FS instance without cloning cached NodeRevision pointers (porting
// libsvn_repos/reporter.c:update_entry + svn_fs_fs__noderev_same_rep_key).
func (root *Root) CompareNode(
	ctx context.Context,
	nodePath string,
	other fsapi.Root,
	otherPath string,
	checkRepKeys bool,
) (bool, bool, bool, error) {
	if root == nil || root.filesystem == nil {
		return false, false, false, svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return false, false, false, err
	}
	otherRoot, ok := other.(*Root)
	if !ok || otherRoot == nil || otherRoot.filesystem != root.filesystem {
		return false, false, false, nil
	}
	a, err := root.nodeAt(ctx, nodePath)
	if err != nil {
		return false, false, true, err
	}
	c, err := otherRoot.nodeAt(ctx, otherPath)
	if err != nil {
		return false, false, true, err
	}
	if a.ID == c.ID {
		return true, true, true, nil
	}
	related := a.ID.Node == c.ID.Node
	unchanged := false
	if related && checkRepKeys && a.Kind == svn.NodeFile && c.Kind == svn.NodeFile {
		unchanged = sameRepresentationKey(a.Properties, c.Properties) && sameRepresentationKey(a.Text, c.Text)
	}
	return related, unchanged, true, nil
}

// sameRepresentationKey ports fs_fs.c:svn_fs_fs__noderev_same_rep_key,
// distinguishing distinct writes that share representation storage via uniquifiers.
func sameRepresentationKey(x, y *Representation) bool {
	return x == y || x != nil && y != nil && x.Revision == y.Revision &&
		x.Item == y.Item && x.Uniquifier == y.Uniquifier
}

// StoredFileInfo resolves a file's stored MD5, SHA-1, and expanded size from a
// single nodeAt lookup without cloning NodeRevision pointers or streaming data.
func (root *Root) StoredFileInfo(ctx context.Context, nodePath string) (*svn.Checksum, *svn.Checksum, int64, bool, error) {
	if root == nil || root.filesystem == nil {
		return nil, nil, 0, false, svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, nil, 0, false, err
	}
	node, err := root.nodeAt(ctx, nodePath)
	if err != nil {
		return nil, nil, 0, false, err
	}
	if node.Kind != svn.NodeFile {
		return nil, nil, 0, false, svn.NewError(svn.ErrFSNotFile, nodePath+" is not a file")
	}
	if node.Text == nil {
		md5Empty := svn.Sum(svn.ChecksumMD5, nil)
		sha1Empty := svn.Sum(svn.ChecksumSHA1, nil)
		return &md5Empty, &sha1Empty, 0, true, nil
	}
	if !hasKnownDigest(node.Text.MD5) || !hasKnownDigest(node.Text.SHA1) {
		return nil, nil, -1, false, nil
	}
	expandedSize, err := resolveRepExpandedSize(node.Text)
	if err != nil {
		return nil, nil, 0, false, err
	}
	md5Sum, err := svn.ParseChecksumHex(svn.ChecksumMD5, node.Text.MD5)
	if err != nil {
		return nil, nil, 0, false, err
	}
	sha1Sum, err := svn.ParseChecksumHex(svn.ChecksumSHA1, node.Text.SHA1)
	if err != nil {
		return nil, nil, 0, false, err
	}
	return &md5Sum, &sha1Sum, expandedSize, true, nil
}
