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

	"github.com/otuschhoff/go-svn/internal/errctx"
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
	return errctx.Wrap("copy moved base node", err)
}

// wc_db_update_move.c: raise conflicts on moves hidden by an enclosing delete.
func (db *Database) movedChildren(ctx context.Context, root string, revision svn.Revnum, fn notify.Func) (bool, error) {
	children, err := db.queryUpdatePaths(ctx, `SELECT n.local_relpath FROM NODES_CURRENT n
 WHERE wc_id=? AND local_relpath LIKE ? ESCAPE '#' AND moved_to IS NOT NULL
 AND presence='base-deleted' AND op_depth=? ORDER BY local_relpath`, db.wcID, descendantPattern(root), relpathDepth(root))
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
	if !breakMove && victim.Kind == svn.NodeDir && victim.Conflict.Operation == "update" && victim.Conflict.TreeReason == "deleted" && victim.Conflict.TreeAction == "edited" && !victim.Conflict.Property && !victim.Conflict.Text {
		found, err := db.movedChildren(ctx, victim.RelativePath, victim.Revision, nil)
		if err != nil {
			return err
		}
		if !found {
			return svn.ErrClientConflictOptionNotApplicable
		}
		return db.clearConflict(ctx, victim.RelativePath)
	}
	if victim.Conflict.Operation != "update" || victim.Conflict.TreeReason != "moved-away" || victim.MovedTo == "" || victim.Conflict.Property || victim.Conflict.Text {
		return svn.ErrClientConflictOptionNotApplicable
	}
	events, err := db.applyMovedUpdate(ctx, victim, breakMove)
	if err != nil {
		return err
	}
	if err := db.RunWorkQueue(ctx); err != nil {
		return err
	}
	if !breakMove && db.callbacks != nil && db.callbacks.Notify != nil {
		slices.SortStableFunc(events, func(a, b notify.Notify) int { return strings.Compare(a.Path, b.Path) })
		for _, n := range events {
			db.callbacks.Notify(n)
		}
		db.callbacks.Notify(notify.Notify{Action: notify.ActionUpdateCompleted, Revision: victim.Revision, Path: victim.MovedTo})
	}
	return nil
}

// wc_db_update_move.c: replay a postponed edit from the updated BASE onto
// the copy layer. Roll back the whole replay if a local change cannot be merged.
func (db *Database) applyMovedUpdate(ctx context.Context, victim *Info, breakMove bool) ([]notify.Notify, error) {
	if _, err := db.sql.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return nil, errctx.Wrap("begin move resolution", err)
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
	replay := moveReplay{db: db, victim: victim, dst: dst, depth: relpathDepth(dst)}
	if breakMove {
		err = db.breakUpdateMove(ctx, src, dst)
	} else {
		err = replay.replayMovedUpdate(ctx)
	}
	if err != nil {
		return nil, err
	}
	if err := db.clearConflict(ctx, src); err != nil {
		return nil, err
	}
	if _, err := db.sql.ExecContext(ctx, "COMMIT"); err != nil {
		return nil, errctx.Wrap("commit move resolution", err)
	}
	committed = true
	return replay.events, nil
}

func (db *Database) breakUpdateMove(ctx context.Context, src, dst string) error {
	_, err := db.sql.ExecContext(ctx, "UPDATE NODES SET moved_to=NULL WHERE wc_id=? AND local_relpath=? AND moved_to=?", db.wcID, src, dst)
	if err != nil {
		return errctx.Wrap("clear move source", err)
	}
	_, err = db.sql.ExecContext(ctx, "UPDATE NODES SET moved_here=NULL WHERE wc_id=? AND op_depth=? AND (local_relpath=? OR local_relpath LIKE ? ESCAPE '#')", db.wcID, relpathDepth(dst), dst, descendantPattern(dst))
	return errctx.Wrap("clear move destination", err)
}

type moveReplay struct {
	db     *Database
	victim *Info
	dst    string
	depth  int
	events []notify.Notify
}

func (replay *moveReplay) treeConflict(ctx context.Context, t, reason, action string, old, newKind svn.NodeKind) error {
	left, right := replay.victim.Conflict.Left, replay.victim.Conflict.Right
	suffix := strings.TrimPrefix(t, replay.dst)
	left.Path, right.Path = path.Join(left.Path, suffix), path.Join(right.Path, suffix)
	left.Kind, right.Kind = old, newKind
	record := skel.NewList(skel.NewString("tree"), skel.NewList(), skel.NewString(reason), skel.NewString(action))
	replay.events = append(replay.events, notify.Notify{Action: notify.ActionTreeConflict, Path: filepath.Join(replay.db.wcRoot, t)})
	return replay.db.storeConflict(ctx, t, conflictSkeleton("update", left, right), record)
}

func (replay *moveReplay) replayMovedUpdate(ctx context.Context) error {
	db, src, dst := replay.db, replay.victim.RelativePath, replay.dst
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
	present := map[string]bool{}
	for _, s := range sources {
		t := dst + strings.TrimPrefix(s, src)
		base, err := db.BaseInfo(ctx, filepath.Join(db.wcRoot, s))
		if err != nil {
			return err
		}
		if base.Presence == PresenceNotPresent {
			continue
		}
		if base.Presence != PresenceNormal {
			return svn.ErrClientConflictOptionNotApplicable
		}
		present[t] = true
		if err := replay.updateNode(ctx, s, t, base); err != nil {
			return err
		}
	}
	return replay.deleteMissing(ctx, targets, present)
}

func (replay *moveReplay) deleteMissing(ctx context.Context, targets []string, present map[string]bool) error {
	for _, t := range targets {
		if present[t] {
			continue
		}
		if err := replay.deleteNode(ctx, t); err != nil {
			return err
		}
	}
	return nil
}

func (replay *moveReplay) updateNode(ctx context.Context, s, t string, base *Info) error {
	db := replay.db
	local, err := db.resolveWorkPath(t)
	if err != nil {
		return err
	}
	old, err := db.Info(ctx, local)
	if errors.Is(err, svn.ErrWCPathNotFound) {
		return replay.addNode(ctx, s, t, local, base)
	}
	if err != nil {
		return err
	}
	layer := replay.depth
	if t != replay.dst && old.Schedule == ScheduleDelete && old.MovedTo != "" && base.Kind == svn.NodeFile && old.Conflict == nil {
		old, t, err = replay.followFileMove(ctx, s, t, local, old, base)
		if err != nil {
			return err
		}
		layer = relpathDepth(t)
	}
	switch {
	case old.Conflict == nil && old.OperationDepth > layer && old.Schedule == ScheduleAdd:
		return replay.addConflict(ctx, s, t, "added", base.Kind)
	case old.Conflict == nil && old.OperationDepth == layer && old.Kind != base.Kind && !propsEqual(old.BaseProperties, old.WorkingProperties):
		return replay.treeConflict(ctx, t, "edited", "replaced", old.Kind, base.Kind)
	case old.OperationDepth != layer || old.Conflict != nil || old.Kind != base.Kind || old.CopyFromPath != base.RepositoryPath || t == replay.dst && old.MovedFrom != replay.victim.Path:
		return svn.ErrClientConflictOptionNotApplicable
	}
	return replay.installNode(ctx, s, t, layer, old, base)
}

// Preserve the hidden copy layer beneath a second file move.
func (replay *moveReplay) followFileMove(ctx context.Context, s, t, local string, old, base *Info) (*Info, string, error) {
	db, depth := replay.db, replay.depth
	next, err := db.localRelpath(old.MovedTo)
	if err != nil {
		return nil, "", err
	}
	nextPath, err := db.resolveWorkPath(next)
	if err != nil {
		return nil, "", err
	}
	moved, err := db.Info(ctx, nextPath)
	if err != nil {
		return nil, "", err
	}
	if moved.MovedFrom != local || old.OperationDepth <= depth || old.CopyFromPath != base.RepositoryPath {
		return nil, "", svn.ErrClientConflictOptionNotApplicable
	}
	if err := db.copyMovedBase(ctx, s, t, depth, true); err != nil {
		return nil, "", err
	}
	return moved, next, nil
}

func (replay *moveReplay) addNode(ctx context.Context, s, t, local string, base *Info) error {
	if t == replay.dst {
		return svn.ErrClientConflictOptionNotApplicable
	}
	_, err := os.Lstat(local)
	if err == nil {
		return replay.addConflict(ctx, s, t, "unversioned", base.Kind)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return errctx.Wrap("inspect move destination", err)
	}
	return replay.installNode(ctx, s, t, replay.depth, nil, base)
}

func (replay *moveReplay) addConflict(ctx context.Context, s, t, reason string, kind svn.NodeKind) error {
	if err := replay.db.copyMovedBase(ctx, s, t, replay.depth, true); err != nil {
		return err
	}
	return replay.treeConflict(ctx, t, reason, "added", svn.NodeNone, kind)
}

func (replay *moveReplay) installNode(ctx context.Context, s, t string, layer int, old, base *Info) error {
	db := replay.db
	add := old == nil
	event := notify.Notify{Action: notify.ActionUpdateUpdate, Path: filepath.Join(db.wcRoot, t), Kind: base.Kind}
	merged, text, err := db.prepareMovedText(ctx, t, old, base, &event.ContentState)
	if err != nil {
		return err
	}
	if add {
		event.Action = notify.ActionUpdateAdd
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
		replay.events = append(replay.events, event)
	}
	if add || text {
		return db.enqueueMovedInstall(ctx, t, text, merged)
	}
	return nil
}

// A conflicted binary merge may leave the working file in place without an install.
func (db *Database) prepareMovedText(ctx context.Context, t string, old, base *Info, state *byte) (string, bool, error) {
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
	incoming, err := io.ReadAll(reader)
	_ = reader.Close()
	if err != nil {
		return "", false, errctx.Wrap("read incoming move pristine", err)
	}
	editor := updateEditor{database: db, target: base.Revision, links: map[string]string{t: base.RepositoryPath}, original: map[string]nodeRow{t: {reposPath: old.CopyFromPath, revision: old.CopyFromRevision}}}
	file := updateFile{editor: &editor, path: t, baseRevision: old.CopyFromRevision, baseChecksum: old.Checksum, props: base.BaseProperties, workingProps: old.WorkingProperties}
	merged, err := file.mergeLocalChanges(ctx, incoming)
	if err != nil {
		return "", false, err
	}
	*state = file.textState
	return merged, merged != "", nil
}

func (db *Database) enqueueMovedInstall(ctx context.Context, t string, text bool, merged string) error {
	work := DirectoryInstallWork(t)
	if text {
		work = FileInstallWork(t, false, merged == "", merged)
	}
	if _, err := db.Enqueue(ctx, work); err != nil {
		return err
	}
	if merged != "" {
		_, err := db.Enqueue(ctx, FileRemoveWork(merged))
		return err
	}
	return nil
}

func (replay *moveReplay) deleteNode(ctx context.Context, t string) error {
	db, depth := replay.db, replay.depth
	local, err := db.resolveWorkPath(t)
	if err != nil {
		return err
	}
	old, err := db.Info(ctx, local)
	if err != nil {
		return err
	}
	if old.Conflict == nil && old.Schedule == ScheduleDelete && old.MovedTo != "" {
		return replay.treeConflict(ctx, t, "moved-away", "deleted", old.Kind, svn.NodeNone)
	}
	if old.OperationDepth != depth || old.Conflict != nil || !old.Copied || old.Kind == svn.NodeFile && old.Checksum == nil {
		return svn.ErrClientConflictOptionNotApplicable
	}
	status, err := db.filesystemStatus(ctx, old)
	if err != nil {
		return err
	}
	switch {
	case status == StatusModified || status == StatusNormal && !propsEqual(old.BaseProperties, old.WorkingProperties):
		// A locally edited victim survives as a separate copy.
		if _, err = db.sql.ExecContext(ctx, "UPDATE NODES SET op_depth=?,moved_here=NULL WHERE wc_id=? AND local_relpath=? AND op_depth=?", relpathDepth(t), db.wcID, t, depth); err != nil {
			return errctx.Wrap("preserve edited move destination", err)
		}
		return replay.treeConflict(ctx, t, "edited", "deleted", old.Kind, svn.NodeNone)
	case status != StatusNormal || old.Kind != svn.NodeFile:
		return svn.ErrClientConflictOptionNotApplicable
	}
	if _, err = db.sql.ExecContext(ctx, "DELETE FROM NODES WHERE wc_id=? AND local_relpath=? AND op_depth=?", db.wcID, t, depth); err != nil {
		return errctx.Wrap("delete move destination", err)
	}
	_, err = db.Enqueue(ctx, FileRemoveWork(t))
	return err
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
	for _, change := range editor.shadowChanges {
		if !strings.HasPrefix(change.Path, src+"/") {
			continue
		}
		if change.ContentState != 'A' {
			return nil
		}
		ok, followErr := plan.followMoves(ctx, db, src, dst, change)
		if followErr != nil || !ok {
			return followErr
		}
	}
	if len(plan.adds) == 0 {
		return nil
	}
	return editor.applyMovedAdds(ctx, src, plan)
}

// Check every destination before writing any layers. A local obstruction or
// deletion without another move prevents replay of the entire set of adds.
func (plan *movedAddPlan) followMoves(ctx context.Context, db *Database, src, dst string, change notify.Notify) (bool, error) {
	target := path.Join(dst, strings.TrimPrefix(change.Path, src+"/"))
	layer := relpathDepth(dst)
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
		if err != nil && err != sql.ErrNoRows {
			return false, errctx.Wrap("read hidden move layer", err)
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

func (editor *updateEditor) applyMovedAdds(ctx context.Context, src string, plan movedAddPlan) error {
	db := editor.database
	for _, a := range plan.adds {
		if err := db.copyMovedBase(ctx, a.source, a.target, a.depth, false); err != nil {
			return err
		}
		if a.hidden != 0 {
			if _, err := db.sql.ExecContext(ctx, `INSERT INTO NODES(wc_id,local_relpath,op_depth,parent_relpath,presence,kind) VALUES(?,?,?,?,'base-deleted',?)`, db.wcID, a.target, a.hidden, path.Dir(a.target), a.kind.String()); err != nil {
				return errctx.Wrap("hide moved addition", err)
			}
			continue
		}
		if err := db.enqueueMovedInstall(ctx, a.target, a.kind == svn.NodeFile, ""); err != nil {
			return err
		}
	}
	if err := db.clearConflict(ctx, src); err != nil {
		return err
	}
	if fn := editor.options.Notify; fn != nil {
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
	for _, p := range append([]string{src}, plan.conflicts...) {
		fn(notify.Notify{Action: notify.ActionResolvedTree, Path: filepath.Join(root, p)})
	}
}
