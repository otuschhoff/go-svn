package fsfs

import (
	"context"
	"fmt"
	"path"

	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/svn"
)

func (transaction *Transaction) mergeYoungest(ctx context.Context, youngest svn.Revnum) error {
	if !transaction.root.node.dirty && len(transaction.changes) == 0 {
		latest, err := transaction.filesystem.revisionRootChecked(ctx, youngest)
		if err != nil {
			return err
		}
		*transaction.root.node = *newTxnNode(latest, "/", latest.root)
		transaction.base = youngest
		return nil
	}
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
				return mergeConflictError(conflict)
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

func mergeConflictError(nodePath string) error {
	return svn.NewError(svn.ErrFSConflict, fmt.Sprintf("Conflict at '%s'", nodePath))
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
	// Apache Subversion 1.15.0 libsvn_fs_fs/tree.c:merge + compare_dir_structure
	// (Issues #418, #2751): directory property changes require an unchanged
	// direct child set (no additions, deletions, or replacements).
	if name != "/" && (upstream.Kind == fsapi.ChangeAdd || upstream.Kind == fsapi.ChangeDelete || upstream.Kind == fsapi.ChangeReplace) {
		parentDir := path.Dir(name)
		if parentChange, ok := changes[parentDir]; ok && parentChange.Kind == fsapi.ChangeModify && parentChange.PropsModified {
			return parentDir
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
		return mergeConflictError(nodePath)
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

func dirStructureChanged(ancestor, latest map[string]directoryEntry) bool {
	if len(ancestor) != len(latest) {
		return true
	}
	for name, old := range ancestor {
		cur, ok := latest[name]
		if !ok || cur.id.Node != old.id.Node || cur.id.Copy != old.id.Copy {
			return true
		}
	}
	return false
}

func mergeTxnChildren(ctx context.Context, node *txnNode, latest *Root, entries map[string]directoryEntry, nodePath string, depth int) error {
	ancestor, err := node.base.directoryEntries(ctx, node.baseNode)
	if err != nil {
		return err
	}
	if node.propsModified && dirStructureChanged(ancestor, entries) {
		return mergeConflictError(nodePath)
	}
	if err := pruneUpstreamDeletedChildren(node, ancestor, entries, nodePath); err != nil {
		return err
	}
	for name, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := applyUpstreamChildEntry(ctx, node, ancestor, latest, name, entry, nodePath, depth); err != nil {
			return err
		}
	}
	return nil
}

func pruneUpstreamDeletedChildren(node *txnNode, ancestor, entries map[string]directoryEntry, nodePath string) error {
	for name := range ancestor {
		if _, exists := entries[name]; exists {
			continue
		}
		child := node.children[name]
		if child == nil || child.dirty || child.newNode {
			return mergeConflictError(path.Join(nodePath, name))
		}
		delete(node.children, name)
	}
	return nil
}

func applyUpstreamChildEntry(
	ctx context.Context,
	node *txnNode,
	ancestor map[string]directoryEntry,
	latest *Root,
	name string,
	entry directoryEntry,
	nodePath string,
	depth int,
) error {
	old, exists := ancestor[name]
	// tree.c:merge leaves the target alone when the source ID is unchanged.
	if exists && entry.id == old.id {
		return nil
	}
	childPath := path.Join(nodePath, name)
	if !exists {
		if node.children[name] != nil {
			return mergeConflictError(childPath)
		}
		node.children[name] = newLazyMergedChild(latest, childPath, entry)
		return nil
	}
	if child := node.children[name]; child != nil && child.dirty {
		return mergeModifiedChild(ctx, child, old, entry, latest, childPath, depth+1)
	}
	node.children[name] = newLazyMergedChild(latest, childPath, entry)
	return nil
}

func newLazyMergedChild(latest *Root, childPath string, entry directoryEntry) *txnNode {
	n := newTxnNode(latest, childPath, NodeRevision{ID: entry.id, Kind: entry.kind})
	n.lazy = true
	return n
}

func mergeModifiedChild(ctx context.Context, child *txnNode, old, entry directoryEntry, latest *Root, childPath string, depth int) error {
	if child.newNode || entry.kind != child.kind ||
		old.id.Node != entry.id.Node || old.id.Copy != entry.id.Copy || child.baseNode.ID.Node != old.id.Node {
		return mergeConflictError(childPath)
	}
	latestChild, err := latest.filesystem.readNode(ctx, entry.id)
	if err != nil {
		return err
	}
	return mergeTxnNode(ctx, child, latest, latestChild, childPath, depth)
}
