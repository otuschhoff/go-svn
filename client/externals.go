package client

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
	"github.com/otuschhoff/go-svn/wc"
)

func (client *Client) processExternals(ctx context.Context, database *wc.Database, targetPath string, options wc.UpdateOptions, visited map[string]bool, dirsOnly bool) error {
	if options.Depth != svn.DepthInfinity && options.Depth != svn.DepthUnknown {
		return nil
	}
	target, err := filepath.Abs(targetPath)
	if err != nil {
		return fmt.Errorf("resolve externals target: %w", err)
	}
	externals, err := database.Externals(ctx)
	if err != nil {
		return err
	}
	var failed error
	for _, external := range externals {
		below, belowErr := externalDefinedBelow(database, target, external)
		if belowErr != nil {
			return belowErr
		}
		if !below || external.DefinitionReposPath == "" {
			continue
		}
		failure, processErr := client.processExternal(ctx, database, external, options, visited, dirsOnly)
		if processErr != nil {
			return processErr
		}
		if failure != nil {
			failed = externalsFailure(failed, failure)
		}
	}
	return failed
}

// externalsFailure adds err to failed, the result of the externals before it, and keeps every cause.
func externalsFailure(failed, err error) error {
	return &svn.Error{Code: svn.ErrCLErrorProcessingExternals, Message: svn.ErrExternalsProcessingMessage, Child: errors.Join(externalsCause(failed), externalsCause(err))}
}

func externalsCause(err error) error {
	if e, ok := errors.AsType[*svn.Error](err); ok && e.Code == svn.ErrCLErrorProcessingExternals {
		return e.Child
	}
	return err
}

func externalDefinedBelow(database *wc.Database, target string, external wc.External) (bool, error) {
	rel, err := filepath.Rel(target, filepath.Join(database.RootPath(), filepath.FromSlash(external.DefinitionPath)))
	if err != nil {
		return false, fmt.Errorf("external definition path: %w", err)
	}
	return filepath.IsLocal(rel), nil
}

const maxExternalsDepth = 32

// processExternal reports problems of one external as failure, so that the
// others are still processed, and returns err for problems that stop the run.
func (client *Client) processExternal(ctx context.Context, database *wc.Database, external wc.External, options wc.UpdateOptions, visited map[string]bool, dirsOnly bool) (failure error, err error) { //nolint:nonamedreturns // tells the two errors apart
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	destination, err := database.ExternalPath(external.LocalPath)
	if err != nil {
		return nil, err
	}
	repositoryURL, err := resolveExternalURL(database.RepositoryRoot(), external.DefinitionReposPath)
	if err != nil {
		return nil, err
	}
	if visited[repositoryURL] || len(visited) >= maxExternalsDepth {
		return nil, svn.NewError(svn.ErrClientCycleDetected, "recursive external "+destination)
	}
	visited[repositoryURL] = true
	failure = client.updateExternal(ctx, database, external, repositoryURL, destination, options, visited, dirsOnly)
	if failure != nil {
		if !isExternalFailure(failure) {
			return nil, failure
		}
		if options.Notify != nil {
			options.Notify(notify.Notify{Action: notify.ActionFailedExternal, Path: destination, Error: failure})
		}
	}
	delete(visited, repositoryURL)
	return failure, nil
}

func isExternalFailure(err error) bool {
	return errors.Is(err, svn.ErrRAIllegalURL) || errors.Is(err, svn.ErrWCBadPath) || errors.Is(err, svn.ErrWCPathFound) || errors.Is(err, svn.ErrWCPathUnexpectedStatus) || errors.Is(err, svn.ErrWCNotWorkingCopy) || errors.Is(err, svn.ErrWCLocked)
}

func (client *Client) reconcileExternals(ctx context.Context, database *wc.Database, targetPath string, previous []wc.External, options wc.UpdateOptions, visited map[string]bool) error {
	if options.SetDepth != nil {
		options.Depth = *options.SetDepth
	}
	present, err := remainingExternals(ctx, database, targetPath, options)
	if err != nil {
		return joinRestoreError(err, restorePendingExternalRemovals(ctx, database, previous, nil))
	}
	failed := client.processExternals(ctx, database, targetPath, options, visited, false)
	if failed != nil && !errors.Is(failed, svn.ErrCLErrorProcessingExternals) {
		return joinRestoreError(failed, restorePendingExternalRemovals(ctx, database, previous, present))
	}
	enclosing := dirExternalPaths(previous)
	for i, external := range previous {
		if present[external.LocalPath] {
			continue
		}
		err := client.removeDroppedExternal(ctx, database, external, options, enclosing)
		if errors.Is(err, svn.ErrWCLocked) && !errors.Is(err, wc.ErrExternalRestore) {
			if options.Notify != nil {
				options.Notify(notify.Notify{Action: notify.ActionFailedExternal, Path: filepath.Join(database.RootPath(), filepath.FromSlash(external.LocalPath)), Error: err})
			}
			failed = externalsFailure(failed, err)
			continue
		}
		if err != nil {
			start := i
			if errors.Is(err, wc.ErrExternalParentCleanup) || errors.Is(err, wc.ErrExternalDetached) {
				start = i + 1
			}
			return joinRestoreError(err, restorePendingExternalRemovals(ctx, database, previous[start:], present))
		}
	}
	return failed
}

// restorePendingExternalRemovals re-registers dropped externals that were not
// yet removed when an update or reconciliation aborted early (e.g. context
// cancellation), using RestoreExternal so retired/detached file externals and
// paths occupied by normal versioned nodes are never resurrected. It attempts
// every entry and joins any errors.
func restorePendingExternalRemovals(ctx context.Context, database *wc.Database, pending []wc.External, present map[string]bool) error {
	if len(pending) == 0 {
		return nil
	}
	restoreCtx := context.WithoutCancel(ctx)
	var restoreErr error
	for _, external := range pending {
		if present[external.LocalPath] {
			continue
		}
		if err := database.RestoreExternal(restoreCtx, external); err != nil {
			restoreErr = errors.Join(restoreErr, err)
		}
	}
	return restoreErr
}

// externalsUnderTarget returns only the registered externals defined at or
// below targetPath so snapshots and abort-recovery writes stay strictly within
// the operation's locked subtree and never touch sibling working-copy scopes.
func externalsUnderTarget(ctx context.Context, database *wc.Database, targetPath string) ([]wc.External, error) {
	target, err := filepath.Abs(targetPath)
	if err != nil {
		return nil, fmt.Errorf("resolve externals target: %w", err)
	}
	all, err := database.Externals(ctx)
	if err != nil {
		return nil, err
	}
	scoped := make([]wc.External, 0, len(all))
	for _, external := range all {
		below, belowErr := externalDefinedBelow(database, target, external)
		if belowErr != nil {
			return nil, belowErr
		}
		if below {
			scoped = append(scoped, external)
		}
	}
	return scoped, nil
}

// shouldRestoreExternals reports whether an aborted update/switch/checkout
// should restore its pre-operation EXTERNALS snapshot. Exclusions manage their
// own registrations (detaching edited file externals while retaining locked
// ones), and ErrWCLocked means another holder owns the working copy lock.
func shouldRestoreExternals(options wc.UpdateOptions, err error) bool {
	if options.IgnoreExternals || err == nil {
		return false
	}
	if options.Depth == svn.DepthExclude || (options.SetDepth != nil && *options.SetDepth == svn.DepthExclude) {
		return false
	}
	return !errors.Is(err, svn.ErrWCLocked)
}

// joinRestoreError keeps origErr unchanged when restoreErr is nil.
func joinRestoreError(origErr, restoreErr error) error {
	if restoreErr == nil {
		return origErr
	}
	return errors.Join(origErr, restoreErr)
}

// remainingExternals returns the paths of the defined externals that the update keeps.
func remainingExternals(ctx context.Context, database *wc.Database, targetPath string, options wc.UpdateOptions) (map[string]bool, error) {
	target, err := filepath.Abs(targetPath)
	if err != nil {
		return nil, fmt.Errorf("resolve externals target: %w", err)
	}
	current, err := database.Externals(ctx)
	if err != nil {
		return nil, err
	}
	shallow := options.SetDepth != nil && options.Depth < svn.DepthInfinity
	present := make(map[string]bool, len(current))
	for _, external := range current {
		below := false
		if shallow {
			below, err = externalDefinedBelow(database, target, external)
			if err != nil {
				return nil, err
			}
		}
		if !below {
			present[external.LocalPath] = true
		}
	}
	return present, nil
}

func dirExternalPaths(externals []wc.External) map[string]wc.External {
	paths := make(map[string]wc.External, len(externals))
	for _, ext := range externals {
		if ext.Kind == svn.NodeDir {
			paths[ext.LocalPath] = ext
		}
	}
	return paths
}

func (client *Client) removeDroppedExternal(ctx context.Context, database *wc.Database, external wc.External, options wc.UpdateOptions, enclosing map[string]wc.External) error {
	client.resolveEnclosingPegURLs(ctx, database, external.LocalPath, enclosing)
	if external.Kind == svn.NodeDir {
		external.OperativeURL = client.resolvePegExternalOperativeURL(ctx, database, external)
	}
	return removeExternal(ctx, database, external, options, enclosing)
}

func (client *Client) resolveEnclosingPegURLs(ctx context.Context, database *wc.Database, targetRel string, enclosing map[string]wc.External) {
	for dir, enc := range enclosing {
		if dir == targetRel || !svnpath.RelpathIsAncestor(dir, targetRel) || enc.OperativeURL != "" {
			continue
		}
		if resolved := client.resolvePegExternalOperativeURL(ctx, database, enc); resolved != "" {
			enc.OperativeURL = resolved
			enclosing[dir] = enc
		}
	}
}

func (client *Client) resolvePegExternalOperativeURL(ctx context.Context, database *wc.Database, ext wc.External) string {
	if ext.OperativeURL != "" || ext.Operative.Kind == svn.RevisionUnspecified || ext.Operative == ext.Peg {
		return ext.OperativeURL
	}
	repositoryURL, err := resolveExternalURL(database.RepositoryRoot(), ext.DefinitionReposPath)
	if err != nil {
		return ""
	}
	target, err := client.resolveTarget(ctx, repositoryURL+"@", InfoOptions{PegRevision: ext.Peg, Revision: ext.Operative})
	if err != nil {
		return ""
	}
	defer target.close()
	return target.url
}

func removeExternal(ctx context.Context, database *wc.Database, external wc.External, options wc.UpdateOptions, enclosing map[string]wc.External) error {
	err := database.RemoveExternalWithEnclosing(ctx, external, options.Force, enclosing)
	if options.Notify != nil {
		options.Notify(notify.Notify{Action: notify.ActionExternalRemoved, Path: filepath.Join(database.RootPath(), filepath.FromSlash(external.LocalPath)), Error: err})
	}
	if !errors.Is(err, wc.ErrExternalParentCleanup) && !errors.Is(err, wc.ErrExternalDetached) && !errors.Is(err, wc.ErrExternalRestore) &&
		(errors.Is(err, svn.ErrClientModified) || errors.Is(err, svn.ErrWCLeftLocalMod) || errors.Is(err, svn.ErrWCObstructedUpdate)) {
		return nil
	}
	return err
}

func (client *Client) updateExternal(ctx context.Context, parent *wc.Database, external wc.External, repositoryURL, destination string, options wc.UpdateOptions, visited map[string]bool, dirsOnly bool) error {
	operative := external.Operative
	if operative.Kind == svn.RevisionUnspecified {
		operative = external.Peg
	}
	// ParseExternals already split the peg. Legacy DIR URL treats @ literally.
	if _, err := url.Parse(repositoryURL); err != nil {
		return svn.NewError(svn.ErrRAIllegalURL, fmt.Sprintf("Illegal repository URL '%s'", repositoryURL))
	}
	target, err := client.resolveTarget(ctx, repositoryURL+"@", InfoOptions{PegRevision: external.Peg, Revision: operative})
	if err != nil {
		return err
	}
	defer target.close()
	kind, err := target.session.CheckPath(ctx, target.path, target.revision)
	if err != nil {
		return err
	}
	if kind == svn.NodeNone {
		return svn.NewError(svn.ErrRAIllegalURL, fmt.Sprintf("URL '%s' at revision %d doesn't exist", repositoryURL, target.revision))
	}
	if kind == svn.NodeFile {
		if dirsOnly {
			return nil
		}
		if parentErr := checkFileExternalParent(ctx, parent, external, destination); parentErr != nil {
			return parentErr
		}
	}
	receive := options.Notify
	if receive == nil {
		receive = func(notify.Notify) {}
	}
	receive(notify.Notify{Action: notify.ActionExternalBegin, Path: destination})
	switch kind { //nolint:exhaustive // other kinds cannot be externals
	case svn.NodeFile:
		err = updateFileExternal(ctx, parent, target, repositoryURL, destination, options)
	case svn.NodeDir:
		err = checkDirectoryExternalPath(ctx, parent, destination)
		if err == nil {
			err = client.updateDirectoryExternal(ctx, target.url, destination, target.revision, options, visited)
		}
	default:
		err = svn.NewError(svn.ErrFSNotFound, repositoryURL)
	}
	if err != nil {
		return err
	}
	receive(notify.Notify{Action: notify.ActionExternalEnd, Path: destination, Revision: target.revision})
	return nil
}

func checkFileExternalParent(ctx context.Context, parent *wc.Database, external wc.External, destination string) error {
	root, err := wc.FindRoot(ctx, filepath.Dir(destination))
	if err != nil {
		return err
	}
	if root != parent.RootPath() {
		return svn.NewError(svn.ErrWCBadPath, fmt.Sprintf("Cannot insert a file external defined on '%s' into the working copy '%s'.", filepath.Join(parent.RootPath(), external.DefinitionPath), root))
	}
	return nil
}

func checkDirectoryExternalPath(ctx context.Context, parent *wc.Database, destination string) error {
	info, err := parent.Info(ctx, destination)
	if errors.Is(err, svn.ErrWCPathNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Presence == wc.PresenceNormal && info.Schedule != wc.ScheduleDelete {
		return svn.NewError(svn.ErrWCPathUnexpectedStatus, fmt.Sprintf("The external '%s' is already a versioned path", destination))
	}
	return nil
}

func updateFileExternal(ctx context.Context, parent *wc.Database, target *resolvedTarget, repositoryURL, destination string, options wc.UpdateOptions) error {
	old, _ := parent.Info(ctx, destination)
	// Stream file external contents through a temp file so large externals do not buffer fully in memory.
	tmp, err := os.CreateTemp("", "gosvn-external-*")
	if err != nil {
		return fmt.Errorf("create file external temp file: %w", err)
	}
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
	}()
	var dst io.Writer = tmp
	sumHash := baseHash(old)
	if sumHash != nil {
		dst = io.MultiWriter(tmp, sumHash)
	}
	_, properties, err := target.session.GetFile(ctx, target.path, target.revision, dst, true)
	if err != nil {
		return err
	}
	properties = regularProps(properties)
	if _, seekErr := tmp.Seek(0, io.SeekStart); seekErr != nil {
		return fmt.Errorf("rewind file external temp file: %w", seekErr)
	}
	if err := installFileExternal(ctx, parent, target, repositoryURL, destination, properties, tmp, options.Force); err != nil {
		return err
	}
	if options.Notify == nil {
		return nil
	}
	if old == nil {
		options.Notify(notify.Notify{Action: notify.ActionUpdateAdd, Path: destination, Kind: svn.NodeFile})
		return nil
	}
	unchanged := sumHash != nil && old.Checksum.Equal(svn.Checksum{Kind: old.Checksum.Kind, Digest: sumHash.Sum(nil)})
	return notifyFileExternal(ctx, parent, old, properties, unchanged, destination, options.Notify)
}

func notifyFileExternal(ctx context.Context, parent *wc.Database, old *wc.Info, properties svn.Props, unchanged bool, destination string, receive notify.Func) error {
	event := notify.Notify{Action: notify.ActionUpdateUpdate, Path: destination, Kind: svn.NodeFile}
	if !unchanged {
		event.ContentState = 'U'
		updated, err := parent.Info(ctx, destination)
		if err != nil {
			return err
		}
		if updated.Conflict != nil {
			event.ContentState = 'C'
		}
	}
	if !equalProps(old.BaseProperties, properties) {
		event.PropertyState = 'U'
	}
	if event.ContentState != 0 || event.PropertyState != 0 {
		receive(event)
	}
	return nil
}

// baseHash returns a hash of the kind recorded for info, or nil without one.
func baseHash(info *wc.Info) hash.Hash {
	if info == nil || info.Checksum == nil {
		return nil
	}
	switch info.Checksum.Kind {
	case svn.ChecksumSHA1:
		return sha1.New()
	case svn.ChecksumMD5:
		return md5.New()
	case svn.ChecksumFNV1a32:
	}
	return nil
}

func installFileExternal(ctx context.Context, parent *wc.Database, target *resolvedTarget, repositoryURL, destination string, properties svn.Props, contents io.Reader, force bool) error {
	entry, err := target.session.Stat(ctx, target.path, target.revision)
	if err != nil {
		return err
	}
	if entry == nil {
		return svn.NewError(svn.ErrFSNotFound, repositoryURL)
	}
	uuid, err := target.session.UUID(ctx)
	if err != nil {
		return err
	}
	repositoryPath := strings.TrimPrefix(strings.TrimSuffix(target.url, "/"), strings.TrimSuffix(target.repositoryRoot, "/"))
	items, err := target.session.GetInheritedProps(ctx, target.path, target.revision)
	if err != nil {
		return err
	}
	if err := parent.InstallFileExternalReader(ctx, destination, target.repositoryRoot, uuid, repositoryPath, target.revision, properties, contents, entry.CreatedRev, entry.Time, entry.LastAuthor, force); err != nil {
		return err
	}
	return parent.CacheInheritedProps(ctx, destination, items)
}

func resolveExternalURL(repositoryRoot, location string) (string, error) {
	root, err := url.Parse(repositoryRoot)
	if err != nil {
		return "", fmt.Errorf("parse repository root URL: %w", err)
	}
	switch {
	case strings.Contains(location, "://"):
		return location, nil
	case strings.HasPrefix(location, "//"):
		return root.Scheme + ":" + location, nil
	case strings.HasPrefix(location, "/"):
		return root.Scheme + "://" + root.Host + path.Clean(location), nil
	default:
		// Escape literal delimiters before resolving backpaths such as ^/../other.
		joined, joinErr := url.JoinPath(svnpath.URICanonicalize(strings.TrimSuffix(repositoryRoot, "/") + "/" + location))
		if joinErr != nil {
			return "", fmt.Errorf("join external URL: %w", joinErr)
		}
		return joined, nil
	}
}

func (client *Client) updateDirectoryExternal(ctx context.Context, repositoryURL, destination string, revision svn.Revnum, options wc.UpdateOptions, visited map[string]bool) error {
	session, _, err := ra.Open(ctx, repositoryURL, client.Callbacks)
	if err != nil {
		return err
	}
	defer func() { _ = session.Close() }()
	options.SetDepth = nil
	options.Depth = svn.DepthInfinity

	_, statErr := os.Stat(filepath.Join(destination, ".svn", "wc.db"))
	if statErr == nil {
		return client.updateExternalWC(ctx, session, repositoryURL, destination, revision, options, visited)
	}
	if !errors.Is(statErr, os.ErrNotExist) {
		return fmt.Errorf("stat external working copy: %w", statErr)
	}
	_, statErr = os.Lstat(destination)
	if statErr == nil {
		return svn.NewError(svn.ErrWCNotWorkingCopy, fmt.Sprintf("'%s' is not a working copy", destination))
	}
	if !errors.Is(statErr, os.ErrNotExist) {
		return fmt.Errorf("stat external: %w", statErr)
	}
	database, resolvedRev, opts, err := wc.PrepareCheckout(ctx, session, destination, revision, options)
	if err != nil {
		return err
	}
	defer func() { _ = database.Close() }()
	// Keep PrepareCheckout's AddsAsModification=true scoped to the checkout
	// update itself; nested external updates preserve the caller's options.
	return database.WithLock(ctx, destination, false, func() error {
		if _, updateErr := database.Update(ctx, session, destination, resolvedRev, opts); updateErr != nil {
			return updateErr
		}
		return client.processExternals(ctx, database, destination, options, visited, false)
	})
}

// updateExternalWC updates or switches an external that is checked out already.
func (client *Client) updateExternalWC(ctx context.Context, session ra.Session, repositoryURL, destination string, revision svn.Revnum, options wc.UpdateOptions, visited map[string]bool) error {
	database, err := wc.Open(ctx, destination, wc.Options{Callbacks: client.Callbacks, Writable: true})
	if err != nil {
		return err
	}
	defer func() { _ = database.Close() }()
	info, err := database.Info(ctx, destination)
	if err != nil {
		return err
	}
	same, err := inRepository(ctx, session, repositoryURL, info)
	if err != nil {
		return err
	}
	if !same {
		if err := database.Close(); err != nil {
			return err
		}
		return client.replaceExternal(ctx, repositoryURL, destination, revision, options, visited)
	}
	if info.URL != repositoryURL {
		// The switch reporter describes the old URL, not the destination.
		if err := session.Reparent(ctx, info.URL); err != nil {
			return err
		}
	}
	return database.WithLock(ctx, destination, false, func() error {
		previous, err := externalsUnderTarget(ctx, database, destination)
		if err != nil {
			return err
		}
		if info.URL == repositoryURL {
			_, err = database.Update(ctx, session, destination, revision, options)
		} else {
			_, err = database.Switch(ctx, session, destination, repositoryURL, revision, options)
		}
		if err != nil {
			if shouldRestoreExternals(options, err) {
				err = joinRestoreError(err, restorePendingExternalRemovals(ctx, database, previous, nil))
			}
			return err
		}
		return client.reconcileExternals(ctx, database, destination, previous, options, visited)
	})
}

// inRepository reports whether session, opened for repositoryURL, is to the repository of info.
func inRepository(ctx context.Context, session ra.Session, repositoryURL string, info *wc.Info) (bool, error) {
	if info.URL == repositoryURL {
		return true, nil
	}
	uuid, err := session.UUID(ctx)
	if err != nil {
		return false, err
	}
	root, err := session.RepositoryRoot(ctx)
	return uuid == info.RepositoryUUID && root == info.RepositoryRoot, err
}

func (client *Client) replaceExternal(ctx context.Context, repositoryURL, destination string, revision svn.Revnum, options wc.UpdateOptions, visited map[string]bool) error {
	if err := wc.RemoveDirectoryExternal(ctx, destination); err != nil && !errors.Is(err, svn.ErrWCLeftLocalMod) {
		return err
	}
	return client.updateDirectoryExternal(ctx, repositoryURL, destination, revision, options, visited)
}
