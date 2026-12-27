package client

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
	"github.com/otuschhoff/go-svn/wc"
)

// Commit commits the local changes at targetPath.
func (client *Client) Commit(ctx context.Context, targetPath string, options wc.CommitOptions) (*ra.CommitInfo, error) {
	return client.CommitTargets(ctx, []string{targetPath}, options)
}

// CommitTargets commits selected paths sharing a checkout URL as one revision.
func (client *Client) CommitTargets(ctx context.Context, targets []string, options wc.CommitOptions) (_ *ra.CommitInfo, resultErr error) {
	if len(targets) == 0 {
		return nil, svn.ErrIncorrectParams
	}
	database, err := wc.Open(ctx, targets[0], wc.Options{Callbacks: client.Callbacks, Writable: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = database.Close() }()
	var session ra.Session
	connect := func(ctx context.Context) (ra.Session, error) {
		if session != nil {
			return session, nil
		}
		opened, openErr := client.openRootSession(ctx, database, targets[0])
		if openErr != nil {
			return nil, openErr
		}
		session = opened
		return session, nil
	}
	defer func() {
		if session != nil {
			_ = session.Close()
		}
	}()
	// commit.c: acquire the WC write lock before harvesting any changes.
	anchor := commitAnchor(ctx, database, targets)
	lock, err := database.AcquireLock(ctx, anchor, -1)
	if err != nil {
		return nil, err
	}
	defer func() {
		if releaseErr := lock.Release(context.WithoutCancel(ctx)); releaseErr != nil && resultErr == nil {
			resultErr = releaseErr
		}
	}()
	return client.commitTargetsLocked(ctx, database, connect, targets, options)
}

func (client *Client) commitTargetsLocked(ctx context.Context, database *wc.Database, connect func(context.Context) (ra.Session, error), targets []string, options wc.CommitOptions) (_ *ra.CommitInfo, resultErr error) {
	targetLocks, err := database.LockCommitTargets(ctx, targets)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := targetLocks.Close(context.WithoutCancel(ctx)); closeErr != nil && resultErr == nil {
			resultErr = closeErr
		}
	}()
	options.TargetLocks = targetLocks
	var externalCommit *ra.CommitInfo
	if options.IncludeExternals && options.Depth != svn.DepthEmpty && options.Depth != svn.DepthFiles {
		externals, collectErr := client.commitExternals(ctx, database, connect, targets, options)
		if collectErr != nil {
			return nil, collectErr
		}
		externalCommit = externals.last
		targets = append(slices.Clip(targets), externals.nested...)
	}
	options.Notify = client.combineNotify(options.Notify)
	committed, err := database.CommitTargetsWith(ctx, connect, targets, options)
	if err != nil && externalCommit != nil && errors.Is(err, svn.ErrClientNoVersionedParent) {
		return externalCommit, nil
	}
	return committed, err
}

// commitAnchor returns the directory to lock for a commit of targets.
func commitAnchor(ctx context.Context, database *wc.Database, targets []string) string {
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

// externalCommits finds the external working copies below the targets of a commit.
type externalCommits struct {
	client   *Client
	root     *wc.Database
	connect  func(context.Context) (ra.Session, error)
	targets  []string // absolute
	options  wc.CommitOptions
	separate []string // externals committed separately via their own WC
	nested   []string // externals to commit together with the targets
	seen     map[string]bool
	last     *ra.CommitInfo // of the externals that needed their own commit
}

func (client *Client) commitExternals(ctx context.Context, database *wc.Database, connect func(context.Context) (ra.Session, error), targets []string, options wc.CommitOptions) (*externalCommits, error) {
	e := &externalCommits{
		client:  client,
		root:    database,
		connect: connect,
		targets: make([]string, len(targets)),
		options: options,
		seen:    map[string]bool{database.RootPath(): true},
	}
	for i, target := range targets {
		absolute, err := filepath.Abs(target)
		if err != nil {
			return nil, fmt.Errorf("resolve commit target %q: %w", target, err)
		}
		e.targets[i] = absolute
	}
	if err := e.collect(ctx, database); err != nil {
		return nil, err
	}
	// Lock and preflight every discovered external WC before sending the first
	// separate commit so pending WORK_QUEUE or lock conflicts in any later
	// external abort before any repository revision is created.
	for _, path := range e.nested {
		if _, err := options.TargetLocks.LockRoot(ctx, path, client.Callbacks); err != nil {
			return nil, err
		}
	}
	for _, path := range e.separate {
		if _, err := options.TargetLocks.LockRoot(ctx, path, client.Callbacks); err != nil {
			return nil, err
		}
	}
	for _, path := range e.separate {
		if err := e.commitSeparate(ctx, path); err != nil {
			return nil, err
		}
	}
	return e, nil
}

func (e *externalCommits) collect(ctx context.Context, db *wc.Database) error {
	externals, err := db.Externals(ctx)
	if err != nil {
		return err
	}
	for _, external := range externals {
		if err = ctx.Err(); err != nil {
			return err
		}
		if external.Kind != svn.NodeDir || external.Peg.Kind != svn.RevisionUnspecified || external.Operative.Kind != svn.RevisionUnspecified {
			continue
		}
		externalPath, err := db.ExternalPath(external.LocalPath)
		if err != nil {
			return err
		}
		if !e.selected(externalPath) {
			continue
		}
		if err = e.discover(ctx, externalPath); err != nil {
			return err
		}
	}
	return nil
}

// selected reports whether path is below a target, within the commit depth.
func (e *externalCommits) selected(path string) bool {
	return slices.ContainsFunc(e.targets, func(target string) bool {
		rel, err := filepath.Rel(target, path)
		return err == nil && filepath.IsLocal(rel) && rel != "." && (e.options.Depth != svn.DepthImmediates || filepath.Dir(rel) == ".")
	})
}

func (e *externalCommits) discover(ctx context.Context, path string) error {
	if e.seen[path] {
		return nil
	}
	if _, err := os.Stat(filepath.Join(path, ".svn", "wc.db")); errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil
	} else if err != nil {
		return fmt.Errorf("check external working copy: %w", err)
	}
	info, err := e.client.WorkingInfo(ctx, path)
	if err != nil {
		return err
	}
	if info.RepositoryUUID != e.root.RepositoryUUID() || info.WorkingCopyRoot != path {
		return nil
	}
	e.seen[path] = true
	session, err := e.connect(ctx)
	if err != nil {
		return err
	}
	if e.options.Depth != svn.DepthImmediates && svnpath.URIIsAncestor(session.URL(), info.URL) {
		return e.nest(ctx, path)
	}
	e.separate = append(e.separate, path)
	return nil
}

func (e *externalCommits) commitSeparate(ctx context.Context, path string) error {
	db := e.options.TargetLocks.Database(path)
	options := e.options
	options.IncludeExternals = false
	options.TargetLocks = nil
	if options.Depth == svn.DepthImmediates {
		options.Depth = svn.DepthEmpty
	}
	options.Notify = e.client.combineNotify(options.Notify)
	var session ra.Session
	defer func() {
		if session != nil {
			_ = session.Close()
		}
	}()
	connect := func(ctx context.Context) (ra.Session, error) {
		if session != nil {
			return session, nil
		}
		opened, openErr := e.client.openRootSession(ctx, db, path)
		if openErr != nil {
			return nil, openErr
		}
		session = opened
		return session, nil
	}
	committed, err := db.CommitTargetsWith(ctx, connect, []string{path}, options)
	if errors.Is(err, svn.ErrClientNoVersionedParent) {
		return nil
	}
	if err != nil {
		return err
	}
	if committed != nil {
		e.last = committed
	}
	return nil
}

// nest commits unpinned descendants under the same editor anchor in one revision.
func (e *externalCommits) nest(ctx context.Context, path string) error {
	e.nested = append(e.nested, path)
	child, err := wc.Open(ctx, path, wc.Options{})
	if err != nil {
		return err
	}
	err = e.collect(ctx, child)
	_ = child.Close()
	return err
}
