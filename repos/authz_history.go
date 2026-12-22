package repos

import (
	"context"

	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/svn"
)

// WithHistoryAuthz returns a session-local view restricting revision properties,
// log and location traversal only. It does not restrict direct filesystem reads.
func (repository Repository) WithHistoryAuthz(read func(context.Context, string) (bool, error)) *Repository {
	repository.readHistory = read
	return &repository
}

func (repository *Repository) readable(ctx context.Context, name string) (bool, error) {
	if repository.readHistory == nil {
		return true, nil
	}
	return repository.readHistory(ctx, "/"+clean(name))
}

// Ported from subversion/libsvn_repos/rev_hunt.c (1.15.0): check_readability.
func (repository *Repository) requireReadable(ctx context.Context, name string) error {
	ok, err := repository.readable(ctx, name)
	if err != nil {
		return err
	}
	if !ok {
		return svn.ErrAuthzUnreadable
	}
	return nil
}

type revisionAccess int

const (
	fullAccess revisionAccess = iota
	partialAccess
	noAccess
)

// Ported from subversion/libsvn_repos/log.c (1.15.0): svn_repos_check_revision_access.
func (repository *Repository) revisionAccess(ctx context.Context, rev svn.Revnum) (revisionAccess, error) {
	if repository.readHistory == nil {
		return fullAccess, nil
	}
	_, changes, err := repository.revisionChanges(ctx, rev)
	if err != nil {
		return noAccess, err
	}
	return repository.detectChanged(ctx, changes)
}

// Ported from subversion/libsvn_repos/log.c (1.15.0): detect_changed.
// Filter the private changed-path map before sending it to any receiver.
func (repository *Repository) detectChanged(ctx context.Context, changes map[string]fs.PathChange) (revisionAccess, error) {
	if repository.readHistory == nil || len(changes) == 0 {
		return fullAccess, nil
	}
	access := fullAccess
	for key, change := range changes {
		ok, err := repository.readable(ctx, change.Path)
		if err != nil {
			return noAccess, err
		}
		if !ok {
			delete(changes, key)
			access = partialAccess
			continue
		}
		if change.CopyFromPath == "" || !change.CopyFromRev.IsValid() {
			continue
		}
		ok, err = repository.readable(ctx, change.CopyFromPath)
		if err != nil {
			return noAccess, err
		}
		if !ok {
			change.CopyFromPath, change.CopyFromRev = "", svn.InvalidRevnum
			changes[key] = change
			access = partialAccess
		}
	}
	if len(changes) == 0 {
		return noAccess, nil
	}
	return access, nil
}

// Ported from subversion/libsvn_repos/fs-wrap.c (1.15.0): svn_repos_fs_revision_proplist, svn_repos_fs_revision_prop.
// Ported from subversion/libsvn_repos/log.c (1.15.0): fill_log_entry.
func (repository *Repository) visibleProps(ctx context.Context, rev svn.Revnum, access revisionAccess) (svn.Props, error) {
	if access == noAccess {
		return svn.Props{}, nil
	}
	props, err := repository.fs.RevisionProps(ctx, rev)
	if err != nil || access == fullAccess {
		return props, errctx.Wrap("read visible revision properties", err)
	}
	return filterProps(props, []string{"svn:author", "svn:date"}), nil
}
