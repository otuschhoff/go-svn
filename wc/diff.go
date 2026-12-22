package wc

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"

	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
)

// Difference compares a versioned node's base and working properties and contents.
// The content readers are only valid during the callback and are nil for directories.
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

// DiffCallback receives one difference and may stop the walk by returning an error.
type DiffCallback func(context.Context, *Difference) error

// Diff reports local changes under targetPath in working copy path order.
func (database *Database) Diff(ctx context.Context, targetPath string, depth svn.Depth, callback DiffCallback) error {
	return database.diff(ctx, targetPath, depth, nil, callback)
}

func (status *Status) hasDiff() bool {
	if status.NodeStatus == StatusUnversioned || status.NodeStatus == StatusIgnored || status.NodeStatus == StatusExternal {
		return false
	}
	return status.Conflicted || status.Copied || status.NodeStatus != StatusNormal || status.PropertyStatus != StatusNormal
}

func (database *Database) diff(ctx context.Context, targetPath string, depth svn.Depth, selectNode func(*Status, *Info) (bool, error), callback DiffCallback) error {
	return database.Status(ctx, targetPath, StatusOptions{Depth: depth, Verbose: true}, func(status *Status) error {
		if !status.hasDiff() {
			return nil
		}
		info, err := database.InfoIncludingConflicts(ctx, status.Path)
		if err != nil {
			return err
		}
		if selectNode != nil {
			if ok, selectNodeErr := selectNode(status, info); !ok || selectNodeErr != nil {
				return selectNodeErr
			}
		}
		difference := &Difference{
			Path: info.Path, RelativePath: info.RelativePath, Kind: info.Kind, Status: status,
			BaseProperties: info.BaseProperties.Clone(), WorkingProperties: info.WorkingProperties.Clone(),
			CopyFromPath: info.CopyFromPath, CopyFromRevision: info.CopyFromRevision,
		}
		if info.Kind != svn.NodeFile && info.Kind != svn.NodeSymlink {
			return callback(ctx, difference)
		}
		return database.diffFile(ctx, info, difference, callback)
	})
}

func (database *Database) diffBaseChecksum(ctx context.Context, info *Info) (*svn.Checksum, error) {
	if info.Schedule == ScheduleAdd && !info.Copied {
		return nil, nil
	}
	if info.Schedule != ScheduleReplace || info.Copied {
		return info.Checksum, nil
	}
	base, err := database.readNode(ctx, "NODES_BASE", info.RelativePath)
	if err != nil {
		return nil, err
	}
	if base.checksum == "" {
		return info.Checksum, nil
	}
	checksum, err := svn.ParseChecksum(base.checksum)
	if err != nil {
		return nil, errctx.Wrap("parse diff base checksum", err)
	}
	return &checksum, nil
}

func (database *Database) diffFile(ctx context.Context, info *Info, difference *Difference, callback DiffCallback) error {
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
		checksumCopy := *checksum
		difference.BaseChecksum = &checksumCopy
		difference.Base = base
	} else {
		difference.Base = bytes.NewReader(nil)
	}
	if info.Schedule != ScheduleDelete {
		working, err = openWorkingContents(info)
		difference.Working = working
	} else {
		difference.Working = bytes.NewReader(nil)
	}
	if err == nil {
		err = callback(ctx, difference)
	}
	if working != nil {
		if closeErr := working.Close(); err == nil {
			err = closeErr
		}
	}
	if base != nil {
		if closeErr := base.Close(); err == nil {
			err = closeErr
		}
	}
	return err
}

func openWorkingContents(info *Info) (io.ReadCloser, error) {
	if len(info.WorkingProperties[props.Special]) != 0 {
		target, err := os.Readlink(info.Path)
		if err != nil {
			return nil, errctx.Wrap("read working symlink", err)
		}
		return io.NopCloser(bytes.NewReader(props.EncodeSpecial(target))), nil
	}
	file, err := os.Open(filepath.Clean(info.Path))
	if err != nil {
		return nil, errctx.Wrap("open working file", err)
	}
	return file, nil
}
