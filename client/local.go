package client

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
	"github.com/otuschhoff/go-svn/wc"
)

// Add schedules an unversioned path for addition.
func (client *Client) Add(ctx context.Context, targetPath string, options wc.AddOptions) error {
	options.Notify = client.combineNotify(options.Notify)
	anchor := targetPath
	if stat, err := os.Lstat(targetPath); err == nil && stat.Mode()&os.ModeSymlink != 0 {
		anchor = filepath.Dir(targetPath)
	}
	return client.withDatabase(ctx, anchor, func(database *wc.Database) error {
		return database.WithLock(ctx, targetPath, true, func() error { return database.Add(ctx, targetPath, options) })
	})
}

// Mkdir creates a directory and schedules it for addition.
func (client *Client) Mkdir(ctx context.Context, targetPath string, parents bool) error {
	return client.withLock(ctx, targetPath, true, func(database *wc.Database) error {
		return database.MkdirWithNotify(ctx, targetPath, parents, client.notify)
	})
}

// Delete schedules a working copy path for deletion.
func (client *Client) Delete(ctx context.Context, targetPath string, options wc.DeleteOptions) error {
	return client.withLock(ctx, targetPath, true, func(database *wc.Database) error {
		return database.DeleteWithNotify(ctx, targetPath, options, client.notify)
	})
}

// Copy copies a working copy path and schedules the copy for addition.
func (client *Client) Copy(ctx context.Context, sourcePath, destinationPath string) error {
	return client.CopyToWC(ctx, []string{sourcePath}, destinationPath, svn.Revision{}, false, false)
}

// CopyToWC schedules copies (or local moves) into a single working destination.
func (client *Client) CopyToWC(ctx context.Context, sources []string, destination string, revision svn.Revision, parents, move bool) error {
	return client.CopyToWCWithOptions(ctx, sources, destination, revision, parents, move, CopyURLOptions{})
}

// CopyToWCWithOptions is CopyToWC with options.
func (client *Client) CopyToWCWithOptions(ctx context.Context, sources []string, destination string, revision svn.Revision, parents, move bool, opts CopyURLOptions) error {
	stat, err := os.Lstat(destination)
	if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
		return fmt.Errorf("inspect copy destination: %w", err)
	}
	dir := stat != nil && stat.IsDir()
	if len(sources) == 0 {
		return svn.ErrIllegalTarget
	}
	if len(sources) > 1 && !dir {
		if !parents || stat != nil {
			return notDirectory(destination)
		}
		if err = client.Mkdir(ctx, destination, true); err != nil {
			return err
		}
		dir = true
	}
	c := &workingCopier{client: client, destination: destination, revision: revision, dir: dir, parents: parents, move: move, options: opts}
	for _, source := range sources {
		if err = c.add(ctx, source); err != nil {
			return err
		}
	}
	return nil
}

// workingCopier copies or moves sources to a working copy destination.
type workingCopier struct {
	client             *Client
	destination        string
	revision           svn.Revision
	dir, parents, move bool // dir: sources go below the destination
	options            CopyURLOptions
}

func (c *workingCopier) add(ctx context.Context, source string) error {
	source, err := expandRepositoryRoot(ctx, source, c.destination)
	if err != nil {
		return err
	}
	raw, peg, err := SplitPegTarget(source)
	if err != nil {
		return err
	}
	if svnpath.IsURL(raw) || c.revision.Kind != svn.RevisionUnspecified || peg.Kind != svn.RevisionUnspecified {
		if c.move {
			return svn.ErrUnsupportedFeature
		}
		return c.destinationError(c.client.copyURLToWC(ctx, source, c.destination, c.revision, c.parents, c.options))
	}
	if c.move && filepath.Clean(raw) == filepath.Clean(c.destination) {
		return svn.NewError(svn.ErrUnsupportedFeature, fmt.Sprintf("Cannot move path '%s' into itself", raw))
	}
	dst, err := c.path(raw)
	if err != nil {
		return err
	}
	var pins []Action
	if c.options.PinExternals {
		pins, err = c.client.workingPins(ctx, raw, "")
		if err != nil {
			return err
		}
	}
	err = c.withLocks(ctx, raw, dst, func() error {
		return c.client.withDatabase(ctx, raw, func(db *wc.Database) error { return c.copy(ctx, db, raw, dst, pins) })
	})
	if err != nil {
		return c.destinationError(err)
	}
	c.client.notify(notify.Notify{Action: notify.ActionCommitAdded, Path: dst})
	if c.move {
		c.client.notify(notify.Notify{Action: notify.ActionCommitDeleted, Path: raw})
	}
	return nil
}

// destinationError names an existing destination that cannot hold the source.
// svn tries again below a destination that exists, and fails there.
func (c *workingCopier) destinationError(err error) error {
	if c.dir || !errors.Is(err, svn.ErrEntryExists) {
		return err
	}
	return notDirectory(c.destination)
}

func notDirectory(name string) error {
	if abs, err := filepath.Abs(name); err == nil {
		name = abs
	}
	return svn.NewError(svn.ErrWCPathNotFound, fmt.Sprintf("Path '%s' is not a directory", name))
}

// expandRepositoryRoot replaces the ^ of a source by the repository root of the destination.
func expandRepositoryRoot(ctx context.Context, source, destination string) (string, error) {
	if !strings.HasPrefix(source, "^/") {
		return source, nil
	}
	db, err := wc.Open(ctx, destination, wc.Options{})
	if err != nil {
		return "", err
	}
	defer func() { _ = db.Close() }()
	return strings.TrimSuffix(db.RepositoryRoot(), "/") + source[1:], nil
}

func (c *workingCopier) path(raw string) (string, error) {
	if !c.dir {
		return c.destination, nil
	}
	abs, err := filepath.Abs(raw)
	if err != nil {
		return "", fmt.Errorf("resolve copy source: %w", err)
	}
	return filepath.Join(c.destination, filepath.Base(abs)), nil
}

// withLocks holds the lock of the destination's parent and, for a move, of the source's.
// Ported from libsvn_client/copy.c: do_wc_to_wc_moves.
func (c *workingCopier) withLocks(ctx context.Context, raw, dst string, operation func() error) error {
	root, directory, err := lockDirectory(ctx, filepath.Dir(dst))
	if errors.Is(err, svn.ErrWCNotWorkingCopy) {
		return operation() // it reports the destination
	}
	if err != nil {
		return err
	}
	directories := []string{directory}
	if c.move {
		absolute, err := filepath.Abs(raw)
		if err != nil {
			return fmt.Errorf("resolve move source: %w", err)
		}
		sourceRoot, source, err := lockDirectory(ctx, filepath.Dir(absolute))
		if err != nil {
			return err
		}
		switch {
		case sourceRoot == root && isWithin(source, directory):
			directories = []string{source}
		case sourceRoot != root || !isWithin(directory, source):
			directories = []string{source, directory}
		}
	}
	for _, directory := range slices.Backward(directories) {
		next := operation
		operation = func() error {
			return c.client.withLock(ctx, directory, false, func(*wc.Database) error { return next() })
		}
	}
	return operation()
}

func isWithin(parent, child string) bool {
	relative, err := filepath.Rel(parent, child)
	return err == nil && filepath.IsLocal(relative)
}

// lockDirectory returns the working copy root of directory and what to lock for a change in it.
func lockDirectory(ctx context.Context, directory string) (string, string, error) {
	db, err := wc.Open(ctx, directory, wc.Options{})
	if err != nil {
		return "", "", err
	}
	defer func() { _ = db.Close() }()
	directory, err = db.LockDirectory(ctx, directory, false)
	return db.RootPath(), directory, err
}

func (c *workingCopier) copy(ctx context.Context, db *wc.Database, raw, dst string, pins []Action) error {
	if c.move {
		return db.MoveWithRevisions(ctx, raw, dst, c.parents, c.options.AllowMixedRevisions, c.client.notify)
	}
	if err := db.CopyWithParents(ctx, raw, dst, c.parents, c.client.notify); err != nil {
		return err
	}
	if len(pins) == 0 {
		return nil
	}
	return c.client.withDatabase(ctx, dst, func(dest *wc.Database) error {
		if err := applyPins(ctx, dest, dst, pins); err != nil || c.options.IgnoreExternals {
			return err
		}
		if err := dest.RefreshExternals(ctx, dst); err != nil {
			return err
		}
		// A WC copy carries directory externals, not file externals.
		return c.client.processExternals(ctx, dest, dst, wc.UpdateOptions{Depth: svn.DepthInfinity}, make(map[string]bool), true)
	})
}

func applyPins(ctx context.Context, db *wc.Database, dst string, pins []Action) error {
	for _, pin := range pins {
		if !filepath.IsLocal(filepath.FromSlash(pin.Path)) {
			return svn.ErrBadFilename
		}
		if err := db.SetProperty(ctx, filepath.Join(dst, filepath.FromSlash(pin.Path)), pin.PropertyName, pin.PropertyValue, false); err != nil {
			return err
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
	if stat, statErr := os.Lstat(destination); statErr == nil && stat.IsDir() {
		name := svnpath.URIBasename(raw)
		if !filepath.IsLocal(name) || name == "." || filepath.Base(name) != name {
			return svn.ErrBadFilename
		}
		destination = filepath.Join(destination, name)
	}
	return client.withLock(ctx, filepath.Dir(destination), false, func(db *wc.Database) error {
		return client.copySnapshot(ctx, db, target, destination, parents, opts)
	})
}

func (client *Client) copySnapshot(ctx context.Context, db *wc.Database, target *resolvedTarget, destination string, parents bool, opts CopyURLOptions) error {
	var pins []Action
	if opts.PinExternals {
		var err error
		pins, err = client.pinnedExternalActions(ctx, target.url, ".", target.revision)
		if err != nil {
			return err
		}
	}
	if err := db.CopyFromRepository(ctx, target.session, destination, target.revision, parents, client.notify); err != nil {
		return err
	}
	if err := applyPins(ctx, db, destination, pins); err != nil || opts.IgnoreExternals {
		return err
	}
	if err := db.RefreshExternals(ctx, destination); err != nil {
		return err
	}
	return client.processExternals(ctx, db, destination, wc.UpdateOptions{Depth: svn.DepthInfinity, Notify: func(n notify.Notify) {
		if n.Action == notify.ActionExternalEnd {
			n.Copied = true
		}
		client.notify(n)
	}}, make(map[string]bool), false)
}

// Move moves a working copy path and schedules the change. The force argument has no effect.
func (client *Client) Move(ctx context.Context, sourcePath, destinationPath string, _ bool) error {
	return client.CopyToWC(ctx, []string{sourcePath}, destinationPath, svn.Revision{}, false, true)
}

// SetProperty sets a property of a working copy path. A nil value deletes it.
func (client *Client) SetProperty(ctx context.Context, targetPath, name string, value []byte, force bool) error {
	return client.EditProperties(ctx, targetPath, svn.DepthEmpty, func(_ string, set SetPropertyFunc) error { return set(name, value, force) })
}

// SetPropertyFunc sets a property of the visited path. A nil value deletes it.
type SetPropertyFunc func(name string, value []byte, force bool) error

// EditProperties visits targetPath and its descendants within depth while it holds the write lock of targetPath.
func (client *Client) EditProperties(ctx context.Context, targetPath string, depth svn.Depth, visit func(path string, set SetPropertyFunc) error) error {
	if visit == nil {
		return svn.NewError(svn.ErrIncorrectParams, "nil target callback")
	}
	return client.withLock(ctx, targetPath, false, func(db *wc.Database) error {
		return client.WalkTargets(ctx, targetPath, svn.Revision{}, depth, func(path string) error {
			return visit(path, func(name string, value []byte, force bool) error {
				return client.setProperty(ctx, db, path, name, value, force)
			})
		})
	})
}

func (client *Client) setProperty(ctx context.Context, db *wc.Database, targetPath, name string, value []byte, force bool) error {
	action := notify.ActionPropertyModified
	if value == nil {
		_, found, err := db.PropGet(ctx, targetPath, name, wc.PropertiesWorking)
		if errors.Is(err, svn.ErrUnversionedResource) {
			err = db.SetProperty(ctx, targetPath, name, nil, force) // Its error names the reason.
		}
		if err != nil {
			return err
		}
		action = notify.ActionPropertyDeleted
		if !found {
			action = notify.ActionPropertyDeletedNonexistent
		}
	}
	if action != notify.ActionPropertyDeletedNonexistent {
		if err := db.SetProperty(ctx, targetPath, name, value, force); err != nil {
			return err
		}
	}
	client.notify(notify.Notify{Action: action, Path: targetPath, PropertyName: name})
	return nil
}

// SetChangelist assigns a file to a changelist. An empty name removes it from its changelist.
func (client *Client) SetChangelist(ctx context.Context, targetPath, changelist string) error {
	return client.withDatabase(ctx, targetPath, func(db *wc.Database) error {
		info, err := db.Info(ctx, targetPath)
		if err != nil {
			return err
		}
		if info.Kind == svn.NodeDir {
			client.notify(notify.Notify{Action: notify.ActionSkip, Path: targetPath})
			return nil
		}
		if info.Changelist == changelist {
			return nil
		}
		if err := db.SetChangelist(ctx, targetPath, changelist); err != nil {
			return err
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

// Revert undoes local changes.
func (client *Client) Revert(ctx context.Context, targetPath string, options wc.RevertOptions) error {
	return client.withLock(ctx, targetPath, true, func(database *wc.Database) error { return database.Revert(ctx, targetPath, options) })
}

// Resolve marks the conflicts of targetPath as resolved.
func (client *Client) Resolve(ctx context.Context, targetPath string) error {
	return client.withDatabase(ctx, targetPath, func(database *wc.Database) error {
		return withResolveLock(ctx, database, targetPath, func() error { return database.Resolve(ctx, targetPath) })
	})
}

// ResolveWithChoice resolves the conflicts of targetPath with choice.
func (client *Client) ResolveWithChoice(ctx context.Context, targetPath string, choice wc.ConflictChoice) error {
	return client.withDatabase(ctx, targetPath, func(database *wc.Database) error {
		return withResolveLock(ctx, database, targetPath, func() error { return database.ResolveWithChoice(ctx, targetPath, choice) })
	})
}

// withResolveLock holds the write lock that resolving targetPath needs, none without a conflict.
// shortcut: a tree conflict locks the whole working copy, port svn_wc__required_lock_for_resolve if that refuses too much.
func withResolveLock(ctx context.Context, database *wc.Database, targetPath string, operation func() error) error {
	info, err := database.InfoIncludingConflicts(ctx, targetPath)
	if err != nil {
		return err
	}
	switch {
	case info.Conflict == nil:
		return nil // Not operation: another client may record a conflict now, and nothing is locked.
	case conflictDescription(info).Tree:
		targetPath = database.RootPath()
	}
	return database.WithLock(ctx, targetPath, false, operation)
}

// Cleanup finishes interrupted work, releases stale locks and removes unused pristine texts.
func (client *Client) Cleanup(ctx context.Context, targetPath string) error {
	return client.CleanupWithOptions(ctx, targetPath, wc.CleanupOptions{VacuumPristines: true})
}

// CleanupWithOptions cleans up the working copy of targetPath as options select.
func (client *Client) CleanupWithOptions(ctx context.Context, targetPath string, options wc.CleanupOptions) (result error) {
	if client == nil {
		return svn.ErrIncorrectParams
	}
	options.Target = targetPath
	database, err := wc.Open(ctx, targetPath, wc.Options{Writable: true, Callbacks: client.Callbacks})
	if errors.Is(err, svn.ErrWCNotWorkingCopy) {
		return notWorkingCopyDirectory(targetPath)
	}
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := database.Close(); closeErr != nil {
			result = errors.Join(result, closeErr)
		}
	}()
	return database.CleanupWithOptions(ctx, options)
}

// notWorkingCopyDirectory is the error of libsvn_wc/cleanup.c: can_be_cleaned.
func notWorkingCopyDirectory(targetPath string) error {
	absolute, err := filepath.Abs(targetPath)
	if err != nil {
		return fmt.Errorf("resolve working copy path: %w", err)
	}
	if _, err = os.Lstat(absolute); errors.Is(err, os.ErrNotExist) {
		return svn.NewError(svn.ErrAPRNoEnt, fmt.Sprintf("'%s' does not exist", absolute))
	}
	return svn.NewError(svn.ErrWCNotWorkingCopy, fmt.Sprintf("'%s' is not a working copy directory", absolute))
}

func (client *Client) withDatabase(ctx context.Context, targetPath string, operation func(*wc.Database) error) error {
	database, err := wc.Open(ctx, targetPath, wc.Options{Writable: true, Callbacks: client.Callbacks})
	if err != nil {
		return err
	}
	defer func() { _ = database.Close() }()
	return operation(database)
}

// withLock is withDatabase with the write lock for a change of targetPath, see wc.Database.LockDirectory.
func (client *Client) withLock(ctx context.Context, targetPath string, anchor bool, operation func(*wc.Database) error) error {
	return client.withDatabase(ctx, targetPath, func(database *wc.Database) error {
		return database.WithLock(ctx, targetPath, anchor, func() error { return operation(database) })
	})
}
