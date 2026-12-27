package wc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	"github.com/otuschhoff/go-svn/svn/skel"
)

func (db *Database) copyMovedBase(ctx context.Context, src, dst string, depth int, replace bool) error {
	parent := path.Dir(dst)
	if parent == "." {
		parent = ""
	}
	_, err := db.sql.ExecContext(ctx, `INSERT INTO NODES(wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,moved_here,kind,properties,depth,checksum,changed_revision,changed_date,changed_author)
 SELECT wc_id,?,?,?,repos_id,repos_path,revision,presence,1,kind,properties,depth,checksum,changed_revision,changed_date,changed_author FROM NODES_BASE WHERE wc_id=? AND local_relpath=?
 ON CONFLICT(wc_id,local_relpath,op_depth) DO UPDATE SET repos_id=excluded.repos_id,repos_path=excluded.repos_path,revision=excluded.revision,presence='normal',moved_here=1,kind=excluded.kind,properties=excluded.properties,depth=excluded.depth,checksum=excluded.checksum,changed_revision=excluded.changed_revision,changed_date=excluded.changed_date,changed_author=excluded.changed_author,translated_size=CASE WHEN NODES.checksum=excluded.checksum THEN NODES.translated_size END,last_mod_time=CASE WHEN NODES.checksum=excluded.checksum THEN NODES.last_mod_time END WHERE NODES.presence='base-deleted' OR ?`, dst, depth, parent, db.wcID, src, replace)
	return sqlTargetError("copy moved base to", dst, err)
}

// Release the query before reading node info on the same connection.
func (db *Database) movedChildPaths(ctx context.Context, root string) ([]string, error) {
	rows, err := db.sql.QueryContext(ctx, `SELECT n.local_relpath FROM NODES_CURRENT n
 WHERE wc_id=? AND local_relpath LIKE ? ESCAPE '#' AND moved_to IS NOT NULL
 AND presence='base-deleted' AND op_depth=? ORDER BY local_relpath`, db.wcID, descendantPattern(root), relpathDepth(root))
	if err != nil {
		return nil, sqlTargetError("query moved children under", root, err)
	}
	defer func() { _ = rows.Close() }()
	var children []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, sqlTargetError("scan moved child under", root, err)
		}
		children = append(children, name)
	}
	return children, sqlTargetError("read moved children under", root, rows.Err())
}

// hidesMoves tells whether moves out of the victim may be left below its local delete.
func (conflict *Conflict) hidesMoves() bool {
	return conflict.TreeReason == "deleted" || conflict.TreeReason == "replaced"
}

// breakHiddenMoves is svn_wc__conflict_tree_update_break_moved_away for a deleted or replaced directory: keeping the
// working state leaves the update out of the moved children, so they cannot stay moves.
func (db *Database) breakHiddenMoves(ctx context.Context, targetPath string) error {
	info, err := db.InfoIncludingConflicts(ctx, targetPath)
	if err != nil {
		return err
	}
	conflict := info.Conflict
	if info.Kind != svn.NodeDir || conflict == nil || !conflict.Tree || !conflict.hidesMoves() || conflict.TreeAction != "edited" || conflict.Operation == "merge" {
		return nil
	}
	children, err := db.movedChildPaths(ctx, info.RelativePath)
	if err != nil {
		return err
	}
	for _, name := range children {
		if err := ctx.Err(); err != nil {
			return err
		}
		child, err := db.Info(ctx, filepath.Join(db.wcRoot, filepath.FromSlash(name)))
		if err != nil {
			return err
		}
		if child.MovedTo == "" {
			continue
		}
		dst, err := db.localRelpath(child.MovedTo)
		if err != nil {
			return err
		}
		if err := db.breakUpdateMove(ctx, name, dst); err != nil {
			return err
		}
		if db.callbacks != nil && db.callbacks.Notify != nil {
			db.callbacks.Notify(notify.Notify{Action: notify.ActionMoveBroken, Path: child.Path, Kind: child.Kind})
		}
	}
	return nil
}

// wc_db_update_move.c: raise conflicts on moves hidden by an enclosing delete.
func (db *Database) movedChildren(ctx context.Context, root string, revision svn.Revnum, fn notify.Func) (bool, error) {
	children, err := db.movedChildPaths(ctx, root)
	if err != nil {
		return false, err
	}
	for _, name := range children {
		info, err := db.Info(ctx, filepath.Join(db.wcRoot, filepath.FromSlash(name)))
		if err != nil {
			return false, err
		}
		if info.Conflict != nil {
			continue
		}
		dst, err := db.Info(ctx, info.MovedTo)
		if err != nil {
			return false, err
		}
		editor := updateEditor{database: db, target: revision, repositoryBase: info.RepositoryPath, anchor: name, original: map[string]nodeRow{"": {revision: dst.CopyFromRevision, reposPath: dst.CopyFromPath}}}
		if err := db.recordTreeConflict(ctx, &editor, "", info.Kind, "moved-away", "edited"); err != nil {
			return false, err
		}
		if fn != nil {
			fn(notify.Notify{Action: notify.ActionTreeConflict, Path: info.Path, Kind: info.Kind})
		}
	}
	return len(children) > 0, nil
}

func (db *Database) resolveMovedUpdate(ctx context.Context, victim *Info, breakMove bool) error {
	conflict := victim.Conflict
	if conflict == nil || conflict.Operation != "update" || conflict.Property || conflict.Text {
		return svn.ErrClientConflictOptionNotApplicable
	}
	if !breakMove && victim.Kind == svn.NodeDir && conflict.hidesMoves() && conflict.TreeAction == "edited" {
		var fn notify.Func
		if db.callbacks != nil {
			fn = db.callbacks.Notify
		}
		found, err := db.movedChildren(ctx, victim.RelativePath, victim.Revision, fn)
		if err != nil {
			return err
		}
		if !found && conflict.TreeReason == "deleted" {
			return svn.ErrClientConflictOptionNotApplicable
		}
		return db.clearConflict(ctx, victim.RelativePath)
	}
	if conflict.TreeReason != "moved-away" || victim.MovedTo == "" {
		return svn.ErrClientConflictOptionNotApplicable
	}
	events, err := db.applyMovedUpdate(ctx, victim, breakMove)
	if err != nil {
		return err
	}
	if breakMove { // Queued no work. Running the queue would drop the text bases that a revert has fetched.
		return nil
	}
	if err := db.RunWorkQueue(ctx); err != nil {
		return err
	}
	if db.callbacks == nil || db.callbacks.Notify == nil {
		return nil
	}
	slices.SortStableFunc(events, func(a, b notify.Notify) int { return strings.Compare(a.Path, b.Path) })
	for _, n := range events {
		db.callbacks.Notify(n)
	}
	db.callbacks.Notify(notify.Notify{Action: notify.ActionUpdateCompleted, Revision: victim.Revision, Path: victim.MovedTo})
	return nil
}

// wc_db_update_move.c: roll back the whole replay if a local change cannot be merged.
func (db *Database) applyMovedUpdate(ctx context.Context, victim *Info, breakMove bool) ([]notify.Notify, error) {
	if _, err := db.sql.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return nil, sqlError("begin move resolution", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = db.sql.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		}
	}()
	src := victim.RelativePath
	dst, err := db.localRelpath(victim.MovedTo)
	if err != nil {
		return nil, err
	}
	if src == "" || dst == "" || victim.Conflict.TreeAction != "edited" {
		return nil, svn.ErrClientConflictOptionNotApplicable
	}
	var events []notify.Notify
	if breakMove {
		err = db.breakUpdateMove(ctx, src, dst)
	} else {
		err = db.replayMovedUpdate(ctx, victim, dst, func(n notify.Notify) { events = append(events, n) })
	}
	if err != nil {
		return nil, err
	}
	if err := db.clearConflict(ctx, src); err != nil {
		return nil, err
	}
	if _, err := db.sql.ExecContext(ctx, "COMMIT"); err != nil {
		return nil, sqlError("commit move resolution", err)
	}
	committed = true
	return events, nil
}

// breakUpdateMove clears the source last, so that an interrupted resolution finds the move again.
func (db *Database) breakUpdateMove(ctx context.Context, src, dst string) error {
	// The bounds use the primary key, which LIKE cannot: an update can break many moves. '0' follows '/'.
	_, err := db.sql.ExecContext(ctx, "UPDATE NODES SET moved_here=NULL WHERE wc_id=? AND op_depth=? AND (local_relpath=? OR local_relpath>? AND local_relpath<?)", db.wcID, relpathDepth(dst), dst, dst+"/", dst+"0")
	if err != nil {
		return sqlTargetError("clear move destination", dst, err)
	}
	_, err = db.sql.ExecContext(ctx, "UPDATE NODES SET moved_to=NULL WHERE wc_id=? AND local_relpath=? AND moved_to=?", db.wcID, src, dst)
	return sqlTargetError("clear move source", src, err)
}

func (db *Database) replayMovedUpdate(ctx context.Context, victim *Info, dst string, emit notify.Func) error {
	src := victim.RelativePath
	depth := relpathDepth(dst)
	sources, err := db.versionedPaths(ctx, src, svn.DepthInfinity)
	if err != nil {
		return err
	}
	targets, err := db.versionedPaths(ctx, dst, svn.DepthInfinity)
	if err != nil {
		return err
	}
	if len(sources) == 0 || sources[0] != src {
		return svn.ErrClientConflictOptionNotApplicable
	}
	replay := moveReplay{db: db, victim: victim, dst: dst, depth: depth, emit: emit}
	present := make(map[string]bool, len(sources))
	for _, source := range sources {
		base, err := db.BaseInfo(ctx, filepath.Join(db.wcRoot, source))
		if err != nil {
			return err
		}
		if base.Presence == PresenceNotPresent {
			continue
		}
		if base.Presence != PresenceNormal {
			return svn.ErrClientConflictOptionNotApplicable
		}
		target := dst + strings.TrimPrefix(source, src)
		present[target] = true
		if err := replay.updateNode(ctx, source, target, base); err != nil {
			return err
		}
	}
	return replay.deleteMissing(ctx, targets, present)
}

type moveReplay struct {
	db     *Database
	victim *Info
	dst    string
	depth  int
	emit   notify.Func
}

func (r *moveReplay) treeConflict(ctx context.Context, target, reason, action string, old, newKind svn.NodeKind) error {
	left, right := r.victim.Conflict.Left, r.victim.Conflict.Right
	suffix := strings.TrimPrefix(target, r.dst)
	left.Path, right.Path = path.Join(left.Path, suffix), path.Join(right.Path, suffix)
	left.Kind, right.Kind = old, newKind
	record := skel.NewList(skel.NewString(conflictKindTree), skel.NewList(), skel.NewString(reason), skel.NewString(action))
	r.emit(notify.Notify{Action: notify.ActionTreeConflict, Path: filepath.Join(r.db.wcRoot, target)})
	return r.db.storeConflict(ctx, target, conflictSkeleton("update", left, right), record)
}

func (r *moveReplay) updateNode(ctx context.Context, source, target string, base *Info) error {
	local, err := r.db.resolveWorkPath(target)
	if err != nil {
		return err
	}
	old, err := r.db.Info(ctx, local)
	if errors.Is(err, svn.ErrWCPathNotFound) {
		return r.addNode(ctx, source, target, local, base)
	}
	if err != nil {
		return err
	}
	layer := r.depth
	if target != r.dst && old.Schedule == ScheduleDelete && old.MovedTo != "" && base.Kind == svn.NodeFile && old.Conflict == nil {
		old, target, err = r.followFileMove(ctx, source, target, local, old, base)
		if err != nil {
			return err
		}
		layer = relpathDepth(target)
	}
	switch {
	case old.Conflict == nil && old.OperationDepth > layer && old.Schedule == ScheduleAdd:
		return r.addConflict(ctx, source, target, "added", base.Kind)
	case old.Conflict == nil && old.OperationDepth == layer && old.Kind != base.Kind && !propsEqual(old.BaseProperties, old.WorkingProperties):
		return r.treeConflict(ctx, target, "edited", "replaced", old.Kind, base.Kind)
	case old.OperationDepth != layer || old.Conflict != nil || old.Kind != base.Kind || old.CopyFromPath != base.RepositoryPath || target == r.dst && old.MovedFrom != r.victim.Path:
		return svn.ErrClientConflictOptionNotApplicable
	}
	return r.installNode(ctx, source, target, layer, old, base)
}

// Preserve the hidden copy layer beneath a second file move.
func (r *moveReplay) followFileMove(ctx context.Context, source, target, local string, old, base *Info) (*Info, string, error) {
	next, err := r.db.localRelpath(old.MovedTo)
	if err != nil {
		return nil, "", err
	}
	nextPath, err := r.db.resolveWorkPath(next)
	if err != nil {
		return nil, "", err
	}
	moved, err := r.db.Info(ctx, nextPath)
	if err != nil {
		return nil, "", err
	}
	if moved.MovedFrom != local || old.OperationDepth <= r.depth || old.CopyFromPath != base.RepositoryPath {
		return nil, "", svn.ErrClientConflictOptionNotApplicable
	}
	if err := r.db.copyMovedBase(ctx, source, target, r.depth, true); err != nil {
		return nil, "", err
	}
	return moved, next, nil
}

func (r *moveReplay) addNode(ctx context.Context, source, target, local string, base *Info) error {
	if target == r.dst {
		return svn.ErrClientConflictOptionNotApplicable
	}
	_, err := os.Lstat(local)
	if err == nil {
		return r.addConflict(ctx, source, target, "unversioned", base.Kind)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect move destination %q: %w", target, err)
	}
	return r.installNode(ctx, source, target, r.depth, nil, base)
}

func (r *moveReplay) addConflict(ctx context.Context, source, target, reason string, kind svn.NodeKind) error {
	if err := r.db.copyMovedBase(ctx, source, target, r.depth, true); err != nil {
		return err
	}
	return r.treeConflict(ctx, target, reason, "added", svn.NodeNone, kind)
}

func (r *moveReplay) installNode(ctx context.Context, source, target string, layer int, old, base *Info) error {
	event := notify.Notify{Action: notify.ActionUpdateUpdate, Path: filepath.Join(r.db.wcRoot, target), Kind: base.Kind}
	merged, text, err := r.db.prepareMovedText(ctx, target, old, base, &event.ContentState)
	if err != nil {
		return err
	}
	if old == nil {
		event.Action = notify.ActionUpdateAdd
	} else if !propsEqual(old.BaseProperties, base.BaseProperties) {
		editor := r.db.movedUpdateEditor(target, old, base)
		if err = r.db.reconcileUpdateProperties(ctx, &editor, target, base.Kind, old.BaseProperties, old.WorkingProperties, base.BaseProperties, &event.PropertyState); err != nil {
			return err
		}
	}
	if err = r.db.copyMovedBase(ctx, source, target, layer, true); err != nil {
		return err
	}
	if old == nil || event.ContentState != 0 || event.PropertyState != 0 {
		r.emit(event)
	}
	if old != nil && !text {
		return nil
	}
	work := DirectoryInstallWork(target)
	if text {
		work = FileInstallWork(target, false, merged == "", merged)
	}
	if _, err = r.db.Enqueue(ctx, work); err != nil {
		return err
	}
	if merged != "" {
		_, err = r.db.Enqueue(ctx, FileRemoveWork(merged))
	}
	return err
}

func (db *Database) movedUpdateEditor(target string, old, base *Info) updateEditor {
	return updateEditor{
		database: db, target: base.Revision,
		links:    map[string]string{target: base.RepositoryPath},
		original: map[string]nodeRow{target: {reposPath: old.CopyFromPath, revision: old.CopyFromRevision}},
	}
}

// A binary conflict can change the notification state without installing text.
func (db *Database) prepareMovedText(ctx context.Context, target string, old, base *Info, state *byte) (string, bool, error) {
	if base.Kind != svn.NodeFile || old != nil && base.Checksum != nil && old.Checksum != nil && old.Checksum.Equal(*base.Checksum) {
		return "", false, nil
	}
	*state = 'U'
	if old == nil {
		return "", true, nil
	}
	status, err := db.filesystemStatus(ctx, old)
	if err != nil {
		return "", false, err
	}
	if status == StatusNormal {
		return "", true, nil
	}
	if status != StatusModified || old.Checksum == nil || base.Checksum == nil || len(old.WorkingProperties[props.Special]) != 0 || len(base.BaseProperties[props.Special]) != 0 {
		return "", false, svn.ErrClientConflictOptionNotApplicable
	}
	reader, err := db.OpenPristine(ctx, *base.Checksum)
	if err != nil {
		return "", false, err
	}
	incoming, err := readBoundedWCMergeStream(fmt.Sprintf("read incoming pristine for %q", target), reader)
	_ = reader.Close()
	if err != nil {
		return "", false, err
	}
	editor := db.movedUpdateEditor(target, old, base)
	file := updateFile{editor: &editor, path: target, baseRevision: old.CopyFromRevision, baseChecksum: old.Checksum, props: base.BaseProperties, workingProps: old.WorkingProperties}
	merged, err := file.mergeLocalChanges(ctx, incoming)
	if err != nil {
		return "", false, err
	}
	*state = file.textState
	return merged, merged != "", nil
}

func (r *moveReplay) deleteMissing(ctx context.Context, targets []string, present map[string]bool) error {
	for _, target := range targets {
		if present[target] {
			continue
		}
		if err := r.deleteNode(ctx, target); err != nil {
			return err
		}
	}
	return nil
}

func (r *moveReplay) deleteNode(ctx context.Context, target string) error {
	db := r.db
	local, err := db.resolveWorkPath(target)
	if err != nil {
		return err
	}
	old, err := db.Info(ctx, local)
	if err != nil {
		return err
	}
	if old.Conflict == nil && old.Schedule == ScheduleDelete && old.MovedTo != "" {
		return r.treeConflict(ctx, target, "moved-away", "deleted", old.Kind, svn.NodeNone)
	}
	if old.OperationDepth != r.depth || old.Conflict != nil || !old.Copied || old.Kind == svn.NodeFile && old.Checksum == nil {
		return svn.ErrClientConflictOptionNotApplicable
	}
	status, err := db.filesystemStatus(ctx, old)
	if err != nil {
		return err
	}
	switch {
	case status == StatusModified || status == StatusNormal && !propsEqual(old.BaseProperties, old.WorkingProperties):
		// A locally edited victim survives as a separate copy.
		if _, err = db.sql.ExecContext(ctx, "UPDATE NODES SET op_depth=?,moved_here=NULL WHERE wc_id=? AND local_relpath=? AND op_depth=?", relpathDepth(target), db.wcID, target, r.depth); err != nil {
			return sqlTargetError("preserve edited move destination", target, err)
		}
		return r.treeConflict(ctx, target, "edited", "deleted", old.Kind, svn.NodeNone)
	case status != StatusNormal || old.Kind != svn.NodeFile:
		return svn.ErrClientConflictOptionNotApplicable
	}
	if _, err = db.sql.ExecContext(ctx, "DELETE FROM NODES WHERE wc_id=? AND local_relpath=? AND op_depth=?", db.wcID, target, r.depth); err != nil {
		return sqlTargetError("delete move destination", target, err)
	}
	_, err = db.Enqueue(ctx, FileRemoveWork(target))
	return err
}

// wc_db_update_move.c: an addition under a moved directory belongs to the
// destination layer, even when a second move now hides that layer.
func (editor *updateEditor) replayMovedAdds(ctx context.Context, name string) error {
	db := editor.database
	src := editor.relpath(name)
	info, err := db.Info(ctx, editor.localPath(name))
	if err != nil {
		return err
	}
	if info.MovedTo == "" || info.Conflict == nil || info.Conflict.TreeReason != "moved-away" {
		return nil
	}
	dst, err := db.localRelpath(info.MovedTo)
	if err != nil {
		return err
	}
	// Only replay additions. Edits and deletes need a three-way merge.
	var plan movedAddPlan
	prefix := src + "/"
	depth := relpathDepth(dst)
	for _, change := range editor.shadowChanges {
		suffix, ok := strings.CutPrefix(change.Path, prefix)
		if !ok {
			continue
		}
		if change.ContentState != 'A' {
			return nil
		}
		ready, err := plan.followMoves(ctx, db, path.Join(dst, suffix), depth, change)
		if err != nil || !ready {
			return err
		}
	}
	if len(plan.adds) == 0 {
		return nil
	}
	return plan.apply(ctx, db, src, editor.options.Notify)
}

type movedAdd struct {
	source, target string
	depth, hidden  int
	kind           svn.NodeKind
}

type movedAddPlan struct {
	adds      []movedAdd
	conflicts []string
}

// Check every destination before writing any layer. A local obstruction or
// deletion without another move prevents replay of the entire set of adds.
func (plan *movedAddPlan) followMoves(ctx context.Context, db *Database, target string, layer int, change notify.Notify) (bool, error) {
	seen := map[string]bool{}
	for {
		if seen[target] || !filepath.IsLocal(filepath.FromSlash(target)) {
			return false, svn.ErrWCCorrupt
		}
		seen[target] = true
		parent := path.Dir(target)
		var hidden int
		var next string
		err := db.sql.QueryRowContext(ctx, `SELECT op_depth,COALESCE(moved_to,'') FROM NODES WHERE wc_id=? AND local_relpath=? AND op_depth>? ORDER BY op_depth LIMIT 1`, db.wcID, parent, layer).Scan(&hidden, &next)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, sqlTargetError("read hidden move layer for", parent, err)
		}
		plan.adds = append(plan.adds, movedAdd{change.Path, target, layer, hidden, change.Kind})
		if hidden == 0 {
			_, statErr := os.Lstat(filepath.Join(db.wcRoot, target))
			return errors.Is(statErr, os.ErrNotExist), nil
		}
		if next == "" {
			return false, nil
		}
		if hidden < relpathDepth(parent) {
			plan.conflicts = append(plan.conflicts, strings.Join(strings.Split(parent, "/")[:hidden], "/"))
		}
		plan.conflicts = append(plan.conflicts, parent)
		layer = relpathDepth(next)
		target = path.Join(next, path.Base(target))
	}
}

func (plan *movedAddPlan) apply(ctx context.Context, db *Database, src string, fn notify.Func) error {
	for _, a := range plan.adds {
		if err := db.copyMovedBase(ctx, a.source, a.target, a.depth, false); err != nil {
			return err
		}
		if a.hidden != 0 {
			if _, err := db.sql.ExecContext(ctx, `INSERT INTO NODES(wc_id,local_relpath,op_depth,parent_relpath,presence,kind) VALUES(?,?,?,?,'base-deleted',?)`, db.wcID, a.target, a.hidden, path.Dir(a.target), a.kind.String()); err != nil {
				return sqlTargetError("hide moved addition", a.target, err)
			}
			continue
		}
		work := DirectoryInstallWork(a.target)
		if a.kind == svn.NodeFile {
			work = FileInstallWork(a.target, false, true, "")
		}
		if _, err := db.Enqueue(ctx, work); err != nil {
			return err
		}
	}
	if err := db.clearConflict(ctx, src); err != nil {
		return err
	}
	if fn != nil {
		plan.notify(db.wcRoot, src, fn)
	}
	return nil
}

func (plan *movedAddPlan) notify(root, src string, fn notify.Func) {
	for _, p := range plan.conflicts {
		fn(notify.Notify{Action: notify.ActionTreeConflict, Path: filepath.Join(root, p)})
	}
	for _, a := range plan.adds {
		if a.hidden == 0 {
			fn(notify.Notify{Action: notify.ActionUpdateAdd, Path: filepath.Join(root, a.target), Kind: a.kind})
		}
	}
	fn(notify.Notify{Action: notify.ActionResolvedTree, Path: filepath.Join(root, src)})
	for _, p := range plan.conflicts {
		fn(notify.Notify{Action: notify.ActionResolvedTree, Path: filepath.Join(root, p)})
	}
}
