package fsfs

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/svn"
)

var _ fsapi.OptimalDirOrderRoot = (*Root)(nil)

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
		if node.Kind != svn.NodeDir || node.ID.Revision != revision {
			return NodeRevision{}, corruptIndex("revision root is invalid")
		}
		return node, nil
	}
	// Cached NodeRevision sub-pointers (Text, Properties, Predecessor) are
	// read-only inside fsfs; exported NodeRevisionAt clones before returning.
	key := pageKey{file.index.generation, offset}
	if cached, ok := filesystem.nodes.get(key); ok && cached.Kind == svn.NodeDir && cached.ID.Revision == revision {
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
		if parsed.Kind != svn.NodeDir || parsed.ID.Revision != revision {
			return NodeRevision{}, 0, corruptIndex("revision root is invalid")
		}
		return parsed, nodeRevCacheBaseCost + len(data), nil
	})
	if err != nil {
		return NodeRevision{}, err
	}
	if node.Kind != svn.NodeDir || node.ID.Revision != revision {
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
