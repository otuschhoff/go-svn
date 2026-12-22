package wc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
)

// Difference compares a node's base and working properties and contents.
// Base and Working are nil for directories and valid only during the callback.
type Difference struct {
	Path              string
	RelativePath      string
	Kind              svn.NodeKind
	Status            *Status
	Base              io.Reader
	BaseChecksum      *svn.Checksum
	Working           io.Reader
	BaseProperties    svn.Props
	WorkingProperties svn.Props
	CopyFromPath      string
	CopyFromRevision  svn.Revnum
}

// DiffCallback receives one difference. Returning an error stops the walk.
type DiffCallback func(context.Context, *Difference) error

// Diff reports local changes under targetPath in working copy path order.
func (database *Database) Diff(ctx context.Context, targetPath string, depth svn.Depth, callback DiffCallback) error {
	return database.diff(ctx, targetPath, depth, nil, callback)
}

func (database *Database) diff(ctx context.Context, targetPath string, depth svn.Depth, selectNode func(*Status, *Info) (bool, error), callback DiffCallback) error {
	return database.Status(ctx, targetPath, StatusOptions{Depth: depth, Verbose: true}, func(status *Status) error {
		if !status.Conflicted && !status.Copied && status.NodeStatus == StatusNormal && status.PropertyStatus == StatusNormal {
			return nil
		}
		if status.NodeStatus == StatusUnversioned || status.NodeStatus == StatusIgnored || status.NodeStatus == StatusExternal {
			return nil
		}
		info, err := database.InfoIncludingConflicts(ctx, status.Path)
		if err != nil {
			return err
		}
		if selectNode != nil {
			if ok, selectErr := selectNode(status, info); !ok || selectErr != nil {
				return selectErr
			}
		}
		return database.diffNode(ctx, status, info, callback)
	})
}

func (database *Database) diffBaseChecksum(ctx context.Context, info *Info) (*svn.Checksum, error) {
	var replacedChecksum string
	if info.Schedule == ScheduleReplace && !info.Copied {
		base, err := database.readNode(ctx, "NODES_BASE", info.RelativePath)
		if err != nil {
			return nil, err
		}
		replacedChecksum = base.checksum
	}
	if replacedChecksum != "" {
		checksum, err := svn.ParseChecksum(replacedChecksum)
		if err != nil {
			return nil, err
		}
		return &checksum, nil
	}
	if info.Checksum == nil || (info.Schedule == ScheduleAdd && !info.Copied) {
		return nil, nil
	}
	return new(*info.Checksum), nil
}

func (database *Database) diffNode(ctx context.Context, status *Status, info *Info, callback DiffCallback) error {
	difference := &Difference{
		Path: info.Path, RelativePath: info.RelativePath, Kind: info.Kind, Status: status,
		BaseProperties: info.BaseProperties.Clone(), WorkingProperties: info.WorkingProperties.Clone(),
		CopyFromPath: info.CopyFromPath, CopyFromRevision: info.CopyFromRevision,
	}
	if info.Kind != svn.NodeFile && info.Kind != svn.NodeSymlink {
		return callback(ctx, difference)
	}
	checksum, err := database.diffBaseChecksum(ctx, info)
	if err != nil {
		return err
	}
	var base, working io.ReadCloser
	if checksum != nil {
		base, err = database.OpenPristine(ctx, *checksum)
		if err != nil {
			return err
		}
		difference.BaseChecksum = checksum
		difference.Base = base
	} else {
		difference.Base = bytes.NewReader(nil)
	}
	if info.Schedule == ScheduleDelete {
		difference.Working = bytes.NewReader(nil)
	} else {
		working, err = openWorkingContents(info)
		difference.Working = working
	}
	if err == nil {
		err = callback(ctx, difference)
	}
	for _, contents := range [...]io.ReadCloser{working, base} {
		if contents == nil {
			continue
		}
		if closeErr := contents.Close(); err == nil {
			err = closeErr
		}
	}
	return err
}

func openWorkingContents(info *Info) (io.ReadCloser, error) {
	if len(info.WorkingProperties[props.Special]) != 0 {
		target, err := os.Readlink(info.Path)
		if err != nil {
			return nil, workingContentsError(info.Path, err)
		}
		return io.NopCloser(bytes.NewReader(props.EncodeSpecial(target))), nil
	}
	file, err := os.Open(filepath.Clean(info.Path))
	if err != nil {
		return nil, workingContentsError(info.Path, err)
	}
	return file, nil
}

func workingContentsError(path string, err error) error {
	// Path errors already include the operation and path in CLI diagnostics.
	if _, ok := errors.AsType[*os.PathError](err); ok {
		return err
	}
	return fmt.Errorf("read working contents %q: %w", path, err)
}
