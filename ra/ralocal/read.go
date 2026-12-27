package ralocal

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	minEntryPropCount = 4
	decimalBase       = 10
)

// UpdateNodeMeta holds the minimal metadata needed to emit a DAV update report
// entry without reading node or revision properties.
type UpdateNodeMeta struct {
	CreatedRev svn.Revnum
	SHA1       *svn.Checksum
}

// UpdateMetaReader caches a single revision fs.Root across all entries of a
// DAV update REPORT so each file avoids reopening RevisionRoot and reading
// unused node/revision properties.
type UpdateMetaReader struct {
	session *Session
	root    fs.Root
	rev     svn.Revnum
}

// OpenUpdateMetaReader opens a cached revision root for repeated
// NodeUpdateInfo lookups within one REPORT.
func (session *Session) OpenUpdateMetaReader(ctx context.Context, revision svn.Revnum) (*UpdateMetaReader, error) {
	if err := session.validSession(ctx); err != nil {
		return nil, err
	}
	root, rev, err := session.repository.Root(ctx, revision)
	if err != nil {
		return nil, err
	}
	return &UpdateMetaReader{session: session, root: root, rev: rev}, nil
}

// NodeUpdateInfo returns the safe created revision (mod_dav_svn's
// dav_svn__get_safe_cr) and optional SHA-1 checksum for name.
func (r *UpdateMetaReader) NodeUpdateInfo(ctx context.Context, name string, wantSHA1 bool) (UpdateNodeMeta, error) {
	if r == nil || r.root == nil {
		return UpdateNodeMeta{}, svn.ErrIncorrectParams
	}
	if err := r.session.validSession(ctx); err != nil {
		return UpdateNodeMeta{}, err
	}
	full, err := r.session.joinPath(name)
	if err != nil {
		return UpdateNodeMeta{}, err
	}
	if !r.session.lookupRead(ctx, full) {
		return UpdateNodeMeta{}, svn.ErrRANotAuthorized
	}
	created, err := r.root.NodeCreatedRevision(ctx, full)
	if err != nil {
		return UpdateNodeMeta{}, err
	}
	if created < r.rev {
		_, copied, copyErr := r.root.ClosestCopy(ctx, full)
		if copyErr != nil {
			copied = r.rev
		}
		created = max(created, copied)
	}
	var sum *svn.Checksum
	if wantSHA1 {
		sum, err = r.root.FileChecksum(ctx, full, svn.ChecksumSHA1)
		if errors.Is(err, svn.ErrFSNotDirectory) {
			return UpdateNodeMeta{}, r.session.notDirectory(ctx, r.root, full, r.rev)
		}
		if err != nil {
			return UpdateNodeMeta{}, err
		}
	}
	return UpdateNodeMeta{CreatedRev: created, SHA1: sum}, nil
}

// NodeMetadata returns entry and node properties without listing children,
// plus a revision at which the node is reachable by its current path. A copy
// of a directory may leave its children's created revisions unchanged.
func (session *Session) NodeMetadata(ctx context.Context, name string, revision svn.Revnum) (svn.Props, svn.Revnum, error) {
	if err := session.validSession(ctx); err != nil {
		return nil, svn.InvalidRevnum, err
	}
	full, err := session.joinPath(name)
	if err != nil {
		return nil, svn.InvalidRevnum, err
	}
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
		return nil, svn.InvalidRevnum, err
	}
	if created < rev {
		_, copied, err := root.ClosestCopy(ctx, full)
		if err != nil {
			// Without copy history, only the requested revision is known to be reachable.
			copied = rev
		}
		created = max(created, copied)
	}
	return props, created, nil
}

// FileChecksum returns the stored checksum of a readable file.
func (session *Session) FileChecksum(ctx context.Context, name string, revision svn.Revnum, kind svn.ChecksumKind) (*svn.Checksum, error) {
	if err := session.validSession(ctx); err != nil {
		return nil, err
	}
	full, err := session.joinPath(name)
	if err != nil {
		return nil, err
	}
	root, rev, err := session.readRoot(ctx, full, revision)
	if err != nil {
		return nil, err
	}
	sum, err := root.FileChecksum(ctx, full, kind)
	if errors.Is(err, svn.ErrFSNotDirectory) {
		return nil, session.notDirectory(ctx, root, full, rev)
	}
	return sum, err
}

// FSFS tree.c: distinguish a file target from a non-directory ancestor.
func (session *Session) notDirectory(ctx context.Context, root fs.Root, full string, rev svn.Revnum) error {
	for i := range full {
		if err := ctx.Err(); err != nil {
			return err
		}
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
	return svn.NewError(svn.ErrFSNotDirectory, "Can't get entries of non-directory")
}

// serve.c: get_props. Committed info belongs to the authorized node, not
// the history-filtered revision property list.
func (session *Session) entryProps(ctx context.Context, root fs.Root, full string) (svn.Props, error) {
	entryProps, err := root.NodeProps(ctx, full)
	if err != nil {
		return nil, err
	}
	created, err := root.NodeCreatedRevision(ctx, full)
	if err != nil {
		return nil, err
	}
	info, err := session.cachedEntryRevProps(ctx, created)
	if err != nil {
		return nil, err
	}
	uuid, err := session.UUID(ctx)
	if err != nil {
		return nil, err
	}
	if entryProps == nil {
		entryProps = make(svn.Props, minEntryPropCount)
	}
	entryProps[svn.EntryUUID] = []byte(uuid)
	entryProps[svn.EntryCommittedRev] = strconv.AppendInt(nil, int64(created), decimalBase)
	if date, ok := info[props.Date]; ok {
		entryProps[svn.EntryCommittedDate] = date
	}
	if author, ok := info[props.Author]; ok {
		entryProps[svn.EntryLastAuthor] = author
	}
	return entryProps, nil
}

// cachedEntryRevProps avoids re-opening db/revprops/0/<rev> on every file during
// client-owned file:// tree walks (e.g. export, checkout) while keeping shared
// server sessions uncached so external revprop edits are immediately visible.
func (session *Session) cachedEntryRevProps(ctx context.Context, revision svn.Revnum) (svn.Props, error) {
	cache := session.entryRevProps
	if cache == nil {
		return session.repository.RevisionProps(ctx, revision)
	}
	return cache.DoContext(ctx, revision, maxEntryRevPropCache, func() (svn.Props, int, error) {
		loaded, err := session.repository.RevisionProps(ctx, revision)
		if err != nil {
			return nil, 0, err
		}
		return loaded, 1, nil
	})
}
