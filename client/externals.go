package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/otuschhoff/go-svn/internal/errctx"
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
		return errctx.Wrap("resolve external update target", err)
	}
	externals, err := database.Externals(ctx)
	if err != nil {
		return errctx.Wrap("list externals for update", err)
	}
	var failed error
	for _, external := range externals {
		destination, repositoryURL, err := externalLocation(database, target, external, visited)
		if err != nil {
			return err
		}
		if destination == "" {
			continue
		}
		visited[repositoryURL] = true
		err = client.updateExternal(ctx, database, external, repositoryURL, destination, options, visited, dirsOnly)
		if err != nil && !recoverableExternalError(err) {
			return err
		}
		if err != nil {
			failed = reportFailedExternal(destination, err, options.Notify)
		}
		delete(visited, repositoryURL)
	}
	return failed
}

func reportFailedExternal(destination string, err error, send notify.Func) error {
	if send != nil {
		send(notify.Notify{Action: notify.ActionFailedExternal, Path: destination, Error: err})
	}
	return &svn.Error{Code: svn.ErrCLErrorProcessingExternals, Message: "Failure occurred processing one or more externals definitions", Child: err}
}

func recoverableExternalError(err error) bool {
	return errors.Is(err, svn.ErrRAIllegalURL) || errors.Is(err, svn.ErrWCBadPath) || errors.Is(err, svn.ErrWCPathFound) || errors.Is(err, svn.ErrWCPathUnexpectedStatus) || errors.Is(err, svn.ErrWCNotWorkingCopy)
}

func externalDefinedUnder(root, target, definitionPath string) (bool, error) {
	definition := filepath.Join(root, filepath.FromSlash(definitionPath))
	rel, err := filepath.Rel(target, definition)
	if err != nil {
		return false, errctx.Wrap("locate external definition", err)
	}
	return filepath.IsLocal(rel), nil
}

func externalLocation(database *wc.Database, target string, external wc.External, visited map[string]bool) (string, string, error) {
	local, err := externalDefinedUnder(database.RootPath(), target, external.DefinitionPath)
	if err != nil || !local || external.DefinitionReposPath == "" {
		return "", "", err
	}
	destination, err := database.ExternalPath(external.LocalPath)
	if err != nil {
		return "", "", errctx.Wrap("resolve external destination", err)
	}
	repositoryURL, err := resolveExternalURL(database.RepositoryRoot(), external.DefinitionReposPath)
	if err != nil {
		return "", "", err
	}
	if visited[repositoryURL] {
		return "", "", fmt.Errorf("%w: recursive external %s", svn.ErrClientCycleDetected, destination)
	}
	return destination, repositoryURL, nil
}

func (client *Client) reconcileExternals(ctx context.Context, database *wc.Database, targetPath string, previous []wc.External, options wc.UpdateOptions) error {
	if options.SetDepth != nil {
		options.Depth = *options.SetDepth
	}
	present, err := retainedExternalPaths(ctx, database, targetPath, options.SetDepth != nil && options.Depth < svn.DepthInfinity)
	if err != nil {
		return err
	}
	for _, external := range previous {
		if present[external.LocalPath] {
			continue
		}
		err := database.RemoveExternal(ctx, external, options.Force)
		if err != nil && !errors.Is(err, svn.ErrClientModified) && !errors.Is(err, svn.ErrWCObstructedUpdate) {
			return errctx.Wrap("remove obsolete external", err)
		}
		if options.Notify != nil {
			options.Notify(notify.Notify{Action: notify.ActionExternalRemoved, Path: filepath.Join(database.RootPath(), filepath.FromSlash(external.LocalPath)), Error: err})
		}
	}
	return client.processExternals(ctx, database, targetPath, options, make(map[string]bool), false)
}

func retainedExternalPaths(ctx context.Context, database *wc.Database, targetPath string, shallow bool) (map[string]bool, error) {
	target, err := filepath.Abs(targetPath)
	if err != nil {
		return nil, errctx.Wrap("resolve external reconciliation target", err)
	}
	current, err := database.Externals(ctx)
	if err != nil {
		return nil, errctx.Wrap("list current externals", err)
	}
	present := make(map[string]bool, len(current))
	for _, external := range current {
		if shallow {
			local, err := externalDefinedUnder(database.RootPath(), target, external.DefinitionPath)
			if err != nil {
				return nil, err
			}
			if local {
				continue
			}
		}
		present[external.LocalPath] = true
	}
	return present, nil
}

func externalRevisions(operative, peg svn.Revision) InfoOptions {
	if operative.Kind == svn.RevisionUnspecified {
		operative = peg
	}
	return InfoOptions{PegRevision: peg, Revision: operative}
}

func (client *Client) updateExternal(ctx context.Context, parent *wc.Database, external wc.External, repositoryURL, destination string, options wc.UpdateOptions, visited map[string]bool, dirsOnly bool) error {
	// ParseExternals already split the peg. Legacy DIR URL treats @ literally.
	if _, err := url.Parse(repositoryURL); err != nil {
		return &svn.Error{Code: svn.ErrRAIllegalURL, Message: fmt.Sprintf("Illegal repository URL '%s'", repositoryURL)}
	}
	target, err := client.resolveTarget(ctx, repositoryURL+"@", externalRevisions(external.Operative, external.Peg))
	if err != nil {
		return err
	}
	defer target.close()
	revision := target.revision
	kind, err := target.session.CheckPath(ctx, target.path, revision)
	if err != nil {
		return errctx.Wrap("check external repository path", err)
	}
	switch {
	case kind == svn.NodeNone:
		return &svn.Error{Code: svn.ErrRAIllegalURL, Message: fmt.Sprintf("URL '%s' at revision %d doesn't exist", repositoryURL, revision)}
	case kind == svn.NodeFile && dirsOnly:
		return nil
	case kind == svn.NodeFile:
		if checkErr := checkFileExternalRoot(ctx, parent, destination, external.DefinitionPath); checkErr != nil {
			return checkErr
		}
	}
	if options.Notify != nil {
		options.Notify(notify.Notify{Action: notify.ActionExternalBegin, Path: destination})
	}
	switch {
	case kind == svn.NodeFile:
		err = updateFileExternal(ctx, parent, target, repositoryURL, destination, options)
	case kind != svn.NodeDir:
		return fmt.Errorf("%w: %s", svn.ErrFSNotFound, repositoryURL)
	default:
		if checkErr := checkDirectoryExternalPath(ctx, parent, destination); checkErr != nil {
			return checkErr
		}
		err = client.updateDirectoryExternal(ctx, target.url, destination, revision, options, visited)
	}
	if err == nil && options.Notify != nil {
		options.Notify(notify.Notify{Action: notify.ActionExternalEnd, Path: destination, Revision: revision})
	}
	return err
}

func checkFileExternalRoot(ctx context.Context, parent *wc.Database, destination, definition string) error {
	root, err := wc.FindRoot(ctx, filepath.Dir(destination))
	if err != nil {
		return errctx.Wrap("find file external working copy", err)
	}
	if root != parent.RootPath() {
		return &svn.Error{Code: svn.ErrWCBadPath, Message: fmt.Sprintf("Cannot insert a file external defined on '%s' into the working copy '%s'.", filepath.Join(parent.RootPath(), definition), root)}
	}
	return nil
}

func updateFileExternal(ctx context.Context, parent *wc.Database, target *resolvedTarget, repositoryURL, destination string, options wc.UpdateOptions) error {
	var contents bytes.Buffer
	_, properties, err := target.session.GetFile(ctx, target.path, target.revision, &contents, true)
	if err != nil {
		return errctx.Wrap("fetch file external", err)
	}
	entry, err := target.session.Stat(ctx, target.path, target.revision)
	if err != nil {
		return errctx.Wrap("stat file external", err)
	}
	if entry == nil {
		return fmt.Errorf("%w: %s", svn.ErrFSNotFound, repositoryURL)
	}
	uuid, err := target.session.UUID(ctx)
	if err != nil {
		return errctx.Wrap("get file external repository UUID", err)
	}
	repositoryPath := strings.TrimPrefix(strings.TrimSuffix(target.url, "/"), strings.TrimSuffix(target.repositoryRoot, "/"))
	old, _ := parent.Info(ctx, destination)
	items, err := target.session.GetInheritedProps(ctx, target.path, target.revision)
	if err != nil {
		return errctx.Wrap("fetch file external inherited properties", err)
	}
	if err := parent.InstallFileExternal(ctx, destination, target.repositoryRoot, uuid, repositoryPath, target.revision, regularProps(properties), contents.Bytes(), entry.CreatedRev, entry.Time, entry.LastAuthor, options.Force); err != nil {
		return errctx.Wrap("install file external", err)
	}
	if err := parent.CacheInheritedProps(ctx, destination, items); err != nil {
		return errctx.Wrap("cache file external inherited properties", err)
	}
	if options.Notify != nil {
		return notifyFileExternal(ctx, parent, destination, old, contents.Bytes(), properties, options.Notify)
	}
	return nil
}

func notifyFileExternal(ctx context.Context, parent *wc.Database, destination string, old *wc.Info, contents []byte, properties svn.Props, send notify.Func) error {
	if old == nil {
		send(notify.Notify{Action: notify.ActionUpdateAdd, Path: destination, Kind: svn.NodeFile})
		return nil
	}
	event := notify.Notify{Action: notify.ActionUpdateUpdate, Path: destination, Kind: svn.NodeFile}
	if old.Checksum == nil || !old.Checksum.Equal(svn.Sum(old.Checksum.Kind, contents)) {
		event.ContentState = 'U'
		updated, err := parent.Info(ctx, destination)
		if err != nil {
			return errctx.Wrap("check updated file external for conflicts", err)
		}
		if updated.Conflict != nil {
			event.ContentState = 'C'
		}
	}
	if !equalProps(old.BaseProperties, regularProps(properties)) {
		event.PropertyState = 'U'
	}
	if event.ContentState != 0 || event.PropertyState != 0 {
		send(event)
	}
	return nil
}

func checkDirectoryExternalPath(ctx context.Context, parent *wc.Database, destination string) error {
	info, err := parent.Info(ctx, destination)
	if errors.Is(err, svn.ErrWCPathNotFound) {
		return nil
	}
	if err != nil {
		return errctx.Wrap("check directory external destination", err)
	}
	if info.Presence == wc.PresenceNormal && info.Schedule != wc.ScheduleDelete {
		return &svn.Error{Code: svn.ErrWCPathUnexpectedStatus, Message: fmt.Sprintf("The external '%s' is already a versioned path", destination)}
	}
	return nil
}

func resolveExternalURL(repositoryRoot, location string) (string, error) {
	root, err := url.Parse(repositoryRoot)
	if err != nil {
		return "", errctx.Wrap("parse external repository root", err)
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
		resolved, joinErr := url.JoinPath(svnpath.URICanonicalize(strings.TrimSuffix(repositoryRoot, "/") + "/" + location))
		return resolved, errctx.Wrap("resolve repository-relative external", joinErr)
	}
}

func (client *Client) updateDirectoryExternal(ctx context.Context, repositoryURL, destination string, revision svn.Revnum, options wc.UpdateOptions, visited map[string]bool) error {
	session, _, err := ra.Open(ctx, repositoryURL, client.Callbacks)
	if err != nil {
		return errctx.Wrap("open directory external repository", err)
	}
	defer func() { _ = session.Close() }()
	options.SetDepth = nil
	options.Depth = svn.DepthInfinity

	databasePath := filepath.Join(destination, ".svn", "wc.db")
	_, statErr := os.Stat(databasePath)
	if statErr == nil {
		database, openErr := wc.Open(ctx, destination, wc.Options{Callbacks: client.Callbacks, Writable: true})
		if openErr != nil {
			return errctx.Wrap("open directory external working copy", openErr)
		}
		defer func() { _ = database.Close() }()
		return client.syncDirectoryExternal(ctx, session, database, repositoryURL, destination, revision, options, visited)
	}
	if !errors.Is(statErr, os.ErrNotExist) {
		return errctx.Wrap("stat directory external database", statErr)
	}
	if _, pathErr := os.Lstat(destination); pathErr == nil {
		return &svn.Error{Code: svn.ErrWCNotWorkingCopy, Message: fmt.Sprintf("'%s' is not a working copy", destination)}
	} else if !errors.Is(pathErr, os.ErrNotExist) {
		return errctx.Wrap("stat directory external destination", pathErr)
	}
	database, err := wc.Checkout(ctx, session, destination, revision, options)
	if err != nil {
		return errctx.Wrap("check out directory external", err)
	}
	defer func() { _ = database.Close() }()
	return client.processExternals(ctx, database, destination, options, visited, false)
}

func (client *Client) syncDirectoryExternal(ctx context.Context, session ra.Session, database *wc.Database, repositoryURL, destination string, revision svn.Revnum, options wc.UpdateOptions, visited map[string]bool) error {
	info, err := database.Info(ctx, destination)
	if err != nil {
		return errctx.Wrap("read directory external working copy", err)
	}
	if info.URL == repositoryURL {
		if _, updateErr := database.Update(ctx, session, destination, revision, options); updateErr != nil {
			return errctx.Wrap("update directory external", updateErr)
		}
		return client.processExternals(ctx, database, destination, options, visited, false)
	}
	uuid, err := session.UUID(ctx)
	if err != nil {
		return errctx.Wrap("get directory external repository UUID", err)
	}
	root, err := session.RepositoryRoot(ctx)
	if err != nil {
		return errctx.Wrap("get directory external repository root", err)
	}
	if uuid != info.RepositoryUUID || root != info.RepositoryRoot {
		if err := database.Close(); err != nil {
			return errctx.Wrap("close replaced directory external", err)
		}
		if err := wc.RemoveDirectoryExternal(ctx, destination); err != nil {
			return errctx.Wrap("remove replaced directory external", err)
		}
		return client.updateDirectoryExternal(ctx, repositoryURL, destination, revision, options, visited)
	}
	// The switch reporter describes the old URL, not the destination.
	if err := session.Reparent(ctx, info.URL); err != nil {
		return errctx.Wrap("reparent directory external session", err)
	}
	if _, err := database.Switch(ctx, session, destination, repositoryURL, revision, options); err != nil {
		return errctx.Wrap("switch directory external", err)
	}
	return client.processExternals(ctx, database, destination, options, visited, false)
}
