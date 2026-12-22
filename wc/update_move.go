package wc

import (
	"context"
	"database/sql"
	"errors"
	"io"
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
	if !breakMove && victim.Kind == svn.NodeDir && conflict.TreeReason == "deleted" && conflict.TreeAction == "edited" {
		found, err := db.movedChildren(ctx, victim.RelativePath, victim.Revision, nil)
		if err != nil {
			return err
		}
		if !found {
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
	if err := db.RunWorkQueue(ctx); err != nil {
		return err
	}
	if breakMove || db.callbacks == nil || db.callbacks.Notify == nil {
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

func (db *Database) breakUpdateMove(ctx context.Context, src, dst string) error {
	_, err := db.sql.ExecContext(ctx, "UPDATE NODES SET moved_to=NULL WHERE wc_id=? AND local_relpath=? AND moved_to=?", db.wcID, src, dst)
	if err != nil {
		return sqlTargetError("clear move source", src, err)
	}
	_, err = db.sql.ExecContext(ctx, "UPDATE NODES SET moved_here=NULL WHERE wc_id=? AND op_depth=? AND (local_relpath=? OR local_relpath LIKE ? ESCAPE '#')", db.wcID, relpathDepth(dst), dst, descendantPattern(dst))
	return sqlTargetError("clear move destination", dst, err)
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
	treeConflict := func(t, reason, action string, old, newKind svn.NodeKind) error {
		left, right := victim.Conflict.Left, victim.Conflict.Right
		suffix := strings.TrimPrefix(t, dst)
		left.Path, right.Path = path.Join(left.Path, suffix), path.Join(right.Path, suffix)
		left.Kind, right.Kind = old, newKind
		record := skel.NewList(skel.NewString("tree"), skel.NewList(), skel.NewString(reason), skel.NewString(action))
		emit(notify.Notify{Action: notify.ActionTreeConflict, Path: filepath.Join(db.wcRoot, t)})
		return db.storeConflict(ctx, t, conflictSkeleton("update", left, right), record)
	}
	present := map[string]bool{}
	for _, s := range sources {
		t := dst + strings.TrimPrefix(s, src)
		present[t] = true
		base, err := db.BaseInfo(ctx, filepath.Join(db.wcRoot, s))
		if err != nil {
			return err
		}
		if base.Presence == PresenceNotPresent {
			delete(present, t)
			continue
		}
		if base.Presence != PresenceNormal {
			return svn.ErrClientConflictOptionNotApplicable
		}
		local, err := db.resolveWorkPath(t)
		if err != nil {
			return err
		}
		layer := depth
		old, err := db.Info(ctx, local)
		if err == nil && t != dst && old.Schedule == ScheduleDelete && old.MovedTo != "" && base.Kind == svn.NodeFile && old.Conflict == nil {
			// Preserve the hidden copy layer beneath a second file move.
			next, err := db.localRelpath(old.MovedTo)
			if err != nil {
				return err
			}
			nextPath, err := db.resolveWorkPath(next)
			if err != nil {
				return err
			}
			moved, err := db.Info(ctx, nextPath)
			if err != nil {
				return err
			}
			if moved.MovedFrom != local || old.OperationDepth <= depth || old.CopyFromPath != base.RepositoryPath {
				return svn.ErrClientConflictOptionNotApplicable
			}
			if err := db.copyMovedBase(ctx, s, t, depth, true); err != nil {
				return err
			}
			old, t, layer = moved, next, relpathDepth(next)
		}
		add := errors.Is(err, svn.ErrWCPathNotFound)
		if add {
			if t == dst {
				return svn.ErrClientConflictOptionNotApplicable
			}
			if _, err := os.Lstat(local); err == nil {
				if err := db.copyMovedBase(ctx, s, t, depth, true); err != nil {
					return err
				}
				if err := treeConflict(t, "unversioned", "added", svn.NodeNone, base.Kind); err != nil {
					return err
				}
				continue
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		} else if err != nil {
			return err
		} else if old.Conflict == nil && old.OperationDepth > layer && old.Schedule == ScheduleAdd {
			if err := db.copyMovedBase(ctx, s, t, depth, true); err != nil {
				return err
			}
			if err := treeConflict(t, "added", "added", svn.NodeNone, base.Kind); err != nil {
				return err
			}
			continue
		} else if old.Conflict == nil && old.OperationDepth == layer && old.Kind != base.Kind && !propsEqual(old.BaseProperties, old.WorkingProperties) {
			if err := treeConflict(t, "edited", "replaced", old.Kind, base.Kind); err != nil {
				return err
			}
			continue
		} else if old.OperationDepth != layer || old.Conflict != nil || old.Kind != base.Kind || old.CopyFromPath != base.RepositoryPath || t == dst && old.MovedFrom != victim.Path {
			return svn.ErrClientConflictOptionNotApplicable
		}
		text := base.Kind == svn.NodeFile && (add || base.Checksum == nil || old.Checksum == nil || !old.Checksum.Equal(*base.Checksum))
		merged := ""
		event := notify.Notify{Action: notify.ActionUpdateUpdate, Path: filepath.Join(db.wcRoot, t), Kind: base.Kind}
		if text {
			event.ContentState = 'U'
		}
		if add {
			event.Action = notify.ActionUpdateAdd
		}
		if !add && text {
			if status, err := db.filesystemStatus(ctx, old); err != nil {
				return err
			} else if status == StatusModified && old.Checksum != nil && base.Checksum != nil && len(old.WorkingProperties[props.Special]) == 0 && len(base.BaseProperties[props.Special]) == 0 {
				reader, err := db.OpenPristine(ctx, *base.Checksum)
				if err != nil {
					return err
				}
				incoming, err := io.ReadAll(reader)
				reader.Close()
				if err != nil {
					return err
				}
				editor := updateEditor{database: db, target: base.Revision, links: map[string]string{t: base.RepositoryPath}, original: map[string]nodeRow{t: {reposPath: old.CopyFromPath, revision: old.CopyFromRevision}}}
				file := updateFile{editor: &editor, path: t, baseRevision: old.CopyFromRevision, baseChecksum: old.Checksum, props: base.BaseProperties, workingProps: old.WorkingProperties}
				merged, err = file.mergeLocalChanges(ctx, incoming)
				if err != nil {
					return err
				}
				event.ContentState = file.textState
				if merged == "" {
					text = false
				}
			} else if status != StatusNormal {
				return svn.ErrClientConflictOptionNotApplicable
			}
		}
		if !add && !propsEqual(old.BaseProperties, base.BaseProperties) {
			editor := updateEditor{database: db, target: base.Revision, links: map[string]string{t: base.RepositoryPath}, original: map[string]nodeRow{t: {reposPath: old.CopyFromPath, revision: old.CopyFromRevision}}}
			if err := db.reconcileUpdateProperties(ctx, &editor, t, base.Kind, old.BaseProperties, old.WorkingProperties, base.BaseProperties, &event.PropertyState); err != nil {
				return err
			}
		}
		if err := db.copyMovedBase(ctx, s, t, layer, true); err != nil {
			return err
		}
		if add || event.ContentState != 0 || event.PropertyState != 0 {
			emit(event)
		}
		if add || text {
			work := DirectoryInstallWork(t)
			if text {
				work = FileInstallWork(t, false, merged == "", merged)
			}
			if _, err := db.Enqueue(ctx, work); err != nil {
				return err
			}
			if merged != "" {
				if _, err := db.Enqueue(ctx, FileRemoveWork(merged)); err != nil {
					return err
				}
			}
		}
	}
	for _, t := range targets {
		if present[t] {
			continue
		}
		local, err := db.resolveWorkPath(t)
		if err != nil {
			return err
		}
		old, err := db.Info(ctx, local)
		if err != nil {
			return err
		}
		if old.Conflict == nil && old.Schedule == ScheduleDelete && old.MovedTo != "" {
			if err := treeConflict(t, "moved-away", "deleted", old.Kind, svn.NodeNone); err != nil {
				return err
			}
			continue
		}
		if old.OperationDepth != depth || old.Conflict != nil || !old.Copied || old.Kind == svn.NodeFile && old.Checksum == nil {
			return svn.ErrClientConflictOptionNotApplicable
		}
		status, err := db.filesystemStatus(ctx, old)
		if err != nil {
			return err
		}
		if status == StatusModified || status == StatusNormal && !propsEqual(old.BaseProperties, old.WorkingProperties) {
			// A locally edited victim survives as a separate copy.
			if _, err := db.sql.ExecContext(ctx, "UPDATE NODES SET op_depth=?,moved_here=NULL WHERE wc_id=? AND local_relpath=? AND op_depth=?", relpathDepth(t), db.wcID, t, depth); err != nil {
				return err
			}
			if err := treeConflict(t, "edited", "deleted", old.Kind, svn.NodeNone); err != nil {
				return err
			}
			continue
		}
		if status != StatusNormal || old.Kind != svn.NodeFile {
			return svn.ErrClientConflictOptionNotApplicable
		}
		if _, err := db.sql.ExecContext(ctx, "DELETE FROM NODES WHERE wc_id=? AND local_relpath=? AND op_depth=?", db.wcID, t, depth); err != nil {
			return err
		}
		if _, err := db.Enqueue(ctx, FileRemoveWork(t)); err != nil {
			return err
		}
	}
	return nil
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
