package client

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
	"github.com/otuschhoff/go-svn/wc"
)

func (client *Client) Add(ctx context.Context, targetPath string, options wc.AddOptions) error {
	options.Notify = client.combineNotify(options.Notify)
	anchor := targetPath
	if stat, err := os.Lstat(targetPath); err == nil && stat.Mode()&os.ModeSymlink != 0 {
		anchor = filepath.Dir(targetPath)
	}
	return client.withDatabase(ctx, anchor, func(database *wc.Database) error { return database.Add(ctx, targetPath, options) })
}

func (client *Client) Mkdir(ctx context.Context, targetPath string, parents bool) error {
	return client.withDatabase(ctx, targetPath, func(database *wc.Database) error {
		return database.MkdirWithNotify(ctx, targetPath, parents, client.notify)
	})
}

func (client *Client) Delete(ctx context.Context, targetPath string, options wc.DeleteOptions) error {
	return client.withDatabase(ctx, targetPath, func(database *wc.Database) error {
		return database.DeleteWithNotify(ctx, targetPath, options, client.notify)
	})
}

func (client *Client) Copy(ctx context.Context, sourcePath, destinationPath string) error {
	return client.CopyToWC(ctx, []string{sourcePath}, destinationPath, svn.Revision{}, false, false)
}

// CopyToWC schedules copies (or local moves) into a single working destination.
func (client *Client) CopyToWC(ctx context.Context, sources []string, destination string, revision svn.Revision, parents, move bool) error {
	return client.CopyToWCWithOptions(ctx, sources, destination, revision, parents, move, CopyURLOptions{})
}

func (client *Client) CopyToWCWithOptions(ctx context.Context, sources []string, destination string, revision svn.Revision, parents, move bool, opts CopyURLOptions) error {
	stat, err := os.Lstat(destination)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	dir := stat != nil && stat.IsDir()
	if len(sources) == 0 {
		return svn.ErrIllegalTarget
	}
	if len(sources) > 1 && !dir {
		if !parents || stat != nil {
			return svn.NewError(svn.ErrWCNotDirectory, fmt.Sprintf("Path '%s' is not a directory", destination))
		}
		if err := client.Mkdir(ctx, destination, true); err != nil {
			return err
		}
		dir = true
	}
	for _, source := range sources {
		if strings.HasPrefix(source, "^/") {
			db, err := wc.Open(ctx, destination, wc.Options{})
			if err != nil {
				return err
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
			if copyURLToWCErr := client.copyURLToWC(ctx, source, destination, revision, parents, opts); copyURLToWCErr != nil {
				return copyURLToWCErr
			}
			continue
		}
		dst := destination
		if move && filepath.Clean(raw) == filepath.Clean(destination) {
			return svn.NewError(svn.ErrUnsupportedFeature, fmt.Sprintf("Cannot move path '%s' into itself", raw))
		}
		if dir {
			abs, err := filepath.Abs(raw)
			if err != nil {
				return err
			}
			dst = filepath.Join(destination, filepath.Base(abs))
		}
		var pins []Action
		if opts.PinExternals {
			pins, err = client.workingPins(ctx, raw, "")
			if err != nil {
				return err
			}
		}
		err = client.withDatabase(ctx, raw, func(db *wc.Database) error {
			if move {
				return db.MoveWithRevisions(ctx, raw, dst, parents, opts.AllowMixedRevisions, client.notify)
			}
			if err := db.CopyWithParents(ctx, raw, dst, parents, client.notify); err != nil {
				return err
			}
			if len(pins) == 0 {
				return nil
			}
			return client.withDatabase(ctx, dst, func(dest *wc.Database) error {
				if applyPinsErr := applyPins(ctx, dest, dst, pins); applyPinsErr != nil || opts.IgnoreExternals {
					return applyPinsErr
				}
				if err := dest.RefreshExternals(ctx, dst); err != nil {
					return err
				}
				// A WC copy carries directory externals, not file externals.
				return client.processExternals(ctx, dest, dst, wc.UpdateOptions{Depth: svn.DepthInfinity}, make(map[string]bool), true)
			})
		})
		if err != nil {
			return err
		}
		client.notify(notify.Notify{Action: notify.ActionCommitAdded, Path: dst})
		if move {
			client.notify(notify.Notify{Action: notify.ActionCommitDeleted, Path: raw})
		}
	}
	return nil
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
	})
}

func (client *Client) Move(ctx context.Context, sourcePath, destinationPath string, force bool) error {
	return client.CopyToWC(ctx, []string{sourcePath}, destinationPath, svn.Revision{}, false, true)
}

func (client *Client) SetProperty(ctx context.Context, targetPath, name string, value []byte, force bool) error {
	action := notify.ActionPropertyModified
	err := client.withDatabase(ctx, targetPath, func(db *wc.Database) error {
		if value == nil {
			_, found, err := db.PropGet(ctx, targetPath, name, wc.PropertiesWorking)
			if err != nil {
				return err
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

func (client *Client) Revert(ctx context.Context, targetPath string, options wc.RevertOptions) error {
	return client.withDatabase(ctx, targetPath, func(database *wc.Database) error { return database.Revert(ctx, targetPath, options) })
}

func (client *Client) Resolve(ctx context.Context, targetPath string) error {
	return client.withDatabase(ctx, targetPath, func(database *wc.Database) error { return database.Resolve(ctx, targetPath) })
}

func (client *Client) ResolveWithChoice(ctx context.Context, targetPath string, choice wc.ConflictChoice) error {
	return client.withDatabase(ctx, targetPath, func(database *wc.Database) error {
		return database.ResolveWithChoice(ctx, targetPath, choice)
	})
}

func (client *Client) Cleanup(ctx context.Context, targetPath string) error {
	return client.CleanupWithOptions(ctx, targetPath, wc.CleanupOptions{VacuumPristines: true})
}

func (client *Client) CleanupWithOptions(ctx context.Context, targetPath string, options wc.CleanupOptions) error {
	options.Target = targetPath
	return client.withDatabase(ctx, targetPath, func(database *wc.Database) error { return database.CleanupWithOptions(ctx, options) })
}

func (client *Client) withDatabase(ctx context.Context, targetPath string, operation func(*wc.Database) error) error {
	database, err := wc.Open(ctx, targetPath, wc.Options{Writable: true, Callbacks: client.Callbacks})
	if err != nil {
		return err
	}
	defer database.Close()
	return operation(database)
}
