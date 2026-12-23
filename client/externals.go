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
		return err
	}
	externals, err := database.Externals(ctx)
	if err != nil {
		return err
	}
	var failed error
	for _, external := range externals {
		definition := filepath.Join(database.RootPath(), filepath.FromSlash(external.DefinitionPath))
		rel, err := filepath.Rel(target, definition)
		if err != nil {
			return err
		}
		if !filepath.IsLocal(rel) || external.DefinitionReposPath == "" {
			continue
		}
		destination, err := database.ExternalPath(external.LocalPath)
		if err != nil {
			return err
		}
		repositoryURL, err := resolveExternalURL(database.RepositoryRoot(), external.DefinitionReposPath)
		if err != nil {
			return err
		}
		key := repositoryURL
		if visited[key] {
			return svn.NewError(svn.ErrClientCycleDetected, fmt.Sprintf("recursive external %s", destination))
		}
		visited[key] = true
		if err := client.updateExternal(ctx, database, external, repositoryURL, destination, options, visited, dirsOnly); err != nil {
			if !errors.Is(err, svn.ErrRAIllegalURL) && !errors.Is(err, svn.ErrWCBadPath) && !errors.Is(err, svn.ErrWCPathFound) && !errors.Is(err, svn.ErrWCPathUnexpectedStatus) && !errors.Is(err, svn.ErrWCNotWorkingCopy) {
				return err
			}
			if options.Notify != nil {
				options.Notify(notify.Notify{Action: notify.ActionFailedExternal, Path: destination, Error: err})
			}
			failed = &svn.Error{Code: svn.ErrCLErrorProcessingExternals, Message: "Failure occurred processing one or more externals definitions", Child: err}
		}
		delete(visited, key)
	}
	return failed
}

func (client *Client) reconcileExternals(ctx context.Context, database *wc.Database, targetPath string, previous []wc.External, options wc.UpdateOptions) error {
	if options.SetDepth != nil {
		options.Depth = *options.SetDepth
	}
	target, err := filepath.Abs(targetPath)
	if err != nil {
		return err
	}
	current, err := database.Externals(ctx)
	if err != nil {
		return err
	}
	present := make(map[string]bool, len(current))
	for _, external := range current {
		if options.SetDepth != nil && options.Depth < svn.DepthInfinity {
			definition := filepath.Join(database.RootPath(), filepath.FromSlash(external.DefinitionPath))
			rel, err := filepath.Rel(target, definition)
			if err != nil {
				return err
			}
			if filepath.IsLocal(rel) {
				continue
			}
		}
		present[external.LocalPath] = true
	}
	for _, external := range previous {
		if !present[external.LocalPath] {
			err := database.RemoveExternal(ctx, external, options.Force)
			if err != nil && !errors.Is(err, svn.ErrClientModified) && !errors.Is(err, svn.ErrWCObstructedUpdate) {
				return err
			}
			if options.Notify != nil {
				options.Notify(notify.Notify{Action: notify.ActionExternalRemoved, Path: filepath.Join(database.RootPath(), filepath.FromSlash(external.LocalPath)), Error: err})
			}
		}
	}
	return client.processExternals(ctx, database, targetPath, options, make(map[string]bool), false)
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
	revision := target.revision
	kind, err := target.session.CheckPath(ctx, target.path, revision)
	if err != nil {
		return err
	}
	if kind == svn.NodeNone {
		return svn.NewError(svn.ErrRAIllegalURL, fmt.Sprintf("URL '%s' at revision %d doesn't exist", repositoryURL, revision))
	}
	if kind == svn.NodeFile {
		if dirsOnly {
			return nil
		}
		root, err := wc.FindRoot(ctx, filepath.Dir(destination))
		if err != nil {
			return err
		}
		if root != parent.RootPath() {
			return svn.NewError(svn.ErrWCBadPath, fmt.Sprintf("Cannot insert a file external defined on '%s' into the working copy '%s'.", filepath.Join(parent.RootPath(), external.DefinitionPath), root))
		}
	}
	if options.Notify != nil {
		options.Notify(notify.Notify{Action: notify.ActionExternalBegin, Path: destination})
	}
	if kind == svn.NodeFile {
		old, _ := parent.Info(ctx, destination)
		// Stream file external contents through a temp file so large externals do not buffer fully in memory.
		tmp, tmpErr := os.CreateTemp("", "gosvn-external-*")
		if tmpErr != nil {
			return fmt.Errorf("create file external temp file: %w", tmpErr)
		}
		defer func() {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}()
		var dst io.Writer = tmp
		var sumHash hash.Hash
		if old != nil && old.Checksum != nil {
			switch old.Checksum.Kind {
			case svn.ChecksumSHA1:
				sumHash = sha1.New()
			case svn.ChecksumMD5:
				sumHash = md5.New()
			case svn.ChecksumFNV1a32:
			}
			if sumHash != nil {
				dst = io.MultiWriter(tmp, sumHash)
			}
		}
		_, properties, getErr := target.session.GetFile(ctx, target.path, revision, dst, true)
		if getErr != nil {
			return getErr
		}
		if _, seekErr := tmp.Seek(0, io.SeekStart); seekErr != nil {
			return fmt.Errorf("rewind file external temp file: %w", seekErr)
		}
		entry, err := target.session.Stat(ctx, target.path, revision)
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
		items, err := target.session.GetInheritedProps(ctx, target.path, revision)
		if err != nil {
			return err
		}
		if err := parent.InstallFileExternalReader(ctx, destination, target.repositoryRoot, uuid, repositoryPath, revision, regularProps(properties), tmp, entry.CreatedRev, entry.Time, entry.LastAuthor, options.Force); err != nil {
			return err
		}
		if err := parent.CacheInheritedProps(ctx, destination, items); err != nil {
			return err
		}
		if options.Notify != nil {
			if old == nil {
				options.Notify(notify.Notify{Action: notify.ActionUpdateAdd, Path: destination, Kind: kind})
			} else {
				event := notify.Notify{Action: notify.ActionUpdateUpdate, Path: destination, Kind: kind}
				unchanged := sumHash != nil && old.Checksum.Equal(svn.Checksum{Kind: old.Checksum.Kind, Digest: sumHash.Sum(nil)})
				if old.Checksum == nil || !unchanged {
					event.ContentState = 'U'
					updated, err := parent.Info(ctx, destination)
					if err != nil {
						return err
					}
					if updated.Conflict != nil {
						event.ContentState = 'C'
					}
				}
				if !equalProps(old.BaseProperties, regularProps(properties)) {
					event.PropertyState = 'U'
				}
				if event.ContentState != 0 || event.PropertyState != 0 {
					options.Notify(event)
				}
			}
			options.Notify(notify.Notify{Action: notify.ActionExternalEnd, Path: destination, Revision: revision})
		}
		return nil
	}
	if kind != svn.NodeDir {
		return svn.NewError(svn.ErrFSNotFound, repositoryURL)
	}
	if info, err := parent.Info(ctx, destination); err == nil {
		if info.Presence == wc.PresenceNormal && info.Schedule != wc.ScheduleDelete {
			return svn.NewError(svn.ErrWCPathUnexpectedStatus, fmt.Sprintf("The external '%s' is already a versioned path", destination))
		}
	} else if !errors.Is(err, svn.ErrWCPathNotFound) {
		return err
	}
	err = client.updateDirectoryExternal(ctx, target.url, destination, revision, options, visited)
	if err == nil && options.Notify != nil {
		options.Notify(notify.Notify{Action: notify.ActionExternalEnd, Path: destination, Revision: revision})
	}
	return err
}

func resolveExternalURL(repositoryRoot, location string) (string, error) {
	root, err := url.Parse(repositoryRoot)
	if err != nil {
		return "", err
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
		return url.JoinPath(svnpath.URICanonicalize(strings.TrimSuffix(repositoryRoot, "/") + "/" + location))
	}
}

func (client *Client) updateDirectoryExternal(ctx context.Context, repositoryURL, destination string, revision svn.Revnum, options wc.UpdateOptions, visited map[string]bool) error {
	session, _, err := ra.Open(ctx, repositoryURL, client.Callbacks)
	if err != nil {
		return err
	}
	defer func() { _ = session.Close() }()
	externalOptions := options
	externalOptions.SetDepth = nil
	externalOptions.Depth = svn.DepthInfinity

	databasePath := filepath.Join(destination, ".svn", "wc.db")
	if _, err := os.Stat(databasePath); err == nil {
		database, err := wc.Open(ctx, destination, wc.Options{Callbacks: client.Callbacks, Writable: true})
		if err != nil {
			return err
		}
		defer func() { _ = database.Close() }()
		info, err := database.Info(ctx, destination)
		if err != nil {
			return err
		}
		if info.URL != repositoryURL {
			// The switch reporter describes the old URL, not the destination.
			uuid, err := session.UUID(ctx)
			if err != nil {
				return err
			}
			root, err := session.RepositoryRoot(ctx)
			if err != nil {
				return err
			}
			if uuid != info.RepositoryUUID || root != info.RepositoryRoot {
				if err := database.Close(); err != nil {
					return err
				}
				if err := wc.RemoveDirectoryExternal(ctx, destination); err != nil {
					return err
				}
				return client.updateDirectoryExternal(ctx, repositoryURL, destination, revision, options, visited)
			}
			if err := session.Reparent(ctx, info.URL); err != nil {
				return err
			}
			if _, err := database.Switch(ctx, session, destination, repositoryURL, revision, externalOptions); err != nil {
				return err
			}
		} else if _, err := database.Update(ctx, session, destination, revision, externalOptions); err != nil {
			return err
		}
		return client.processExternals(ctx, database, destination, externalOptions, visited, false)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if _, err := os.Lstat(destination); err == nil {
		return svn.NewError(svn.ErrWCNotWorkingCopy, fmt.Sprintf("'%s' is not a working copy", destination))
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	database, err := wc.Checkout(ctx, session, destination, revision, externalOptions)
	if err != nil {
		return err
	}
	defer func() { _ = database.Close() }()
	return client.processExternals(ctx, database, destination, externalOptions, visited, false)
}
