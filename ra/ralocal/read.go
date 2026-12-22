package ralocal

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/svn"
)

// NodeMetadata returns entry and node properties without listing children,
// plus a revision at which the node is reachable by its current path. A copy
// of a directory may leave its children's created revisions unchanged.
func (session *Session) NodeMetadata(ctx context.Context, name string, revision svn.Revnum) (svn.Props, svn.Revnum, error) {
	full := session.join(name)
	root, rev, err := session.readRoot(ctx, full, revision)
	if err != nil {
		return nil, svn.InvalidRevnum, err
	}
	props, err := session.entryProps(ctx, root, full)
	if err != nil {
		return nil, svn.InvalidRevnum, err
	}
	// mod_dav_svn/util.c: dav_svn__get_safe_cr. FSFS's latest history
	// point is the later of the node change and the enclosing copy.
	created, err := root.NodeCreatedRevision(ctx, full)
	if err != nil {
		return nil, svn.InvalidRevnum, errctx.Wrap("read node creation revision", err)
	}
	if created < rev {
		_, copied, err := root.ClosestCopy(ctx, full)
		if err != nil {
			return props, rev, nil //nolint:nilerr // The node is reachable at the requested revision even if copy history is unavailable.
		}
		created = max(created, copied)
	}
	return props, created, nil
}

// FileChecksum returns the stored checksum of a readable file.
func (session *Session) FileChecksum(ctx context.Context, name string, revision svn.Revnum, kind svn.ChecksumKind) (*svn.Checksum, error) {
	full := session.join(name)
	root, rev, err := session.readRoot(ctx, full, revision)
	if err != nil {
		return nil, err
	}
	sum, err := root.FileChecksum(ctx, full, kind)
	if errors.Is(err, svn.ErrFSNotDirectory) {
		return nil, session.notDirectory(ctx, root, full, rev)
	}
	return sum, errctx.Wrap("read file checksum", err)
}

// FSFS tree.c: distinguish a file target from a non-directory ancestor.
func (session *Session) notDirectory(ctx context.Context, root fs.Root, full string, rev svn.Revnum) error {
	for i := range full {
		if full[i] != '/' || !session.lookupRead(ctx, full[:i]) {
			continue
		}
		parent := full[:i]
		kind, err := root.CheckPath(ctx, parent)
		if err != nil {
			break
		}
		if kind != svn.NodeFile {
			continue
		}
		uuid, err := session.UUID(ctx)
		if err != nil {
			return err
		}
		child := svn.NewError(svn.ErrFSNotDirectory, fmt.Sprintf("'/%s' is not a directory in filesystem '%s'", parent, uuid))
		return svn.Wrap(svn.ErrFSNotDirectory, fmt.Sprintf("Failure opening '/%s' in revision %d", parent, rev), child)
	}
	return &svn.Error{Code: svn.ErrFSNotDirectory, Message: "Can't get entries of non-directory"}
}

// serve.c: get_props. Committed info belongs to the authorized node, not
// the history-filtered revision property list.
func (session *Session) entryProps(ctx context.Context, root fs.Root, full string) (svn.Props, error) {
	props, err := root.NodeProps(ctx, full)
	if err != nil {
		return nil, errctx.Wrap("read entry properties", err)
	}
	created, err := root.NodeCreatedRevision(ctx, full)
	if err != nil {
		return nil, errctx.Wrap("read entry creation revision", err)
	}
	info, err := session.repository.RevisionProps(ctx, created)
	if err != nil {
		return nil, errctx.Wrap("read entry commit metadata", err)
	}
	uuid, err := session.UUID(ctx)
	if err != nil {
		return nil, err
	}
	props[svn.EntryUUID] = []byte(uuid)
	props[svn.EntryCommittedRev] = []byte(strconv.FormatInt(int64(created), 10))
	if date, ok := info["svn:date"]; ok {
		props[svn.EntryCommittedDate] = date
	}
	if author, ok := info["svn:author"]; ok {
		props[svn.EntryLastAuthor] = author
	}
	return props, nil
}
