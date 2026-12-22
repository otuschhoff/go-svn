package client

import (
	"context"
	"fmt"

	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	"github.com/otuschhoff/go-svn/wc"
)

// ConflictDescription identifies a conflicted working-copy node and its conflict files and tree changes.
type ConflictDescription struct {
	Path               string
	Kind               svn.NodeKind
	Text               bool
	Property           bool
	Tree               bool
	BasePath           string
	MinePath           string
	TheirsPath         string
	PropertyRejectPath string
	LocalChange        string
	IncomingChange     string
}

// ConflictResolver chooses how to resolve one conflict, or returns wc.ConflictPostpone to leave it unchanged.
type ConflictResolver func(context.Context, ConflictDescription) (wc.ConflictChoice, error)

// DescribeConflict returns the conflict at targetPath, or nil if the node is not conflicted.
func (client *Client) DescribeConflict(ctx context.Context, targetPath string) (*ConflictDescription, error) {
	database, err := wc.Open(ctx, targetPath, wc.Options{})
	if err != nil {
		return nil, errctx.Wrap("open working copy for conflict inspection", err)
	}
	defer func() { _ = database.Close() }()
	info, err := database.InfoIncludingConflicts(ctx, targetPath)
	if err != nil {
		return nil, errctx.Wrap("read conflict details", err)
	}
	if info.Conflict == nil {
		return nil, nil
	}
	description := conflictDescription(info)
	return &description, nil
}

// DescribeConflicts lists conflicts at and below targetPath within the requested depth.
func (client *Client) DescribeConflicts(ctx context.Context, targetPath string, depth svn.Depth) ([]ConflictDescription, error) {
	database, err := wc.Open(ctx, targetPath, wc.Options{})
	if err != nil {
		return nil, errctx.Wrap("open working copy for conflict inspection", err)
	}
	defer func() { _ = database.Close() }()
	var result []ConflictDescription
	err = database.Status(ctx, targetPath, wc.StatusOptions{Depth: depth}, func(status *wc.Status) error {
		if !status.Conflicted && !status.TreeConflicted {
			return nil
		}
		info, infoErr := database.InfoIncludingConflicts(ctx, status.Path)
		if infoErr != nil {
			return errctx.Wrap("read conflict details", infoErr)
		}
		if info.Conflict != nil {
			result = append(result, conflictDescription(info))
		}
		return nil
	})
	return result, errctx.Wrap("scan working copy for conflicts", err)
}

// ResolveConflict applies the resolver's choice if targetPath is conflicted.
func (client *Client) ResolveConflict(ctx context.Context, targetPath string, resolver ConflictResolver) error {
	if resolver == nil {
		return fmt.Errorf("%w: nil conflict resolver", svn.ErrIncorrectParams)
	}
	description, err := client.DescribeConflict(ctx, targetPath)
	if err != nil || description == nil {
		return err
	}
	choice, err := resolver(ctx, *description)
	if err != nil {
		return err
	}
	if choice == wc.ConflictPostpone {
		return nil
	}
	return client.ResolveWithChoice(ctx, targetPath, choice)
}

// ResolveConflicts resolves conflicts within depth and notifies the client for each resolution.
func (client *Client) ResolveConflicts(ctx context.Context, targetPath string, depth svn.Depth, resolver ConflictResolver) error {
	if resolver == nil {
		return fmt.Errorf("%w: nil conflict resolver", svn.ErrIncorrectParams)
	}
	descriptions, err := client.DescribeConflicts(ctx, targetPath, depth)
	if err != nil {
		return err
	}
	for _, description := range descriptions {
		choice, err := resolver(ctx, description)
		if err != nil {
			return err
		}
		if choice == wc.ConflictPostpone {
			continue
		}
		if err := client.ResolveWithChoice(ctx, description.Path, choice); err != nil {
			return err
		}
		client.notifyResolved(description, choice)
	}
	return nil
}

func (client *Client) notifyResolved(description ConflictDescription, choice wc.ConflictChoice) {
	action := notify.ActionResolved
	if description.Tree && (choice == wc.ConflictMineConflict || choice == wc.ConflictWorking) {
		if description.LocalChange == "moved-away" && choice == wc.ConflictWorking {
			client.notify(notify.Notify{Action: notify.ActionMoveBroken, Path: description.Path, Kind: description.Kind})
		}
		action = notify.ActionResolvedTree
	}
	client.notify(notify.Notify{Action: action, Path: description.Path, Kind: description.Kind})
}

func conflictDescription(info *wc.Info) ConflictDescription {
	conflict := info.Conflict
	return ConflictDescription{
		Path: info.Path, Kind: info.Kind, Text: conflict.Text, Property: conflict.Property, Tree: conflict.Tree,
		BasePath: conflict.OldPath, MinePath: conflict.WorkingPath, TheirsPath: conflict.NewPath,
		PropertyRejectPath: conflict.PropertyPath, LocalChange: conflict.TreeReason, IncomingChange: conflict.TreeAction,
	}
}
