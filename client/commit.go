package client

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
	"github.com/otuschhoff/go-svn/wc"
)

func (client *Client) Commit(ctx context.Context, targetPath string, options wc.CommitOptions) (*ra.CommitInfo, error) {
	return client.CommitTargets(ctx, []string{targetPath}, options)
}

// CommitTargets commits selected paths sharing a checkout URL as one revision.
func (client *Client) CommitTargets(ctx context.Context, targets []string, options wc.CommitOptions) (_ *ra.CommitInfo, resultErr error) {
	if len(targets) == 0 {
		return nil, svn.ErrIncorrectParams
	}
	database, session, err := client.openWorkingCopy(ctx, targets[0])
	if err != nil {
		return nil, err
	}
	defer database.Close()
	defer session.Close()
	// commit.c: acquire the WC write lock before harvesting any changes.
	anchor := database.RootPath()
	if len(targets) == 1 {
		info, err := database.InfoIncludingConflicts(ctx, targets[0])
		if err == nil {
			anchor = info.Path
			if info.Kind != svn.NodeDir || info.Schedule != wc.ScheduleNormal {
				anchor = filepath.Dir(anchor)
			}
		}
	}
	lock, err := database.AcquireLock(ctx, anchor, -1)
	if errors.Is(err, svn.ErrWCLocked) {
		return nil, svn.Wrap(svn.ErrWCLocked, fmt.Sprintf("Working copy '%s' locked", anchor), err)
	}
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := lock.Release(context.WithoutCancel(ctx)); err != nil && resultErr == nil {
			resultErr = err
		}
	}()
	var externalCommit *ra.CommitInfo
	if options.IncludeExternals && options.Depth != svn.DepthEmpty && options.Depth != svn.DepthFiles {
		var nested []string
		var collect func(*wc.Database) error
		collect = func(db *wc.Database) error {
			externals, err := db.Externals(ctx)
			if err != nil {
				return err
			}
			for _, external := range externals {
				if external.Kind != svn.NodeDir || external.Peg.Kind != svn.RevisionUnspecified || external.Operative.Kind != svn.RevisionUnspecified {
					continue
				}
				externalPath, err := db.ExternalPath(external.LocalPath)
				if err != nil {
					return err
				}
				selected := false
				for _, target := range targets {
					absolute, err := filepath.Abs(target)
					if err != nil {
						return err
					}
					rel, err := filepath.Rel(absolute, externalPath)
					if err == nil && filepath.IsLocal(rel) && rel != "." && (options.Depth != svn.DepthImmediates || filepath.Dir(rel) == ".") {
						selected = true
						break
					}
				}
				if !selected {
					continue
				}
				if _, statErr := os.Stat(filepath.Join(externalPath, ".svn", "wc.db")); errors.Is(statErr, os.ErrNotExist) {
					continue
				} else if statErr != nil {
					return fmt.Errorf("check external working copy: %w", statErr)
				}
				info, err := client.WorkingInfo(ctx, externalPath)
				if err != nil {
					return err
				}
				if info.RepositoryUUID != database.RepositoryUUID() || info.WorkingCopyRoot != externalPath {
					continue
				}

				// Commit unpinned descendants under the same editor anchor in one revision.
				if options.Depth != svn.DepthImmediates && svnpath.URIIsAncestor(session.URL(), info.URL) {
					nested = append(nested, externalPath)
					child, err := wc.Open(ctx, externalPath, wc.Options{})
					if err != nil {
						return err
					}
					err = collect(child)
					child.Close()
					if err != nil {
						return err
					}
					continue
				}
				externalOptions := options
				externalOptions.IncludeExternals = false
				if options.Depth == svn.DepthImmediates {
					externalOptions.Depth = svn.DepthEmpty
				}
				committed, err := client.Commit(ctx, externalPath, externalOptions)
				if errors.Is(err, svn.ErrClientNoVersionedParent) {
					continue
				}
				if err != nil {
					return err
				}
				if committed != nil {
					externalCommit = committed
				}
			}
			return nil
		}
		if err := collect(database); err != nil {
			return nil, err
		}
		targets = append(targets[:len(targets):len(targets)], nested...)
	}
	options.Notify = client.combineNotify(options.Notify)
	committed, err := database.CommitTargets(ctx, session, targets, options)
	if err != nil && externalCommit != nil && errors.Is(err, svn.ErrClientNoVersionedParent) {
		return externalCommit, nil
	}
	return committed, err
}
