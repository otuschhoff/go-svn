package client

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
	"github.com/otuschhoff/go-svn/wc"
)

// CheckoutAt follows the source's peg revision to the requested operative revision.
func (client *Client) CheckoutAt(ctx context.Context, source, destination string, revision svn.Revision, options wc.UpdateOptions) (svn.Revnum, error) {
	url, peg, err := SplitPegTarget(source)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	if peg.Kind == svn.RevisionUnspecified && (revision.Kind == svn.RevisionUnspecified || revision.Kind == svn.RevisionNumber || revision.Kind == svn.RevisionHead) {
		rev := svn.InvalidRevnum
		if revision.Kind == svn.RevisionNumber {
			rev = revision.Number
		}
		return client.Checkout(ctx, url, destination, rev, options)
	}
	if revision.Kind == svn.RevisionUnspecified {
		revision = peg
	}
	target, err := client.resolveTarget(ctx, source, InfoOptions{Revision: revision})
	if err != nil {
		return svn.InvalidRevnum, err
	}
	defer target.close()
	return client.checkout(ctx, target.session, destination, target.revision, options)
}

// Checkout creates a working copy of repositoryURL at destination.
func (client *Client) Checkout(ctx context.Context, repositoryURL, destination string, revision svn.Revnum, options wc.UpdateOptions) (svn.Revnum, error) {
	session, _, err := ra.Open(ctx, repositoryURL, client.Callbacks)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	defer func() { _ = session.Close() }()
	return client.checkout(ctx, session, destination, revision, options)
}

func (client *Client) checkout(ctx context.Context, session ra.Session, destination string, revision svn.Revnum, options wc.UpdateOptions) (svn.Revnum, error) {
	options.Notify = client.combineNotify(options.Notify)
	if u := redirectedURL(session); u != "" {
		options.Notify(notify.Notify{Action: notify.ActionURLRedirect, Path: u})
	}
	if options.Format == 0 {
		format, err := client.WorkingCopyFormat("")
		if err != nil {
			return svn.InvalidRevnum, err
		}
		options.Format = format
	}
	options.Callbacks = client.Callbacks
	database, resolvedRev, checkoutOpts, err := wc.PrepareCheckout(ctx, session, destination, revision, options)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	defer func() { _ = database.Close() }()
	// Keep checkout's AddsAsModification=true scoped to the main checkout update
	// so nested external updates preserve the caller's tree-conflict semantics.
	externalOpts := checkoutOpts
	externalOpts.AddsAsModification = options.AddsAsModification
	rev := svn.InvalidRevnum
	err = database.WithLock(ctx, destination, false, func() error {
		var lockErr error
		rev, lockErr = client.checkoutLocked(ctx, database, session, destination, resolvedRev, checkoutOpts, externalOpts)
		return lockErr
	})
	if err != nil && !errors.Is(err, svn.ErrCLErrorProcessingExternals) {
		return svn.InvalidRevnum, err
	}
	return rev, err // the checkout is complete without the failed externals
}

func (client *Client) checkoutLocked(ctx context.Context, database *wc.Database, session ra.Session, destination string, revision svn.Revnum, options, externalOptions wc.UpdateOptions) (svn.Revnum, error) {
	var previous []wc.External
	if !options.IgnoreExternals {
		var err error
		if previous, err = externalsUnderTarget(ctx, database, destination); err != nil {
			return svn.InvalidRevnum, err
		}
	}
	updated, err := database.Update(ctx, session, destination, revision, options)
	excluding := options.Depth == svn.DepthExclude || (options.SetDepth != nil && *options.SetDepth == svn.DepthExclude)
	if err != nil && excluding && errors.Is(err, svn.ErrCLErrorProcessingExternals) {
		if info, infoErr := database.Info(ctx, destination); infoErr == nil {
			return info.Revision, err
		}
		return svn.InvalidRevnum, err
	}
	if err != nil {
		if shouldRestoreExternals(options, err) {
			err = joinRestoreError(err, restorePendingExternalRemovals(ctx, database, previous, nil))
		}
		return svn.InvalidRevnum, err
	}
	if !updated.IsValid() && !excluding {
		return svn.InvalidRevnum, nil
	}
	info, err := database.Info(ctx, destination)
	if err != nil {
		if shouldRestoreExternals(options, err) {
			err = joinRestoreError(err, restorePendingExternalRemovals(ctx, database, previous, nil))
		}
		return svn.InvalidRevnum, err
	}
	if options.IgnoreExternals || excluding {
		return info.Revision, nil
	}
	return info.Revision, client.reconcileExternals(ctx, database, destination, previous, externalOptions, make(map[string]bool))
}

// Update brings a working copy path to revision and updates its externals.
func (client *Client) Update(ctx context.Context, targetPath string, revision svn.Revnum, options wc.UpdateOptions) (svn.Revnum, error) {
	operative := svn.Revision{Kind: svn.RevisionHead}
	if revision.IsValid() {
		operative = numericRevision(revision)
	}
	return client.UpdateAt(ctx, targetPath, operative, options)
}

// UpdateAt is Update to any kind of revision. BASE, COMMITTED and PREV are those of targetPath.
func (client *Client) UpdateAt(ctx context.Context, targetPath string, operative svn.Revision, options wc.UpdateOptions) (svn.Revnum, error) {
	options.Notify = client.combineNotify(options.Notify)
	database, err := wc.Open(ctx, targetPath, wc.Options{Callbacks: client.Callbacks, Writable: true})
	if err != nil {
		return svn.InvalidRevnum, err
	}
	defer func() { _ = database.Close() }()
	updated := svn.InvalidRevnum
	err = database.WithLock(ctx, targetPath, true, func() error {
		var updateErr error
		updated, updateErr = client.updateLocked(ctx, database, targetPath, operative, options)
		return updateErr
	})
	return updated, err
}

func (client *Client) updateLocked(ctx context.Context, database *wc.Database, targetPath string, operative svn.Revision, options wc.UpdateOptions) (svn.Revnum, error) {
	if skipped, skipErr := database.SkipsUpdate(ctx, targetPath, options); skipped || skipErr != nil {
		return svn.InvalidRevnum, skipErr
	}
	if options.SetDepth != nil && *options.SetDepth != svn.DepthExclude {
		if err := database.CropDepth(ctx, targetPath, *options.SetDepth, options.Notify); err != nil {
			return svn.InvalidRevnum, err
		}
	}
	if options.Started != nil {
		options.Started()
	}
	session, err := client.openRootSession(ctx, database, targetPath)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	defer func() { _ = session.Close() }()
	previous, err := externalsUnderTarget(ctx, database, targetPath)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	uuid, err := session.UUID(ctx)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	if uuid != database.RepositoryUUID() {
		return svn.InvalidRevnum, svn.ErrRAUUIDMismatch
	}
	if u := redirectedURL(session); u != "" {
		if err = client.followRedirect(ctx, database, session, u, options); err != nil {
			return svn.InvalidRevnum, err
		}
	}
	revision, err := updateRevision(ctx, database, session, targetPath, operative)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	updated, err := database.Update(ctx, session, targetPath, revision, options)
	if err != nil {
		if shouldRestoreExternals(options, err) {
			err = joinRestoreError(err, restorePendingExternalRemovals(ctx, database, previous, nil))
		}
		return updated, err
	}
	if updated.IsValid() && !options.IgnoreExternals {
		err = client.reconcileExternals(ctx, database, targetPath, previous, options, make(map[string]bool))
	}
	return updated, err
}

func updateRevision(ctx context.Context, database *wc.Database, session ra.Session, targetPath string, revision svn.Revision) (svn.Revnum, error) {
	switch revision.Kind {
	case svn.RevisionBase, svn.RevisionWorking, svn.RevisionCommitted, svn.RevisionPrevious:
		info, err := database.Info(ctx, targetPath)
		if err != nil {
			return svn.InvalidRevnum, err
		}
		return resolveWCRevision(ctx, session, info, revision)
	case svn.RevisionUnspecified, svn.RevisionHead, svn.RevisionNumber, svn.RevisionDate:
		fallthrough
	default:
		return resolveRARevision(ctx, session, revision)
	}
}

// followRedirect relocates the working copy to the repository that now serves it.
func (client *Client) followRedirect(ctx context.Context, database *wc.Database, session ra.Session, u string, options wc.UpdateOptions) error {
	root, err := session.RepositoryRoot(ctx)
	if err != nil {
		return err
	}
	info, err := database.Info(ctx, database.RootPath())
	if err != nil {
		return err
	}
	rel, ok := svnpath.URISkipAncestor(root, u)
	if !ok || rel != strings.TrimPrefix(info.RepositoryPath, "/") {
		return svn.ErrClientInvalidRelocation
	}
	options.Notify(notify.Notify{Action: notify.ActionURLRedirect, Path: u})
	if err = database.Relocate(ctx, root); err != nil || options.IgnoreExternals {
		return err
	}
	return client.relocateExternals(ctx, database, info.RepositoryRoot, root)
}

// Switch updates a working copy path to a different URL in the same repository.
// Without a valid revision it uses the peg revision of switchURL, or HEAD.
func (client *Client) Switch(ctx context.Context, targetPath, switchURL string, revision svn.Revnum, options wc.UpdateOptions) (svn.Revnum, error) {
	var operative svn.Revision
	if revision.IsValid() {
		operative = numericRevision(revision)
	}
	return client.SwitchAt(ctx, targetPath, switchURL, operative, options)
}

// SwitchAt is Switch to any kind of revision that needs no working copy.
func (client *Client) SwitchAt(ctx context.Context, targetPath, switchURL string, operative svn.Revision, options wc.UpdateOptions) (svn.Revnum, error) {
	options.Notify = client.combineNotify(options.Notify)
	database, session, err := client.openWorkingCopy(ctx, targetPath)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	defer func() { _ = database.Close() }()
	defer func() { _ = session.Close() }()
	updated := svn.InvalidRevnum
	err = database.WithLock(ctx, targetPath, true, func() error {
		var switchErr error
		updated, switchErr = client.switchLocked(ctx, database, session, targetPath, switchURL, operative, options)
		return switchErr
	})
	return updated, err
}

func (client *Client) switchLocked(ctx context.Context, database *wc.Database, session ra.Session, targetPath, switchURL string, operative svn.Revision, options wc.UpdateOptions) (svn.Revnum, error) {
	previous, err := externalsUnderTarget(ctx, database, targetPath)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	target, err := database.Info(ctx, targetPath)
	if errors.Is(err, svn.ErrWCPathNotFound) {
		name, _ := filepath.Abs(targetPath)
		return svn.InvalidRevnum, svn.NewError(svn.ErrWCPathNotFound, fmt.Sprintf("The node '%s' was not found.", name))
	}
	if err != nil {
		return svn.InvalidRevnum, err
	}
	if target.Schedule == wc.ScheduleAdd && !target.Copied {
		return svn.InvalidRevnum, svn.NewError(svn.ErrUnsupportedFeature, fmt.Sprintf("Cannot switch '%s' because it is not in the repository yet", target.Path))
	}
	if strings.HasPrefix(switchURL, "^/") {
		switchURL = database.RepositoryRoot() + switchURL[1:]
	}
	switchURL, revision, err := client.switchSource(ctx, database, targetPath, switchURL, operative, options.IgnoreAncestry)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	updated, err := database.Switch(ctx, session, targetPath, switchURL, revision, options)
	if err != nil {
		if shouldRestoreExternals(options, err) {
			err = joinRestoreError(err, restorePendingExternalRemovals(ctx, database, previous, nil))
		}
		return updated, err
	}
	if !options.IgnoreExternals {
		err = client.reconcileExternals(ctx, database, targetPath, previous, options, make(map[string]bool))
	}
	return updated, err
}

// switchSource checks that switchURL is related to the target. It returns the URL and revision to use.
func (client *Client) switchSource(ctx context.Context, database *wc.Database, targetPath, switchURL string, revision svn.Revision, ignoreAncestry bool) (string, svn.Revnum, error) {
	from, err := client.resolveTarget(ctx, targetPath, InfoOptions{})
	if err != nil {
		return "", svn.InvalidRevnum, err
	}
	defer from.close()
	if revision.Kind == svn.RevisionUnspecified {
		if _, revision, err = SplitPegTarget(switchURL); err != nil {
			return "", svn.InvalidRevnum, err
		}
	}
	to, err := client.resolveTarget(ctx, switchURL, InfoOptions{Revision: revision})
	if err != nil {
		return "", svn.InvalidRevnum, err
	}
	defer to.close()
	if from.repositoryRoot != to.repositoryRoot {
		return "", svn.InvalidRevnum, repositoryMismatch(ctx, to, database)
	}
	if ignoreAncestry {
		return to.url, to.revision, nil
	}
	common, err := youngestCommonLocation(ctx, from, to)
	if err != nil {
		return "", svn.InvalidRevnum, err
	}
	if !common.IsValid() {
		return "", svn.InvalidRevnum, svn.NewError(svn.ErrClientUnrelatedResources, fmt.Sprintf("'%s' shares no common ancestry with '%s'", switchURL, targetPath))
	}
	return to.url, to.revision, nil
}

func repositoryMismatch(ctx context.Context, to *resolvedTarget, database *wc.Database) error {
	uuid, err := to.session.UUID(ctx)
	if err != nil {
		return err
	}
	if uuid == database.RepositoryUUID() {
		return svn.ErrRAReposRootURLMismatch
	}
	return svn.NewError(svn.ErrRAUUIDMismatch, fmt.Sprintf("'svn switch' does not support switching a working copy to a different repository: Repository UUID '%s' doesn't match expected UUID '%s'", uuid, database.RepositoryUUID()))
}

func (client *Client) combineNotify(existing notify.Func) notify.Func {
	return func(event notify.Notify) {
		if existing != nil {
			existing(event)
		}
		client.notify(event)
	}
}
