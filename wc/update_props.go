package wc

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/otuschhoff/go-svn/mergeinfo"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/skel"
)

// mergeUpdateProperty reports whether a conflict must be recorded for name.
func mergeUpdateProperty(merged, base, mine, theirs svn.Props, name string, accept ConflictChoice, state *byte) bool {
	baseValue, baseOK := base[name]
	mineValue, mineOK := mine[name]
	theirsValue, theirsOK := theirs[name]
	localChange := !propertyEqual(mineValue, mineOK, baseValue, baseOK)
	incomingChange := !propertyEqual(theirsValue, theirsOK, baseValue, baseOK)
	if !localChange {
		if incomingChange && *state == 0 {
			*state = 'U'
		}
		return false
	}
	if incomingChange {
		*state = 'G'
	}
	if !incomingChange || propertyEqual(mineValue, mineOK, theirsValue, theirsOK) {
		setPropertyValue(merged, name, mineValue, mineOK)
		return false
	}
	if name == props.Mergeinfo && mineOK && theirsOK {
		if value, ok := mergeinfo.CombineForked(baseValue, mineValue, theirsValue); ok {
			merged[name] = value
			return false
		}
	}
	if accept == ConflictBase {
		setPropertyValue(merged, name, baseValue, baseOK)
	} else if accept != ConflictTheirs {
		setPropertyValue(merged, name, mineValue, mineOK)
	}
	return accept == ConflictPostpone
}

func (database *Database) reconcileUpdateProperties(ctx context.Context, editor *updateEditor, editorPath string, kind svn.NodeKind, base, mine, theirs svn.Props, state *byte) error {
	merged := theirs.Clone()
	if merged == nil {
		merged = make(svn.Props)
	}
	conflicted := make(svn.Props)
	original := make(svn.Props)
	mineConflict := make(svn.Props)
	theirsConflict := make(svn.Props)
	for _, name := range propertyNames(base, mine, theirs) {
		if !mergeUpdateProperty(merged, base, mine, theirs, name, editor.options.Accept, state) {
			continue
		}
		conflicted[name] = nil
		baseValue, baseOK := base[name]
		mineValue, mineOK := mine[name]
		theirsValue, theirsOK := theirs[name]
		setPropertyValue(original, name, baseValue, baseOK)
		setPropertyValue(mineConflict, name, mineValue, mineOK)
		setPropertyValue(theirsConflict, name, theirsValue, theirsOK)
	}
	relpath := editor.relpath(editorPath)
	parent := path.Dir(relpath)
	if parent == "." {
		parent = ""
	}
	if propsEqual(merged, theirs) && len(conflicted) == 0 {
		_, err := database.sql.ExecContext(ctx, `UPDATE ACTUAL_NODE SET properties=NULL WHERE wc_id=? AND local_relpath=?`, database.wcID, relpath)
		return sqlTargetError("clear updated properties for", relpath, err)
	}
	_, err := database.sql.ExecContext(ctx, `INSERT INTO ACTUAL_NODE (wc_id, local_relpath, parent_relpath, properties)
		VALUES (?, ?, ?, ?) ON CONFLICT(wc_id, local_relpath) DO UPDATE SET properties=excluded.properties`,
		database.wcID, relpath, nullableParent(relpath, parent), propertyBytes(merged))
	if err != nil || len(conflicted) == 0 {
		return sqlTargetError("store updated properties for", relpath, err)
	}
	*state = 'C'
	baseName := relpath
	if kind == svn.NodeDir {
		baseName = path.Join(relpath, "dir_conflicts")
	}
	reject := propertyRejectContents(conflicted, base, original, mineConflict, theirsConflict)
	prejName, err := editor.writeMarker(baseName, ".prej", reject)
	if err != nil {
		return err
	}
	conflictNames := skel.NewList()
	for _, name := range propertyNames(conflicted) {
		conflictNames.Children = append(conflictNames.Children, skel.NewString(name))
	}
	record := skel.NewList(
		skel.NewString("prop"), skel.NewList(skel.NewString(prejName)), conflictNames,
		skel.PropsToProplist(original), skel.PropsToProplist(mineConflict), skel.PropsToProplist(theirsConflict),
	)
	return database.appendConflictRecord(ctx, editor, editorPath, kind, record)
}

// RefreshExternals registers definitions inherited by a repository copy,
// including local and just-committed definitions even on an empty edit.
func (database *Database) RefreshExternals(ctx context.Context, targetPath string) error {
	target, err := database.localRelpath(targetPath)
	if err != nil {
		return err
	}
	return database.collectExternals(ctx, target, "", "")
}

func (database *Database) collectExternals(ctx context.Context, target, base, anchor string) error {
	// Fast check avoids scanning the NODES_CURRENT view (per-row MAX(op_depth))
	// across large working copies that have no svn:externals definitions.
	var hasExternals bool
	if err := database.sql.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM EXTERNALS WHERE wc_id=?) OR
		EXISTS(SELECT 1 FROM NODES WHERE wc_id=? AND kind='dir' AND instr(properties,'svn:externals')>0) OR
		EXISTS(SELECT 1 FROM ACTUAL_NODE WHERE wc_id=? AND instr(properties,'svn:externals')>0)`,
		database.wcID, database.wcID, database.wcID).Scan(&hasExternals); err != nil {
		return sqlTargetError("query external definitions under", target, err)
	}
	if !hasExternals {
		return nil
	}
	// A locked or interrupted external can outlive a defining directory that was
	// deleted, excluded, or replaced by a file; keep this predicate symmetric
	// with the NODES_CURRENT dir/(normal|incomplete) query below (matching
	// Apache Subversion's STMT_SELECT_EXTERNAL_PROPERTIES in wc-queries.sql so
	// an incomplete defining directory after an interrupted update retains its
	// external registrations).
	//
	// Apache svn 1.15.0 parity note (libsvn_wc/wc_db.c:delete_node and
	// libsvn_client/externals.c):
	//  1. On `svn delete --keep-local`, delete_node immediately unregisters
	//     file externals (leaving the working files unversioned on disk) while
	//     retaining directory-external registrations. A subsequent `svn up`
	//     reconciles remaining EXTERNALS against active normal/incomplete
	//     directories — clearing registrations for locally deleted defining
	//     dirs (`presence='base-deleted'`), removing clean directory externals
	//     (and pruning now-empty parents), and preserving locally modified
	//     directory externals as unversioned ("Left local modifications").
	//  2. WC-NG format 31/32 has no separate pending-removal table; like Apache
	//     svn, previous registrations are snapshotted in memory under the WC
	//     lock across update and reconciliation (and restored on in-process
	//     abort/cancellation).
	if _, err := database.sql.ExecContext(ctx, `DELETE FROM EXTERNALS WHERE wc_id=? AND (def_local_relpath=? OR def_local_relpath LIKE ? ESCAPE '#')
 AND NOT EXISTS (SELECT 1 FROM NODES_CURRENT n WHERE n.wc_id=EXTERNALS.wc_id AND n.local_relpath=EXTERNALS.def_local_relpath AND n.kind='dir' AND n.presence IN ('normal','incomplete'))`,
		database.wcID, target, descendantPattern(target)); err != nil {
		return sqlTargetError("clear externals of missing directories under", target, err)
	}
	rows, err := database.sql.QueryContext(ctx, `SELECT n.local_relpath,COALESCE(n.repos_path,''),n.presence,COALESCE(a.properties,n.properties)
 FROM NODES_CURRENT n LEFT JOIN ACTUAL_NODE a ON n.wc_id=a.wc_id AND n.local_relpath=a.local_relpath
 WHERE n.wc_id=? AND n.kind='dir' AND n.presence IN ('normal','incomplete')
 AND (n.local_relpath=? OR n.local_relpath LIKE ? ESCAPE '#')
 AND (instr(COALESCE(a.properties,n.properties),'svn:externals')>0 OR n.local_relpath IN
 (SELECT def_local_relpath FROM EXTERNALS WHERE wc_id=?))`, database.wcID, target, descendantPattern(target), database.wcID)
	if err != nil {
		return sqlTargetError("query external definitions under", target, err)
	}
	defer func() { _ = rows.Close() }()
	type definition struct {
		local, repos string
		value        []byte
	}
	var dirs []definition
	for rows.Next() {
		var d definition
		var presence string
		var data []byte
		if err := rows.Scan(&d.local, &d.repos, &presence, &data); err != nil {
			return sqlTargetError("scan external definition under", target, err)
		}
		// An incomplete defining directory whose property list has not been
		// stored yet (NULL or zero-length; an explicitly empty property list
		// is stored as the 2-byte skel "()") may have been selected solely via
		// existing EXTERNALS rows. Retain those registrations until properties
		// arrive rather than dropping them as an empty definition.
		if presence == string(PresenceIncomplete) && len(data) == 0 {
			continue
		}
		properties, err := parseProperties(data)
		if err != nil {
			return err
		}
		if d.repos == "" && d.local != "" {
			d.repos = path.Join(base, strings.TrimPrefix(d.local, anchor))
		}
		d.value = properties[props.Externals]
		dirs = append(dirs, d)
	}
	if err := rows.Err(); err != nil {
		return sqlTargetError("iterate external definitions under", target, err)
	}
	for _, d := range dirs {
		if err := database.recordUpdateExternals(ctx, d.local, d.repos, d.value); err != nil {
			return err
		}
	}
	return nil
}

func (database *Database) recordUpdateExternals(ctx context.Context, definitionPath, definitionReposPath string, value []byte) error {
	definitions, err := parseExternals(string(value), filepath.Join(database.wcRoot, filepath.FromSlash(definitionPath)))
	if err != nil {
		return err
	}
	if _, err := database.sql.ExecContext(ctx, `DELETE FROM EXTERNALS WHERE wc_id=? AND def_local_relpath=?`, database.wcID, definitionPath); err != nil {
		return sqlTargetError("clear externals defined at", definitionPath, err)
	}
	for _, definition := range definitions {
		repositoryPath := externalDefinitionLocation(database.repository.Root, definitionReposPath, definition.URL)
		localRelpath := path.Join(definitionPath, definition.LocalPath)
		parent := path.Dir(localRelpath)
		if parent == "." {
			parent = ""
		}
		// Preserve kind='file' when a tracked file_external=1 node already exists
		// so an unchanged file external is not clobbered to 'dir' if the update
		// is cancelled before processExternals runs.
		_, err := database.sql.ExecContext(ctx, `INSERT INTO EXTERNALS
			(wc_id, local_relpath, parent_relpath, repos_id, presence, kind, def_local_relpath, def_repos_relpath,
			def_operational_revision, def_revision) VALUES (?1, ?2, ?3, ?4, 'normal',
			CASE WHEN EXISTS (SELECT 1 FROM NODES WHERE wc_id=?1 AND local_relpath=?2 AND file_external=1) THEN 'file' ELSE 'dir' END,
			?5, ?6, NULLIF(?7, ''), NULLIF(?8, ''))
			ON CONFLICT(wc_id, local_relpath) DO UPDATE SET parent_relpath=excluded.parent_relpath, repos_id=excluded.repos_id,
			presence=excluded.presence, kind=excluded.kind, def_local_relpath=excluded.def_local_relpath,
			def_repos_relpath=excluded.def_repos_relpath, def_operational_revision=excluded.def_operational_revision,
			def_revision=excluded.def_revision`, database.wcID, localRelpath, nullableParent(localRelpath, parent), database.repository.ID,
			definitionPath, repositoryPath, externalRevisionValue(definition.OperativeRevision), externalRevisionValue(definition.PegRevision))
		if err != nil {
			return sqlTargetError("register external", localRelpath, err)
		}
	}
	return nil
}

func externalRevisionValue(revision svn.Revision) any {
	if revision.Kind != svn.RevisionUnspecified {
		return revision.String()
	}
	return nil
}

func externalDefinitionLocation(repositoryRoot, definitionReposPath, externalURL string) string {
	switch {
	case strings.HasPrefix(externalURL, "^/"):
		return strings.TrimPrefix(externalURL, "^/")
	case strings.HasPrefix(externalURL, repositoryRoot+"/"):
		return strings.TrimPrefix(externalURL, repositoryRoot+"/")
	case strings.Contains(externalURL, "://") || strings.HasPrefix(externalURL, "//") || strings.HasPrefix(externalURL, "/"):
		return externalURL
	default:
		return path.Clean(path.Join(definitionReposPath, externalURL))
	}
}

func (database *Database) appendConflictRecord(ctx context.Context, editor *updateEditor, editorPath string, kind svn.NodeKind, record *skel.Node) error {
	relpath := editor.relpath(editorPath)
	var data []byte
	err := database.sql.QueryRowContext(ctx, `SELECT conflict_data FROM ACTUAL_NODE WHERE wc_id=? AND local_relpath=?`, database.wcID, relpath).Scan(&data)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return sqlTargetError("read conflict data for", relpath, err)
	}
	var conflict *skel.Node
	if len(data) != 0 {
		parsed, err := skel.Parse(data)
		if err != nil {
			return err
		}
		conflict = parsed
	} else {
		leftKind, rightKind := kind, kind
		if len(record.Children) >= 4 && string(record.Children[0].Atom) == "tree" {
			switch string(record.Children[3].Atom) {
			case "deleted":
				rightKind = svn.NodeNone
			case "added":
				leftKind = svn.NodeNone
			}
		}
		conflict = skel.NewList(editor.conflictHeader(editorPath, editor.target-1, leftKind, rightKind), skel.NewList())
	}
	return database.storeConflict(ctx, relpath, conflict, record)
}

// libsvn_wc/conflicts.c: each location has one revision followed by its kind.
func (editor *updateEditor) conflictHeader(name string, base svn.Revnum, left, right svn.NodeKind) *skel.Node {
	operation := "update"
	if editor.options.SwitchURL != "" {
		operation = "switch"
	}
	leftPath := editor.repositoryPath(name)
	if old, ok := editor.original[name]; ok {
		base, leftPath = old.revision, old.reposPath
	}
	version := func(revision svn.Revnum, kind svn.NodeKind, reposPath string) *skel.Node {
		repo := editor.database.repository
		return skel.NewList(skel.NewString("subversion"), skel.NewString(repo.Root), skel.NewString(repo.UUID), skel.NewString(reposPath), skel.NewString(strconv.FormatInt(int64(revision), 10)), skel.NewString(kind.String()))
	}
	old := version(base, left, leftPath)
	if left == svn.NodeNone {
		old = skel.NewList()
	}
	return skel.NewList(skel.NewString(operation), skel.NewList(old, version(editor.target, right, editor.repositoryPath(name))))
}

func (database *Database) storeConflict(ctx context.Context, relpath string, conflict, record *skel.Node) error {
	if len(conflict.Children) != 2 || !conflict.Children[1].IsList() {
		return svn.NewError(svn.ErrWCCorrupt, "invalid conflict skeleton")
	}
	conflict.Children[1].Children = append(conflict.Children[1].Children, record)
	serialized, err := conflict.MarshalBinary()
	if err != nil {
		return err
	}
	parent := path.Dir(relpath)
	if parent == "." {
		parent = ""
	}
	_, err = database.sql.ExecContext(ctx, `INSERT INTO ACTUAL_NODE (wc_id, local_relpath, parent_relpath, conflict_data)
		VALUES (?, ?, ?, ?) ON CONFLICT(wc_id, local_relpath) DO UPDATE SET conflict_data=excluded.conflict_data`,
		database.wcID, relpath, nullableParent(relpath, parent), serialized)
	return sqlTargetError("store conflict for", relpath, err)
}

func (database *Database) recordTreeConflict(ctx context.Context, editor *updateEditor, editorPath string, kind svn.NodeKind, reason, action string) error {
	if reason == "deleted" && action == "edited" {
		info, err := database.Info(ctx, editor.localPath(editorPath))
		if err != nil {
			return err
		}
		if info.MovedTo != "" {
			reason = "moved-away"
		} else if info.Schedule == ScheduleReplace {
			reason = "replaced"
		}
	}
	record := skel.NewList(skel.NewString("tree"), skel.NewList(), skel.NewString(reason), skel.NewString(action))
	return database.appendConflictRecord(ctx, editor, editorPath, kind, record)
}

func propertyNames(properties ...svn.Props) []string {
	seen := make(map[string]bool)
	for _, values := range properties {
		for name := range values {
			seen[name] = true
		}
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func propertyEqual(left []byte, leftOK bool, right []byte, rightOK bool) bool {
	return leftOK == rightOK && (!leftOK || bytes.Equal(left, right))
}

func setPropertyValue(properties svn.Props, name string, value []byte, present bool) {
	if present {
		properties[name] = bytes.Clone(value)
	} else {
		delete(properties, name)
	}
}

func propsEqual(left, right svn.Props) bool {
	if len(left) != len(right) {
		return false
	}
	for name, value := range left {
		if other, ok := right[name]; !ok || !bytes.Equal(value, other) {
			return false
		}
	}
	return true
}

func propertyRejectContents(names, pristine, original, mine, theirs svn.Props) []byte {
	var output bytes.Buffer
	for _, name := range propertyNames(names) {
		_, baseOK := original[name]
		wcValue, wcOK := pristine[name]
		_, mineOK := mine[name]
		_, theirsOK := theirs[name]
		switch {
		case !baseOK && !mineOK:
			fmt.Fprintf(&output, "Trying to add new property '%s'\nbut the property has been locally deleted.\nIncoming property value:\n%s\n", name, theirs[name])
			continue
		case !baseOK:
			fmt.Fprintf(&output, "Trying to add new property '%s'\nbut the property already exists.\n", name)
		case !theirsOK && !mineOK:
			fmt.Fprintf(&output, "Trying to delete property '%s'\nbut the property has been locally deleted and had a different value.\n", name)
			continue
		case !theirsOK && !wcOK:
			fmt.Fprintf(&output, "Trying to delete property '%s'\nbut the property has been locally added.\n", name)
		case !theirsOK && !bytes.Equal(wcValue, original[name]):
			fmt.Fprintf(&output, "Trying to delete property '%s'\nbut the local property value is different.\n", name)
		case !theirsOK:
			fmt.Fprintf(&output, "Trying to delete property '%s'\nbut the property has been locally modified.\n", name)
		case !wcOK && !mineOK:
			fmt.Fprintf(&output, "Trying to change property '%s'\nbut the property does not exist locally.\n", name)
		case !wcOK:
			fmt.Fprintf(&output, "Trying to change property '%s'\nbut the property has been locally added with a different value.\n", name)
		case mineOK && bytes.Equal(wcValue, mine[name]):
			fmt.Fprintf(&output, "Trying to change property '%s'\nbut the local property value conflicts with the incoming change.\n", name)
		case !mineOK:
			fmt.Fprintf(&output, "Trying to change property '%s'\nbut the property has been locally deleted.\n", name)
		default:
			fmt.Fprintf(&output, "Trying to change property '%s'\nbut the property has already been locally changed to a different value.\n", name)
		}
		output.WriteString("<<<<<<< (local property value)\n")
		output.Write(mine[name])
		output.WriteString("||||||| (incoming 'changed from' value)\n")
		output.Write(original[name])
		output.WriteString("=======\n")
		output.Write(theirs[name])
		output.WriteString(">>>>>>> (incoming 'changed to' value)\n")
	}
	if utf8.Valid(output.Bytes()) {
		return output.Bytes()
	}
	var escaped bytes.Buffer
	for data := output.Bytes(); len(data) > 0; {
		r, n := utf8.DecodeRune(data)
		if r == utf8.RuneError && n == 1 {
			fmt.Fprintf(&escaped, "?\\%02x", data[0])
		} else {
			escaped.Write(data[:n])
		}
		data = data[n:]
	}
	return escaped.Bytes()
}
