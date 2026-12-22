package client

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/otuschhoff/go-svn/internal/errctx"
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

// Checkout creates a working copy at destination and returns its checked-out revision.
func (client *Client) Checkout(ctx context.Context, repositoryURL, destination string, revision svn.Revnum, options wc.UpdateOptions) (svn.Revnum, error) {
	session, _, err := ra.Open(ctx, repositoryURL, client.Callbacks)
	if err != nil {
		return svn.InvalidRevnum, errctx.Wrap("open checkout session", err)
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
	database, err := wc.Checkout(ctx, session, destination, revision, options)
	if err != nil {
		return svn.InvalidRevnum, errctx.Wrap("check out working copy", err)
	}
	defer func() { _ = database.Close() }()
	info, err := database.Info(ctx, destination)
	if err != nil {
		return svn.InvalidRevnum, errctx.Wrap("read checked-out revision", err)
	}
	if !options.IgnoreExternals {
		if err := client.processExternals(ctx, database, destination, options, make(map[string]bool), false); err != nil {
			return svn.InvalidRevnum, err
		}
	}
	return info.Revision, nil
}

func (client *Client) relocateOnRedirect(ctx context.Context, database *wc.Database, session ra.Session, options *wc.UpdateOptions) error {
	redirect := redirectedURL(session)
	if redirect == "" {
		return nil
	}
	root, err := session.RepositoryRoot(ctx)
	if err != nil {
		return errctx.Wrap("read redirected repository root", err)
	}
	info, err := database.Info(ctx, database.RootPath())
	if err != nil {
		return errctx.Wrap("read working copy root before relocation", err)
	}
	rel, ok := svnpath.URISkipAncestor(root, redirect)
	if !ok || rel != strings.TrimPrefix(info.RepositoryPath, "/") {
		return svn.ErrClientInvalidRelocation
	}
	options.Notify(notify.Notify{Action: notify.ActionURLRedirect, Path: redirect})
	if err := database.Relocate(ctx, root); err != nil {
		return errctx.Wrap("relocate redirected working copy", err)
	}
	if options.IgnoreExternals {
		return nil
	}
	return client.relocateExternals(ctx, database, info.RepositoryRoot, root)
}

// Update brings targetPath to revision, following repository redirects.
func (client *Client) Update(ctx context.Context, targetPath string, revision svn.Revnum, options wc.UpdateOptions) (svn.Revnum, error) {
	options.Notify = client.combineNotify(options.Notify)
	database, session, err := client.openWorkingCopy(ctx, targetPath)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	defer func() { _ = database.Close() }()
	defer func() { _ = session.Close() }()
	previous, err := database.Externals(ctx)
	if err != nil {
		return svn.InvalidRevnum, errctx.Wrap("list externals before update", err)
	}
	uuid, err := session.UUID(ctx)
	if err != nil {
		return svn.InvalidRevnum, errctx.Wrap("read update repository UUID", err)
	}
	if uuid != database.RepositoryUUID() {
		return svn.InvalidRevnum, svn.ErrRAUUIDMismatch
	}
	if relocateErr := client.relocateOnRedirect(ctx, database, session, &options); relocateErr != nil {
		return svn.InvalidRevnum, relocateErr
	}
	updated, err := database.Update(ctx, session, targetPath, revision, options)
	if err == nil && updated.IsValid() && !options.IgnoreExternals {
		err = client.reconcileExternals(ctx, database, targetPath, previous, options)
	}
	return updated, err
}

func checkSwitchTarget(ctx context.Context, database *wc.Database, targetPath string) error {
	target, err := database.Info(ctx, targetPath)
	if errors.Is(err, svn.ErrWCPathNotFound) {
		name, _ := filepath.Abs(targetPath)
		message := fmt.Sprintf("The node '%s' was not found.", name)
		return errctx.Wrap("locate switch target", svn.NewError(svn.ErrWCPathNotFound, message))
	}
	if err != nil {
		return errctx.Wrap("read switch target", err)
	}
	if target.Schedule == wc.ScheduleAdd && !target.Copied {
		message := fmt.Sprintf("Cannot switch '%s' because it is not in the repository yet", target.Path)
		return errctx.Wrap("check switch target schedule", svn.NewError(svn.ErrUnsupportedFeature, message))
	}
	return nil
}

func checkSwitchAncestry(ctx context.Context, database *wc.Database, from, to *resolvedTarget, targetPath, switchURL string, ignoreAncestry bool) error {
	if from.repositoryRoot != to.repositoryRoot {
		uuid, err := to.session.UUID(ctx)
		if err != nil {
			return errctx.Wrap("read switch repository UUID", err)
		}
		if uuid == database.RepositoryUUID() {
			return svn.ErrRAReposRootURLMismatch
		}
		message := fmt.Sprintf("'svn switch' does not support switching a working copy to a different repository: Repository UUID '%s' doesn't match expected UUID '%s'", uuid, database.RepositoryUUID())
		return errctx.Wrap("check switch repository UUID", svn.NewError(svn.ErrRAUUIDMismatch, message))
	}
	if ignoreAncestry {
		return nil
	}
	common, err := youngestCommonLocation(ctx, from, to)
	if err != nil {
		return err
	}
	if !common.IsValid() {
		message := fmt.Sprintf("'%s' shares no common ancestry with '%s'", switchURL, targetPath)
		return errctx.Wrap("check switch ancestry", svn.NewError(svn.ErrClientUnrelatedResources, message))
	}
	return nil
}

// Switch retargets a working copy path to switchURL at the requested revision.
func (client *Client) Switch(ctx context.Context, targetPath, switchURL string, revision svn.Revnum, options wc.UpdateOptions) (svn.Revnum, error) {
	options.Notify = client.combineNotify(options.Notify)
	database, session, err := client.openWorkingCopy(ctx, targetPath)
	if err != nil {
		return svn.InvalidRevnum, err
	}
	defer func() { _ = database.Close() }()
	defer func() { _ = session.Close() }()
	previous, err := database.Externals(ctx)
	if err != nil {
		return svn.InvalidRevnum, errctx.Wrap("list externals before switch", err)
	}
	if targetErr := checkSwitchTarget(ctx, database, targetPath); targetErr != nil {
		return svn.InvalidRevnum, targetErr
	}
	if strings.HasPrefix(switchURL, "^/") {
		switchURL = database.RepositoryRoot() + switchURL[1:]
	}
	var opts InfoOptions
	if revision.IsValid() {
		opts.Revision = numericRevision(revision)
	}
	if !options.IgnoreAncestry || strings.Contains(switchURL, "@") || !strings.HasPrefix(switchURL, database.RepositoryRoot()+"/") {
		from, fromErr := client.resolveTarget(ctx, targetPath, InfoOptions{})
		if fromErr != nil {
			return svn.InvalidRevnum, fromErr
		}
		defer from.close()
		to, toErr := client.resolveTarget(ctx, switchURL, opts)
		if toErr != nil {
			return svn.InvalidRevnum, toErr
		}
		defer to.close()
		if checkErr := checkSwitchAncestry(ctx, database, from, to, targetPath, switchURL, options.IgnoreAncestry); checkErr != nil {
			return svn.InvalidRevnum, checkErr
		}
		revision, switchURL = to.revision, to.url
	}
	updated, err := database.Switch(ctx, session, targetPath, switchURL, revision, options)
	if err == nil && !options.IgnoreExternals {
		err = client.reconcileExternals(ctx, database, targetPath, previous, options)
	}
	return updated, err
}

func (client *Client) combineNotify(existing notify.Func) notify.Func {
	return func(event notify.Notify) {
		if existing != nil {
			existing(event)
		}
		client.notify(event)
	}
}
