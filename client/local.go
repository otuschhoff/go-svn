package client

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
	"github.com/otuschhoff/go-svn/wc"
)

// Add schedules a working path for addition without following a symlink target.
func (client *Client) Add(ctx context.Context, targetPath string, options wc.AddOptions) error {
	options.Notify = client.combineNotify(options.Notify)
	anchor := targetPath
	if stat, err := os.Lstat(targetPath); err == nil && stat.Mode()&os.ModeSymlink != 0 {
		anchor = filepath.Dir(targetPath)
	}
	return client.withDatabase(ctx, anchor, func(database *wc.Database) error { return database.Add(ctx, targetPath, options) })
}

// Mkdir creates and schedules a directory, optionally creating missing parents.
func (client *Client) Mkdir(ctx context.Context, targetPath string, parents bool) error {
	return client.withDatabase(ctx, targetPath, func(database *wc.Database) error {
		return database.MkdirWithNotify(ctx, targetPath, parents, client.notify)
	})
}

// Delete schedules a working path for deletion.
func (client *Client) Delete(ctx context.Context, targetPath string, options wc.DeleteOptions) error {
	return client.withDatabase(ctx, targetPath, func(database *wc.Database) error {
		return database.DeleteWithNotify(ctx, targetPath, options, client.notify)
	})
}

// Copy schedules a single copy into the working copy.
func (client *Client) Copy(ctx context.Context, sourcePath, destinationPath string) error {
	return client.CopyToWC(ctx, []string{sourcePath}, destinationPath, svn.Revision{}, false, false)
}

// CopyToWC schedules copies (or local moves) into a single working destination.
func (client *Client) CopyToWC(ctx context.Context, sources []string, destination string, revision svn.Revision, parents, move bool) error {
	return client.CopyToWCWithOptions(ctx, sources, destination, revision, parents, move, CopyURLOptions{})
}

// CopyToWCWithOptions copies or moves sources into a working copy with explicit external and revision policies.
func (client *Client) CopyToWCWithOptions(ctx context.Context, sources []string, destination string, revision svn.Revision, parents, move bool, opts CopyURLOptions) error {
	stat, err := os.Lstat(destination)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return errctx.Wrap("inspect copy destination", err)
	}
	dir := stat != nil && stat.IsDir()
	if len(sources) == 0 {
		return svn.ErrIllegalTarget
	}
	if len(sources) > 1 && !dir {
		if !parents || stat != nil {
			return errctx.Wrap("check copy destination", svn.NewError(svn.ErrWCNotDirectory, fmt.Sprintf("Path '%s' is not a directory", destination)))
		}
		if err := client.Mkdir(ctx, destination, true); err != nil {
			return err
		}
		dir = true
	}
	for _, source := range sources {
		if copyErr := client.copySourceToWC(ctx, source, destination, revision, dir, parents, move, opts); copyErr != nil {
			return copyErr
		}
	}
	return nil
}

func (client *Client) copySourceToWC(ctx context.Context, source, destination string, revision svn.Revision, dir, parents, move bool, opts CopyURLOptions) error {
	if strings.HasPrefix(source, "^/") {
		db, err := wc.Open(ctx, destination, wc.Options{})
		if err != nil {
			return errctx.Wrap("open copy destination", err)
		}
		source = strings.TrimSuffix(db.RepositoryRoot(), "/") + source[1:]
		_ = db.Close()
	}
	raw, peg, err := SplitPegTarget(source)
	if err != nil {
		return err
	}
	if svnpath.IsURL(raw) || revision.Kind != svn.RevisionUnspecified || peg.Kind != svn.RevisionUnspecified {
		if move {
			return svn.ErrUnsupportedFeature
		}
		return client.copyURLToWC(ctx, source, destination, revision, parents, opts)
	}
	if move && filepath.Clean(raw) == filepath.Clean(destination) {
		return errctx.Wrap("check move destination", svn.NewError(svn.ErrUnsupportedFeature, fmt.Sprintf("Cannot move path '%s' into itself", raw)))
	}
	if dir {
		abs, absErr := filepath.Abs(raw)
		if absErr != nil {
			return errctx.Wrap("resolve copy source", absErr)
		}
		destination = filepath.Join(destination, filepath.Base(abs))
	}
	return client.copyWorkingPath(ctx, raw, destination, parents, move, opts)
}

func (client *Client) copyWorkingPath(ctx context.Context, src, dst string, parents, move bool, opts CopyURLOptions) error {
	var pins []Action
	var err error
	if opts.PinExternals {
		pins, err = client.workingPins(ctx, src, "")
		if err != nil {
			return err
		}
	}
	err = client.withDatabase(ctx, src, func(db *wc.Database) error {
		if move {
			return db.MoveWithRevisions(ctx, src, dst, parents, opts.AllowMixedRevisions, client.notify)
		}
		if copyErr := db.CopyWithParents(ctx, src, dst, parents, client.notify); copyErr != nil {
			return errctx.Wrap("copy working path", copyErr)
		}
		if len(pins) == 0 {
			return nil
		}
		return client.withDatabase(ctx, dst, func(dest *wc.Database) error {
			return client.copyExternals(ctx, dest, dst, pins, opts.IgnoreExternals, true)
		})
	})
	if err != nil {
		return err
	}
	client.notify(notify.Notify{Action: notify.ActionCommitAdded, Path: dst})
	if move {
		client.notify(notify.Notify{Action: notify.ActionCommitDeleted, Path: src})
	}
	return nil
}

func (client *Client) copyExternals(ctx context.Context, db *wc.Database, dst string, pins []Action, ignore, workingCopy bool) error {
	if err := applyPins(ctx, db, dst, pins); err != nil || ignore {
		return err
	}
	if err := db.RefreshExternals(ctx, dst); err != nil {
		return errctx.Wrap("refresh copied externals", err)
	}
	options := wc.UpdateOptions{Depth: svn.DepthInfinity}
	if !workingCopy {
		options.Notify = func(n notify.Notify) {
			if n.Action == notify.ActionExternalEnd {
				n.Copied = true
			}
			client.notify(n)
		}
	}
	// A WC copy carries directory externals, not file externals.
	return client.processExternals(ctx, db, dst, options, make(map[string]bool), workingCopy)
}

func applyPins(ctx context.Context, db *wc.Database, dst string, pins []Action) error {
	for _, pin := range pins {
		if !filepath.IsLocal(filepath.FromSlash(pin.Path)) {
			return svn.ErrBadFilename
		}
		if err := db.SetProperty(ctx, filepath.Join(dst, filepath.FromSlash(pin.Path)), pin.PropertyName, pin.PropertyValue, false); err != nil {
			return errctx.Wrap("pin copied external", err)
		}
	}
	return nil
}

// CopyURLToWC schedules a repository snapshot for addition, defaulting to the source peg.
func (client *Client) CopyURLToWC(ctx context.Context, source, destination string, revision svn.Revision, parents bool) error {
	return client.copyURLToWC(ctx, source, destination, revision, parents, CopyURLOptions{})
}

func (client *Client) copyURLToWC(ctx context.Context, source, destination string, revision svn.Revision, parents bool, opts CopyURLOptions) error {
	raw, peg, err := SplitPegTarget(source)
	if err != nil {
		return err
	}
	if revision.Kind == svn.RevisionUnspecified {
		revision = peg
	}
	target, err := client.resolveTarget(ctx, source, InfoOptions{Revision: revision})
	if err != nil {
		return err
	}
	defer target.close()
	if stat, lstatErr := os.Lstat(destination); lstatErr == nil && stat.IsDir() {
		name := svnpath.URIBasename(raw)
		if !filepath.IsLocal(name) || name == "." || filepath.Base(name) != name {
			return svn.ErrBadFilename
		}
		destination = filepath.Join(destination, name)
	}
	return client.withDatabase(ctx, filepath.Dir(destination), func(db *wc.Database) error {
		var pins []Action
		if opts.PinExternals {
			pins, err = client.pinnedExternalActions(ctx, target.url, ".", target.revision)
			if err != nil {
				return err
			}
		}
		if err := db.CopyFromRepository(ctx, target.session, destination, target.revision, parents, client.notify); err != nil {
			return errctx.Wrap("copy repository snapshot", err)
		}
		return client.copyExternals(ctx, db, destination, pins, opts.IgnoreExternals, false)
	})
}

// Move schedules a local move. The legacy force argument is ignored.
func (client *Client) Move(ctx context.Context, sourcePath, destinationPath string, _ bool) error {
	return client.CopyToWC(ctx, []string{sourcePath}, destinationPath, svn.Revision{}, false, true)
}

// SetProperty sets a working property or deletes it when value is nil.
func (client *Client) SetProperty(ctx context.Context, targetPath, name string, value []byte, force bool) error {
	action := notify.ActionPropertyModified
	err := client.withDatabase(ctx, targetPath, func(db *wc.Database) error {
		if value == nil {
			_, found, err := db.PropGet(ctx, targetPath, name, wc.PropertiesWorking)
			if err != nil {
				return errctx.Wrap("look up working property", err)
			}
			if !found {
				action = notify.ActionPropertyDeletedNonexistent
				return nil
			}
			action = notify.ActionPropertyDeleted
		}
		return db.SetProperty(ctx, targetPath, name, value, force)
	})
	if err == nil {
		client.notify(notify.Notify{Action: action, Path: targetPath, PropertyName: name})
	}
	return err
}

// SetChangelist assigns a file to a changelist or removes it when changelist is empty.
func (client *Client) SetChangelist(ctx context.Context, targetPath, changelist string) error {
	return client.withDatabase(ctx, targetPath, func(db *wc.Database) error {
		info, err := db.Info(ctx, targetPath)
		if err != nil {
			return errctx.Wrap("read changelist membership", err)
		}
		if info.Kind == svn.NodeDir {
			client.notify(notify.Notify{Action: notify.ActionSkip, Path: targetPath})
			return nil
		}
		if info.Changelist == changelist {
			return nil
		}
		if err := db.SetChangelist(ctx, targetPath, changelist); err != nil {
			return errctx.Wrap("set changelist", err)
		}
		if info.Changelist != "" {
			client.notify(notify.Notify{Action: notify.ActionChangelistClear, Path: targetPath, Changelist: info.Changelist})
		}
		if changelist != "" {
			client.notify(notify.Notify{Action: notify.ActionChangelistSet, Path: targetPath, Changelist: changelist})
		}
		return nil
	})
}

// Revert discards local changes according to options.
func (client *Client) Revert(ctx context.Context, targetPath string, options wc.RevertOptions) error {
	return client.withDatabase(ctx, targetPath, func(database *wc.Database) error { return database.Revert(ctx, targetPath, options) })
}

// Resolve accepts the working state when resolving conflicts.
func (client *Client) Resolve(ctx context.Context, targetPath string) error {
	return client.withDatabase(ctx, targetPath, func(database *wc.Database) error { return database.Resolve(ctx, targetPath) })
}

// ResolveWithChoice resolves conflicts using the selected version.
func (client *Client) ResolveWithChoice(ctx context.Context, targetPath string, choice wc.ConflictChoice) error {
	return client.withDatabase(ctx, targetPath, func(database *wc.Database) error {
		return database.ResolveWithChoice(ctx, targetPath, choice)
	})
}

// Cleanup cleans up the working copy and vacuums unused pristines.
func (client *Client) Cleanup(ctx context.Context, targetPath string) error {
	return client.CleanupWithOptions(ctx, targetPath, wc.CleanupOptions{VacuumPristines: true})
}

// CleanupWithOptions runs the selected maintenance tasks at targetPath.
func (client *Client) CleanupWithOptions(ctx context.Context, targetPath string, options wc.CleanupOptions) error {
	options.Target = targetPath
	return client.withDatabase(ctx, targetPath, func(database *wc.Database) error { return database.CleanupWithOptions(ctx, options) })
}

func (client *Client) withDatabase(ctx context.Context, targetPath string, operation func(*wc.Database) error) error {
	database, err := wc.Open(ctx, targetPath, wc.Options{Writable: true, Callbacks: client.Callbacks})
	if err != nil {
		return errctx.Wrap("open writable working copy", err)
	}
	defer func() { _ = database.Close() }()
	return operation(database)
}
