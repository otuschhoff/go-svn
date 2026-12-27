package wc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

// cropNode is a BASE node and the state of the layer above it.
type cropNode struct {
	relpath, kind, presence, current, movedTo string
	depth                                     svn.Depth
	changed                                   bool // a layer above BASE exists
}

// cropper plans what a smaller sticky depth removes. Ported from libsvn_wc/crop.c.
type cropper struct {
	database *Database
	nodes    []cropNode            // the target and everything below it, parents first
	children map[string][]cropNode // by parent
	kept     map[string]bool       // nodes with local modifications in or below them
	depths   map[string]svn.Depth  // directories that get a smaller depth
	removed  []string              // the topmost nodes that go away
	excluded string                // the one of them that stays as an excluded node
	notified []string
}

// CropDepth removes the nodes below targetPath that a sticky depth leaves out. It needs no server. Local
// modifications stay, together with the directories above them.
func (database *Database) CropDepth(ctx context.Context, targetPath string, depth svn.Depth, receive notify.Func) error {
	return database.cropDepth(ctx, targetPath, depth, receive, nil)
}

// cropDepth does not count the files that removed externals left behind as modifications.
func (database *Database) cropDepth(ctx context.Context, targetPath string, depth svn.Depth, receive notify.Func, left []string) error {
	if database == nil {
		return svn.ErrIncorrectParams
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	target, err := database.localRelpath(targetPath)
	if err != nil {
		return err
	}
	if depth < svn.DepthExclude || depth >= svn.DepthInfinity {
		return nil
	}
	if err = database.verifyNoWorkForPath(ctx, target); err != nil {
		return err
	}
	c := &cropper{database: database, children: map[string][]cropNode{}, kept: map[string]bool{}, depths: map[string]svn.Depth{}}
	if err = c.load(ctx, target); err != nil {
		return err
	}
	if err = c.checkTarget(ctx, target, depth); err != nil || len(c.nodes) == 0 {
		return err
	}
	top := c.nodes[0]
	if depth == svn.DepthExclude && (top.presence == string(PresenceExcluded) || top.presence == string(PresenceNotPresent)) {
		return svn.NewError(svn.ErrWCPathNotFound, fmt.Sprintf("The node '%s' was not found.", database.absolutePath(target)))
	}
	if top.kind != svn.NodeDir.String() && depth != svn.DepthExclude || top.presence != string(PresenceNormal) && top.presence != string(PresenceIncomplete) {
		return nil
	}
	if err = c.findModifications(ctx, target, left); err != nil {
		return err
	}
	switch {
	case depth != svn.DepthExclude:
		c.crop(target, top.depth, depth)
	case !c.kept[target]:
		c.excluded = target
		c.removed = []string{target}
	default:
		c.crop(target, top.depth, svn.DepthEmpty)
	}
	if err = c.apply(ctx); err != nil {
		return err
	}
	c.notify(receive)
	return nil
}

func (c *cropper) notify(receive notify.Func) {
	if receive == nil {
		return
	}
	if c.excluded != "" {
		receive(notify.Notify{Action: notify.ActionUpdateDelete, Path: c.database.absolutePath(c.excluded)})
	}
	for _, relpath := range c.notified {
		receive(notify.Notify{Action: notify.ActionCommitDeleted, Path: c.database.absolutePath(relpath)})
	}
}

// checkTarget rejects a target that is scheduled for deletion or addition.
func (c *cropper) checkTarget(ctx context.Context, target string, depth svn.Depth) error {
	info, err := c.database.Info(ctx, c.database.absolutePath(target))
	if errors.Is(err, svn.ErrWCPathNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	verb, state := "crop", ""
	if depth == svn.DepthExclude {
		verb = "exclude"
	}
	switch {
	case info.Kind != svn.NodeDir && depth != svn.DepthExclude:
	case info.Schedule == ScheduleDelete && depth == svn.DepthExclude:
		state = "to be deleted from the"
	case info.Schedule == ScheduleDelete:
		state = "going to be removed from"
	case info.Schedule != ScheduleNormal || info.OperationDepth > 0:
		state = "to be added to the"
	}
	if state == "" {
		return nil
	}
	return svn.NewError(svn.ErrUnsupportedFeature, fmt.Sprintf("Cannot %s '%s': it is %s repository. Try commit instead", verb, info.Path, state))
}

func (database *Database) absolutePath(relpath string) string {
	return filepath.Join(database.wcRoot, filepath.FromSlash(relpath))
}

func (c *cropper) load(ctx context.Context, target string) error {
	rows, err := c.database.sql.QueryContext(ctx, `SELECT b.local_relpath, b.kind, b.presence, COALESCE(b.depth, ''), c.presence, c.op_depth>0, COALESCE(c.moved_to, ''), COALESCE(b.file_external, 0)
		FROM NODES_BASE b JOIN NODES_CURRENT c ON c.wc_id=b.wc_id AND c.local_relpath=b.local_relpath
		WHERE b.wc_id=? AND (b.local_relpath=? OR ?='' OR b.local_relpath LIKE ? ESCAPE '#') ORDER BY b.local_relpath`, c.database.wcID, target, target, descendantPattern(target))
	if err != nil {
		return sqlTargetError("query nodes to crop under", target, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var node cropNode
		var depth string
		var external bool
		if err = rows.Scan(&node.relpath, &node.kind, &node.presence, &depth, &node.current, &node.changed, &node.movedTo, &external); err != nil {
			return sqlTargetError("scan node to crop under", target, err)
		}
		node.depth = svn.DepthInfinity
		if depth != "" {
			if node.depth, err = svn.ParseDepth(depth); err != nil {
				return svn.Wrap(svn.ErrWCCorrupt, err.Error(), err)
			}
		}
		c.nodes = append(c.nodes, node)
		if node.relpath != target && !external { // externals are removed with their definition
			parent := svnpath.RelpathDirname(node.relpath)
			c.children[parent] = append(c.children[parent], node)
		}
	}
	return sqlTargetError("iterate nodes to crop under", target, rows.Err())
}

// findModifications fills kept. As in svn_wc__node_has_local_mods, a deletion alone keeps nothing.
func (c *cropper) findModifications(ctx context.Context, target string, left []string) error {
	return c.database.Status(ctx, c.database.absolutePath(target), StatusOptions{Depth: svn.DepthInfinity}, func(status *Status) error {
		if !cropKeeps(status) {
			return nil
		}
		if status.NodeStatus == StatusUnversioned && len(left) != 0 {
			if only, err := c.database.holdsOnly(ctx, status.RelativePath, left); only || err != nil {
				return err
			}
		}
		for name := status.RelativePath; !c.kept[name]; name = svnpath.RelpathDirname(name) {
			c.kept[name] = true
			if name == target || name == "" {
				break
			}
		}
		return nil
	})
}

// holdsOnly reports whether everything at relpath belongs to one of the given paths.
func (database *Database) holdsOnly(ctx context.Context, relpath string, paths []string) (bool, error) {
	only := true
	err := filepath.WalkDir(database.absolutePath(relpath), func(name string, entry fs.DirEntry, err error) error {
		if err == nil {
			err = ctx.Err()
		}
		if err != nil {
			return err
		}
		current, err := database.localRelpath(name)
		if err != nil {
			return err
		}
		switch {
		case slices.ContainsFunc(paths, func(p string) bool { return svnpath.RelpathIsAncestor(p, current) }):
			if entry.IsDir() {
				return filepath.SkipDir
			}
		case !slices.ContainsFunc(paths, func(p string) bool { return svnpath.RelpathIsAncestor(current, p) }):
			only = false
			return filepath.SkipAll
		}
		return nil
	})
	return only, sqlTargetError("inspect files left by externals in", relpath, err)
}

func cropKeeps(status *Status) bool {
	switch status.NodeStatus { //nolint:exhaustive // every other kind is a modification
	case StatusNormal:
		return status.PropertyStatus != StatusNormal && status.PropertyStatus != StatusNone
	case StatusNone, StatusIgnored, StatusExternal:
		return false
	case StatusDeleted:
		_, err := os.Lstat(status.Path) // something unversioned took its place
		return err == nil
	default:
		return true
	}
}

// crop is crop_children: everything below an immediate child has depth empty.
func (c *cropper) crop(directory string, current, depth svn.Depth) {
	if current == svn.DepthUnknown || current > depth {
		c.depths[directory] = depth
	}
	for _, child := range c.children[directory] {
		if child.changed && (child.current != string(PresenceBaseDeleted) || c.kept[child.relpath]) {
			continue
		}
		isDir := child.kind == svn.NodeDir.String()
		outside := depth < svn.DepthFiles || isDir && depth < svn.DepthImmediates
		absent := child.presence != string(PresenceNormal) && child.presence != string(PresenceIncomplete)
		switch {
		case outside && absent:
			c.removed = append(c.removed, child.relpath)
		case absent:
		case outside && !c.kept[child.relpath]:
			c.removed = append(c.removed, child.relpath)
			c.notified = append(c.notified, child.relpath)
		case isDir:
			c.crop(child.relpath, child.depth, svn.DepthEmpty)
		}
	}
}

func (c *cropper) apply(ctx context.Context) error {
	if len(c.removed) == 0 && len(c.depths) == 0 {
		return nil
	}
	transaction, finishTx, err := c.database.beginTx(ctx)
	if err != nil {
		return sqlTargetError("begin cropping", c.nodes[0].relpath, err)
	}
	defer finishTx()
	if err = verifyNoWorkForPathQuery(ctx, transaction, c.nodes[0].relpath); err != nil {
		return err
	}
	files, moved := c.removedNodes()
	if err = c.updateRows(ctx, transaction, moved); err != nil {
		return err
	}
	if err = c.removeFiles(ctx, files); err != nil {
		return err
	}
	return sqlTargetError("commit cropping", c.nodes[0].relpath, transaction.Commit())
}

func (c *cropper) updateRows(ctx context.Context, transaction *sql.Tx, moved []cropNode) error {
	exec := func(relpath, query string, args ...any) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, err := transaction.ExecContext(ctx, query, append([]any{c.database.wcID}, args...)...)
		return sqlTargetError("crop working copy node", relpath, err)
	}
	for _, relpath := range slices.Sorted(maps.Keys(c.depths)) {
		if err := exec(relpath, `UPDATE NODES SET depth=?2 WHERE wc_id=?1 AND local_relpath=?3 AND op_depth=0`, c.depths[relpath].String(), relpath); err != nil {
			return err
		}
	}
	for _, node := range moved {
		// The other end of the move becomes a plain copy.
		if err := exec(node.movedTo, `UPDATE NODES SET moved_here=NULL WHERE wc_id=? AND op_depth=? AND (local_relpath=? OR local_relpath LIKE ? ESCAPE '#')`, relpathDepth(node.movedTo), node.movedTo, descendantPattern(node.movedTo)); err != nil {
			return err
		}
	}
	for _, relpath := range c.removed {
		for _, table := range [...]string{"ACTUAL_NODE", "NODES"} {
			if err := exec(relpath, `DELETE FROM `+table+` WHERE wc_id=? AND (local_relpath LIKE ? ESCAPE '#' OR local_relpath=? AND ?<>local_relpath)`, descendantPattern(relpath), relpath, c.excluded); err != nil {
				return err
			}
		}
	}
	if c.excluded != "" {
		if err := exec(c.excluded, `DELETE FROM ACTUAL_NODE WHERE wc_id=? AND local_relpath=?`, c.excluded); err != nil {
			return err
		}
		if err := exec(c.excluded, `UPDATE NODES SET presence='excluded',depth=NULL,checksum=NULL,properties=NULL,translated_size=NULL,last_mod_time=NULL,changed_revision=NULL,changed_date=NULL,changed_author=NULL WHERE wc_id=? AND local_relpath=? AND op_depth=0`, c.excluded); err != nil {
			return err
		}
	}
	return nil
}

// removedNodes lists the removed nodes that are on disk, and those that were moved away.
func (c *cropper) removedNodes() ([]cropNode, []cropNode) {
	var files, moved []cropNode
	gone := map[string]bool{}
	for _, relpath := range c.removed {
		gone[relpath] = true
	}
	for _, node := range c.nodes {
		if !gone[node.relpath] && (node.relpath == "" || !gone[svnpath.RelpathDirname(node.relpath)]) {
			continue
		}
		gone[node.relpath] = true
		if !node.changed && (node.presence == string(PresenceNormal) || node.presence == string(PresenceIncomplete)) {
			files = append(files, node)
		}
		if node.movedTo != "" {
			moved = append(moved, node)
		}
	}
	return files, moved
}

// removeFiles deletes versioned paths, children first. A directory with other content stays.
func (c *cropper) removeFiles(ctx context.Context, nodes []cropNode) error {
	root, err := os.OpenRoot(c.database.wcRoot)
	if err != nil {
		return fmt.Errorf("open working copy %q for cropping: %w", c.database.wcRoot, err)
	}
	defer func() { _ = root.Close() }()
	for _, node := range slices.Backward(nodes) {
		if err = ctx.Err(); err != nil {
			return err
		}
		name := filepath.FromSlash(node.relpath)
		if err = root.Remove(name); err == nil || errors.Is(err, os.ErrNotExist) {
			continue
		}
		if entries, readErr := os.ReadDir(c.database.absolutePath(node.relpath)); readErr == nil && len(entries) > 0 {
			continue
		}
		return fmt.Errorf("remove cropped path %q: %w", node.relpath, err)
	}
	return nil
}
