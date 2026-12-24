package client

import (
	"context"

	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	"github.com/otuschhoff/go-svn/wc"
)

// ConflictDescription describes the conflicts recorded for one path.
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

// ConflictResolver chooses how to resolve a conflict.
type ConflictResolver func(context.Context, ConflictDescription) (wc.ConflictChoice, error)

// DescribeConflict returns the conflict of targetPath, or nil if there is none.
func (client *Client) DescribeConflict(ctx context.Context, targetPath string) (*ConflictDescription, error) {
	database, err := wc.Open(ctx, targetPath, wc.Options{})
	if err != nil {
		return nil, err
	}
	defer func() { _ = database.Close() }()
	info, err := database.InfoIncludingConflicts(ctx, targetPath)
	if err != nil {
		return nil, err
	}
	if info.Conflict == nil {
		return nil, nil
	}
	description := conflictDescription(info)
	return &description, nil
}

// DescribeConflicts returns the conflicts at targetPath and below it to depth.
func (client *Client) DescribeConflicts(ctx context.Context, targetPath string, depth svn.Depth) ([]ConflictDescription, error) {
	database, err := wc.Open(ctx, targetPath, wc.Options{})
	if err != nil {
		return nil, err
	}
	defer func() { _ = database.Close() }()
	var result []ConflictDescription
	err = database.Status(ctx, targetPath, wc.StatusOptions{Depth: depth}, func(status *wc.Status) error {
		if !status.Conflicted && !status.TreeConflicted {
			return nil
		}
		info, infoErr := database.InfoIncludingConflicts(ctx, status.Path)
		if infoErr != nil {
			return infoErr
		}
		if info.Conflict != nil {
			result = append(result, conflictDescription(info))
		}
		return nil
	})
	return result, err
}

// ResolveConflict resolves the conflict of targetPath, if any, with the choice of resolver.
func (client *Client) ResolveConflict(ctx context.Context, targetPath string, resolver ConflictResolver) error {
	if resolver == nil {
		return svn.NewError(svn.ErrIncorrectParams, "nil conflict resolver")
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

// ResolveConflicts resolves the conflicts at targetPath and below it to depth with the choices of resolver.
func (client *Client) ResolveConflicts(ctx context.Context, targetPath string, depth svn.Depth, resolver ConflictResolver) error {
	if resolver == nil {
		return svn.NewError(svn.ErrIncorrectParams, "nil conflict resolver")
	}
	descriptions, err := client.DescribeConflicts(ctx, targetPath, depth)
	if err != nil {
		return err
	}
	for _, description := range descriptions {
		if err = client.resolveDescription(ctx, description, resolver); err != nil {
			return err
		}
	}
	return nil
}

const conflictLocalMovedAway = "moved-away"

func (client *Client) resolveDescription(ctx context.Context, description ConflictDescription, resolver ConflictResolver) error {
	choice, err := resolver(ctx, description)
	if err != nil || choice == wc.ConflictPostpone {
		return err
	}
	if err = client.ResolveWithChoice(ctx, description.Path, choice); err != nil {
		return err
	}
	report := func(action notify.Action) {
		client.notify(notify.Notify{Action: action, Path: description.Path, Kind: description.Kind})
	}
	if description.Tree {
		if description.LocalChange == conflictLocalMovedAway && choice == wc.ConflictWorking {
			report(notify.ActionMoveBroken)
		}
		report(notify.ActionResolvedTree)
		return nil
	}
	if description.Text {
		report(notify.ActionResolvedText)
	}
	if description.Property {
		report(notify.ActionResolved)
	}
	return nil
}

func conflictDescription(info *wc.Info) ConflictDescription {
	conflict := info.Conflict
	return ConflictDescription{
		Path: info.Path, Kind: info.Kind, Text: conflict.Text, Property: conflict.Property, Tree: conflict.Tree,
		BasePath: conflict.OldPath, MinePath: conflict.WorkingPath, TheirsPath: conflict.NewPath,
		PropertyRejectPath: conflict.PropertyPath, LocalChange: conflict.TreeReason, IncomingChange: conflict.TreeAction,
	}
}
