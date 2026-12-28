package fsfs

import (
	"context"
	"fmt"

	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/svn"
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
	data, err := file.recordData(ctx, offset)
	if err != nil {
		return nil, err
	}
	node, err := parseNodeRevision(data)
	if err != nil {
		return nil, err
	}
	if node.Kind != svn.NodeDir || node.ID.Revision != revision {
		return nil, corruptIndex("revision root is invalid")
	}
	return &Root{filesystem: filesystem, revision: revision, root: node}, nil
}

// Revision returns the revision number of this snapshot.
func (root *Root) Revision() svn.Revnum {
	if root == nil {
		return svn.InvalidRevnum
	}
	return root.revision
}
