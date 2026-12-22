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

// Commit commits changes under a single working copy target.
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
	// Closing handles must not turn a completed commit into a reported failure.
	defer func() { _ = database.Close() }()
	defer func() { _ = session.Close() }()

	// commit.c: acquire the WC write lock before harvesting any changes.
	anchor := commitLockAnchor(ctx, database, targets)
	lock, err := database.AcquireLock(ctx, anchor, -1)
	if errors.Is(err, svn.ErrWCLocked) {
		return nil, svn.Wrap(svn.ErrWCLocked, fmt.Sprintf("Working copy '%s' locked", anchor), err)
	}
	if err != nil {
		return nil, fmt.Errorf("acquire commit lock on %q: %w", anchor, err)
	}
	defer func() {
		if releaseErr := lock.Release(context.WithoutCancel(ctx)); resultErr == nil {
			resultErr = releaseErr
		}
	}()

	var externalCommit *ra.CommitInfo
	if options.IncludeExternals && options.Depth != svn.DepthEmpty && options.Depth != svn.DepthFiles {
		externals := commitExternals{
			client: client, targets: targets, options: options,
			repositoryUUID: database.RepositoryUUID(), anchorURL: session.URL(),
		}
		if collectErr := externals.collect(ctx, database); collectErr != nil {
			return nil, collectErr
		}
		targets = append(targets[:len(targets):len(targets)], externals.nested...)
		externalCommit = externals.committed
	}
	options.Notify = client.combineNotify(options.Notify)
	committed, err := database.CommitTargets(ctx, session, targets, options)
	if externalCommit != nil && errors.Is(err, svn.ErrClientNoVersionedParent) {
		return externalCommit, nil
	}
	if err != nil {
		// The CLI prints the working copy's diagnostic verbatim.
		return committed, fmt.Errorf("%w", err)
	}
	return committed, nil
}

func commitLockAnchor(ctx context.Context, database *wc.Database, targets []string) string {
	if len(targets) != 1 {
		return database.RootPath()
	}
	info, err := database.InfoIncludingConflicts(ctx, targets[0])
	if err != nil {
		return database.RootPath()
	}
	if info.Kind != svn.NodeDir || info.Schedule != wc.ScheduleNormal {
		return filepath.Dir(info.Path)
	}
	return info.Path
}

type commitExternals struct {
	client         *Client
	targets        []string
	options        wc.CommitOptions
	repositoryUUID string
	anchorURL      string

	nested    []string
	committed *ra.CommitInfo
}

func (e *commitExternals) collect(ctx context.Context, db *wc.Database) error {
	externals, err := db.Externals(ctx)
	if err != nil {
		return fmt.Errorf("list externals in %q: %w", db.RootPath(), err)
	}
	for _, external := range externals {
		if external.Kind != svn.NodeDir || external.Peg.Kind != svn.RevisionUnspecified || external.Operative.Kind != svn.RevisionUnspecified {
			continue
		}
		externalPath, pathErr := db.ExternalPath(external.LocalPath)
		if pathErr != nil {
			return fmt.Errorf("resolve external %q: %w", external.LocalPath, pathErr)
		}
		if visitErr := e.visit(ctx, externalPath); visitErr != nil {
			return visitErr
		}
	}
	return nil
}

func (e *commitExternals) selected(externalPath string) (bool, error) {
	for _, target := range e.targets {
		absolute, err := filepath.Abs(target)
		if err != nil {
			return false, fmt.Errorf("resolve commit target %q: %w", target, err)
		}
		rel, err := filepath.Rel(absolute, externalPath)
		if err != nil || !filepath.IsLocal(rel) || rel == "." {
			continue
		}
		if e.options.Depth != svn.DepthImmediates || filepath.Dir(rel) == "." {
			return true, nil
		}
	}
	return false, nil
}

func (e *commitExternals) visit(ctx context.Context, externalPath string) error {
	selected, err := e.selected(externalPath)
	if err != nil || !selected {
		return err
	}
	_, err = os.Stat(filepath.Join(externalPath, ".svn", "wc.db"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check external working copy: %w", err)
	}
	info, err := e.client.WorkingInfo(ctx, externalPath)
	if err != nil {
		return err
	}
	if info.RepositoryUUID != e.repositoryUUID || info.WorkingCopyRoot != externalPath {
		return nil
	}

	// Commit unpinned descendants under the same editor anchor in one revision.
	if e.options.Depth != svn.DepthImmediates && svnpath.URIIsAncestor(e.anchorURL, info.URL) {
		e.nested = append(e.nested, externalPath)
		child, openErr := wc.Open(ctx, externalPath, wc.Options{})
		if openErr != nil {
			return fmt.Errorf("open external %q: %w", externalPath, openErr)
		}
		defer func() { _ = child.Close() }()
		return e.collect(ctx, child)
	}
	return e.commitSeparate(ctx, externalPath)
}

func (e *commitExternals) commitSeparate(ctx context.Context, externalPath string) error {
	options := e.options
	options.IncludeExternals = false
	if options.Depth == svn.DepthImmediates {
		options.Depth = svn.DepthEmpty
	}
	committed, err := e.client.Commit(ctx, externalPath, options)
	if errors.Is(err, svn.ErrClientNoVersionedParent) {
		return nil
	}
	if err != nil {
		return err
	}
	if committed != nil {
		e.committed = committed
	}
	return nil
}
