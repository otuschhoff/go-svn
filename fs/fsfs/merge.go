package fsfs

import (
	"context"
	"fmt"
	"path"

	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/svn"
)

func (transaction *Transaction) mergeYoungest(ctx context.Context, youngest svn.Revnum) error {
	parents := changedParents(transaction.changes)
	for revision := transaction.base + 1; revision <= youngest; revision++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		// mergeYoungest runs under db/write-lock immediately after readCurrent
		// observed youngest, so revisions <= youngest are already known valid.
		rootValue, err := transaction.filesystem.revisionRootChecked(ctx, revision)
		if err != nil {
			return err
		}
		upstream, err := rootValue.PathsChanged(ctx)
		if err != nil {
			return err
		}
		for name, change := range upstream {
			if conflict := conflictPath(transaction.changes, parents, name, change); conflict != "" {
				return svn.NewError(svn.ErrFSConflict, fmt.Sprintf("Conflict at '%s'", conflict))
			}
		}
	}
	latest, err := transaction.filesystem.revisionRootChecked(ctx, youngest)
	if err != nil {
		return err
	}
	if err := mergeTxnNode(ctx, transaction.root.node, latest, latest.root, "/", 0); err != nil {
		return err
	}
	transaction.base = youngest
	return nil
}

// Changes are keyed by canonical absolute paths. Index proper ancestors once
// so an upstream deletion can find local descendants without a subtree scan.
func changedParents(changes map[string]fsapi.PathChange) map[string]bool {
	parents := make(map[string]bool)
	for name := range changes {
		for name != "/" {
			name = path.Dir(name)
			if parents[name] {
				break
			}
			parents[name] = true
		}
	}
	return parents
}

func conflictPath(changes map[string]fsapi.PathChange, parents map[string]bool, name string, upstream fsapi.PathChange) string {
	if parents[name] && (upstream.Kind == fsapi.ChangeDelete || upstream.Kind == fsapi.ChangeReplace) {
		return name
	}
	if local, ok := changes[name]; ok {
		if local.Kind != fsapi.ChangeModify || upstream.Kind != fsapi.ChangeModify ||
			local.TextModified && upstream.TextModified || local.PropsModified && upstream.PropsModified {
			return name
		}
	}
	for name != "/" {
		name = path.Dir(name)
		switch changes[name].Kind {
		case fsapi.ChangeAdd, fsapi.ChangeDelete, fsapi.ChangeReplace:
			return name
		case fsapi.ChangeModify, fsapi.ChangeReset:
			continue
		}
	}
	return ""
}

func mergeTxnNode(ctx context.Context, node *txnNode, latest *Root, latestNode NodeRevision, nodePath string, depth int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if depth > maxTxnTreeDepth {
		return svn.NewError(svn.ErrFSCorrupt, "transaction merge directory nesting exceeds maximum depth")
	}
	if node.kind != latestNode.Kind {
		return svn.NewError(svn.ErrFSConflict, "node kind changed at "+nodePath)
	}
	if node.kind == svn.NodeDir {
		if err := node.loadChildren(ctx); err != nil {
			return err
		}
		entries, err := latest.directoryEntries(ctx, latestNode)
		if err != nil {
			return err
		}
		if err := mergeTxnChildren(ctx, node, latest, entries, nodePath, depth); err != nil {
			return err
		}
	}
	if !node.newNode {
		node.base, node.baseNode, node.basePath = latest, latestNode, nodePath
		// If upstream modified properties on this node (permitted when our txn
		// modified only text or children), drop any cached pre-merge properties
		// so subsequent NodeProps calls reload from the merged baseNode.
		if !node.propsModified {
			node.propsReady = false
			node.properties = nil
		}
	}
	return nil
}

func mergeTxnChildren(ctx context.Context, node *txnNode, latest *Root, entries map[string]directoryEntry, nodePath string, depth int) error {
	ancestor, err := node.base.directoryEntries(ctx, node.baseNode)
	if err != nil {
		return err
	}
	// tree.c:merge leaves the target alone when the source ID is unchanged.
	for name := range ancestor {
		if _, exists := entries[name]; !exists {
			delete(node.children, name)
		}
	}
	for name, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if old, exists := ancestor[name]; exists && entry.id == old.id {
			continue
		}
		childPath := path.Join(nodePath, name)
		if child := node.children[name]; child != nil && child.dirty {
			latestChild, readErr := latest.filesystem.readNode(ctx, entry.id)
			if readErr != nil {
				return readErr
			}
			if err := mergeTxnNode(ctx, child, latest, latestChild, childPath, depth+1); err != nil {
				return err
			}
			continue
		}
		node.children[name] = newTxnNode(latest, childPath, NodeRevision{ID: entry.id, Kind: entry.kind})
		node.children[name].lazy = true
	}
	return nil
}
