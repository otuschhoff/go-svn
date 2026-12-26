package wc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/otuschhoff/go-svn/svn"
)

// Presence describes how a node is represented in a working copy layer.
type Presence string

// Presence values match the NODES presence column.
const (
	PresenceNormal         Presence = "normal"
	PresenceIncomplete     Presence = "incomplete"
	PresenceNotPresent     Presence = "not-present"
	PresenceExcluded       Presence = "excluded"
	PresenceServerExcluded Presence = "server-excluded"
	PresenceBaseDeleted    Presence = "base-deleted"
)

// Schedule describes the local tree change pending on a node.
type Schedule string

// ScheduleNormal indicates no tree change; the other schedules name the pending change.
const (
	ScheduleNormal  Schedule = "normal"
	ScheduleAdd     Schedule = "add"
	ScheduleDelete  Schedule = "delete"
	ScheduleReplace Schedule = "replace"
)

// Info combines repository metadata with the working copy state of a node.
type Info struct {
	Path              string
	RelativePath      string
	Kind              svn.NodeKind
	Presence          Presence
	Schedule          Schedule
	Revision          svn.Revnum
	RepositoryPath    string
	URL               string
	RepositoryRoot    string
	RepositoryUUID    string
	Depth             svn.Depth
	OperationDepth    int
	ChangedRevision   svn.Revnum
	ChangedDate       time.Time
	ChangedAuthor     string
	Checksum          *svn.Checksum
	SymlinkTarget     string
	TranslatedSize    int64
	LastModified      time.Time
	Copied            bool
	CopyFromPath      string
	CopyFromRevision  svn.Revnum
	MovedFrom         string
	MovedTo           string
	FileExternal      bool
	WorkingProperties svn.Props
	BaseProperties    svn.Props
	Changelist        string
	Conflict          *Conflict
	Lock              *svn.Lock
}

// absent reports whether the row only records that the working copy lacks the node.
func (info *Info) absent() bool {
	return info.Presence == PresenceNotPresent || info.Presence == PresenceExcluded || info.Presence == PresenceServerExcluded
}

type nodeRow struct {
	relpath, reposPath, presence, kind, properties, depth, checksum string
	opDepth                                                         int
	revision, changedRevision                                       svn.Revnum
	symlinkTarget, changedAuthor, movedTo                           string
	changedDate, translatedSize, lastModified                       int64
	movedHere, fileExternal                                         bool
	reposID                                                         int64
}

const nodeColumns = `local_relpath, op_depth, COALESCE(repos_id, 0), COALESCE(repos_path, ''),
	COALESCE(revision, -1), presence, COALESCE(moved_here, 0), COALESCE(moved_to, ''), kind,
	COALESCE(properties, X''), COALESCE(depth, ''), COALESCE(checksum, ''), COALESCE(symlink_target, ''),
	COALESCE(changed_revision, -1), COALESCE(changed_date, 0), COALESCE(changed_author, ''),
	COALESCE(translated_size, -1), COALESCE(last_mod_time, 0), COALESCE(file_external, 0)`

// InfoIncludingConflicts also returns tree-conflict victims with no NODES row.
func (database *Database) InfoIncludingConflicts(ctx context.Context, targetPath string) (*Info, error) {
	info, err := database.Info(ctx, targetPath)
	if !errors.Is(err, svn.ErrWCPathNotFound) {
		return info, err
	}
	rel, pathErr := database.localRelpath(targetPath)
	if pathErr != nil {
		return nil, pathErr
	}
	row, readErr := database.readActual(ctx, rel)
	if readErr != nil {
		return nil, readErr
	}
	if row == nil || row.conflict == nil || !row.conflict.Tree {
		return nil, err
	}
	return &Info{
		Path: filepath.Join(database.wcRoot, filepath.FromSlash(rel)), RelativePath: rel, Presence: PresenceNotPresent,
		Revision: svn.InvalidRevnum, ChangedRevision: svn.InvalidRevnum, Kind: svn.NodeNone, Schedule: ScheduleNormal, Depth: svn.DepthUnknown, Conflict: row.conflict,
	}, nil
}

// WalkInfo includes excluded nodes and tree-conflict victims without a NODES row.
func (database *Database) WalkInfo(ctx context.Context, target string, depth svn.Depth, visit func(*Info) error) error {
	root, err := database.InfoIncludingConflicts(ctx, target)
	if err != nil {
		return err
	}
	if root.Kind == svn.NodeUnknown && root.Presence == PresenceIncomplete {
		return svn.NewError(svn.ErrNodeUnknownKind, fmt.Sprintf("'%s' has unrecognized node kind", target))
	}
	if err = visit(root); err != nil {
		return err
	}
	if root.Kind != svn.NodeDir || depth == svn.DepthEmpty {
		return nil
	}
	infos, err := database.readSubtreeInfos(ctx, root.RelativePath, depth, false)
	if err != nil {
		return err
	}
	byPath := make(map[string]*Info, len(infos))
	paths := make([]string, 0, len(infos))
	for _, info := range infos {
		byPath[info.RelativePath] = info
		paths = append(paths, info.RelativePath)
	}
	victims := map[string]*Status{}
	if err = database.addConflictVictims(ctx, root.RelativePath, depth, victims); err != nil {
		return err
	}
	for victimPath := range victims {
		if _, exists := byPath[victimPath]; !exists {
			paths = append(paths, victimPath)
		}
	}
	slices.Sort(paths)
	return database.visitInfoPaths(ctx, root, slices.Compact(paths), byPath, visit)
}

func (database *Database) visitInfoPaths(ctx context.Context, root *Info, paths []string, byPath map[string]*Info, visit func(*Info) error) error {
	for _, relpath := range paths {
		if err := ctx.Err(); err != nil {
			return err
		}
		if relpath == root.RelativePath {
			continue
		}
		info := byPath[relpath]
		if info == nil {
			var err error
			info, err = database.InfoIncludingConflicts(ctx, filepath.Join(database.wcRoot, filepath.FromSlash(relpath)))
			if err != nil {
				return err
			}
		}
		if info.hiddenFromWalk() {
			continue
		}
		if err := visit(info); err != nil {
			return err
		}
	}
	return nil
}

func (info *Info) hiddenFromWalk() bool {
	return info.Presence == PresenceServerExcluded || info.Presence == PresenceNotPresent && info.Conflict == nil
}

type joinedSubtreeRow struct {
	current      nodeRow
	hasBase      bool
	base         nodeRow
	hasActual    bool
	actualProps  []byte
	oldPath      sql.NullString
	newPath      sql.NullString
	workingPath  sql.NullString
	propertyPath sql.NullString
	changelist   sql.NullString
	treeData     sql.NullString
	conflictData []byte
	hasLock      bool
	lockToken    string
	lockOwner    string
	lockComment  sql.NullString
	lockDate     sql.NullInt64
}

func (database *Database) readSubtreeInfos(ctx context.Context, target string, depth svn.Depth, hidden bool) ([]*Info, error) {
	scanned, err := database.scanSubtreeRows(ctx, target, depth, hidden)
	if err != nil {
		return nil, err
	}
	infos := make([]*Info, 0, len(scanned))
	for i := range scanned {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("subtree info canceled: %w", ctxErr)
		}
		info, infoErr := database.infoFromJoinedRow(ctx, &scanned[i])
		if infoErr != nil {
			return nil, infoErr
		}
		infos = append(infos, info)
	}
	return infos, nil
}

type subtreeTables struct {
	hasWorking bool
	hasActual  bool
	hasLock    bool
}

func (database *Database) subtreeTableState(ctx context.Context) (subtreeTables, error) {
	prepared, err := database.prepare(ctx, stmtSubtreeTableState) //nolint:sqlclosecheck // statement cached in Database.statements
	if err != nil {
		return subtreeTables{}, err
	}
	var state subtreeTables
	if scanErr := prepared.QueryRowContext(ctx, database.wcID, database.wcID).Scan(&state.hasWorking, &state.hasActual, &state.hasLock); scanErr != nil {
		return subtreeTables{}, fmt.Errorf("check subtree table state: %w", scanErr)
	}
	return state, nil
}

func (database *Database) scanSubtreeRows(ctx context.Context, target string, depth svn.Depth, hidden bool) ([]joinedSubtreeRow, error) {
	state, err := database.subtreeTableState(ctx)
	if err != nil {
		return nil, err
	}
	hasWorking := state.hasWorking
	query, scanRow := stmtSubtreeBaseOnly, scanBaseOnlySubtreeRow
	switch {
	case hasWorking:
		query, scanRow = stmtSubtreeNodes, scanJoinedSubtreeRow
	case !state.hasActual && !state.hasLock:
		query, scanRow = stmtSubtreePureBase, scanPureBaseSubtreeRow
	}
	prepared, err := database.prepare(ctx, query) //nolint:sqlclosecheck // statement cached in Database.statements
	if err != nil {
		return nil, err
	}
	rows, err := prepared.QueryContext(ctx, database.wcID)
	if err != nil {
		return nil, fmt.Errorf("query subtree nodes: %w", err)
	}
	defer func() { _ = rows.Close() }()

	scanned := make([]joinedSubtreeRow, 0, 64)
	var files map[string]bool
	if hasWorking {
		files = make(map[string]bool)
	}
	for rows.Next() {
		var r joinedSubtreeRow
		if scanErr := scanRow(rows, &r); scanErr != nil {
			return nil, scanErr
		}
		candidate := r.current.relpath
		// A replacement file hides deleted descendants of the old directory.
		if hasWorking && isHiddenByReplacementFile(candidate, r.current.kind, hidden, files) {
			continue
		}
		if withinDepth(target, candidate, depth, r.current.kind != svn.NodeDir.String()) {
			scanned = append(scanned, r)
		}
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return nil, fmt.Errorf("iterate subtree nodes: %w", rowsErr)
	}
	if closeErr := rows.Close(); closeErr != nil {
		return nil, fmt.Errorf("close subtree nodes: %w", closeErr)
	}
	return scanned, nil
}

func isHiddenByReplacementFile(candidate, kind string, hidden bool, files map[string]bool) bool {
	if i := strings.LastIndexByte(candidate, '/'); i >= 0 && files[candidate[:i]] {
		files[candidate] = true
		return true
	}
	if !hidden && kind == svn.NodeFile.String() {
		files[candidate] = true
	}
	return false
}

func (database *Database) infoFromJoinedRow(ctx context.Context, r *joinedSubtreeRow) (*Info, error) {
	var basePtr *nodeRow
	if r.hasBase {
		basePtr = &r.base
	}
	var actualPtr *actualRow
	if r.hasActual {
		var err error
		actualPtr, err = decodeActualColumns(r.actualProps, r.oldPath, r.newPath, r.workingPath, r.propertyPath, r.changelist, r.treeData, r.conflictData)
		if err != nil {
			return nil, err
		}
	}
	var preloadedLock *svn.Lock
	if r.hasLock {
		preloadedLock = buildLock(r.base.reposPath, r.lockToken, r.lockOwner, r.lockComment, r.lockDate)
	}
	return database.infoFromRowsWithLock(ctx, &r.current, basePtr, actualPtr, true, preloadedLock)
}

func scanPureBaseSubtreeRow(rows *sql.Rows, r *joinedSubtreeRow) error {
	if err := rows.Scan(
		&r.current.relpath, &r.current.opDepth, &r.current.reposID, &r.current.reposPath,
		&r.current.revision, &r.current.presence, &r.current.movedHere, &r.current.movedTo, &r.current.kind,
		&r.current.properties, &r.current.depth, &r.current.checksum, &r.current.symlinkTarget,
		&r.current.changedRevision, &r.current.changedDate, &r.current.changedAuthor,
		&r.current.translatedSize, &r.current.lastModified, &r.current.fileExternal,
	); err != nil {
		return fmt.Errorf("scan pure base subtree node: %w", err)
	}
	r.hasBase = true
	r.base = r.current
	return nil
}

func scanBaseOnlySubtreeRow(rows *sql.Rows, r *joinedSubtreeRow) error {
	if err := rows.Scan(
		&r.current.relpath, &r.current.opDepth, &r.current.reposID, &r.current.reposPath,
		&r.current.revision, &r.current.presence, &r.current.movedHere, &r.current.movedTo, &r.current.kind,
		&r.current.properties, &r.current.depth, &r.current.checksum, &r.current.symlinkTarget,
		&r.current.changedRevision, &r.current.changedDate, &r.current.changedAuthor,
		&r.current.translatedSize, &r.current.lastModified, &r.current.fileExternal,
		&r.hasActual,
		&r.actualProps, &r.oldPath, &r.newPath, &r.workingPath, &r.propertyPath, &r.changelist, &r.treeData, &r.conflictData,
		&r.hasLock,
		&r.lockToken, &r.lockOwner, &r.lockComment, &r.lockDate,
	); err != nil {
		return fmt.Errorf("scan base subtree node: %w", err)
	}
	r.hasBase = true
	r.base = r.current
	return nil
}

func scanJoinedSubtreeRow(rows *sql.Rows, r *joinedSubtreeRow) error {
	if err := rows.Scan(
		&r.current.relpath, &r.current.opDepth, &r.current.reposID, &r.current.reposPath,
		&r.current.revision, &r.current.presence, &r.current.movedHere, &r.current.movedTo, &r.current.kind,
		&r.current.properties, &r.current.depth, &r.current.checksum, &r.current.symlinkTarget,
		&r.current.changedRevision, &r.current.changedDate, &r.current.changedAuthor,
		&r.current.translatedSize, &r.current.lastModified, &r.current.fileExternal,
		&r.hasBase,
		&r.base.relpath, &r.base.opDepth, &r.base.reposID, &r.base.reposPath,
		&r.base.revision, &r.base.presence, &r.base.movedHere, &r.base.movedTo, &r.base.kind,
		&r.base.properties, &r.base.depth, &r.base.checksum, &r.base.symlinkTarget,
		&r.base.changedRevision, &r.base.changedDate, &r.base.changedAuthor,
		&r.base.translatedSize, &r.base.lastModified, &r.base.fileExternal,
		&r.hasActual,
		&r.actualProps, &r.oldPath, &r.newPath, &r.workingPath, &r.propertyPath, &r.changelist, &r.treeData, &r.conflictData,
		&r.hasLock,
		&r.lockToken, &r.lockOwner, &r.lockComment, &r.lockDate,
	); err != nil {
		return fmt.Errorf("scan joined subtree node: %w", err)
	}
	return nil
}

// BaseInfo reads the pristine node underneath local changes.
func (database *Database) BaseInfo(ctx context.Context, targetPath string) (*Info, error) {
	rel, err := database.localRelpath(targetPath)
	if err != nil {
		return nil, err
	}
	row, err := database.readNode(ctx, "NODES_BASE", rel)
	if err != nil {
		return nil, err
	}
	return database.infoFromRows(ctx, row, row, nil)
}

// Info reads the current node, including local changes and conflicts.
func (database *Database) Info(ctx context.Context, targetPath string) (*Info, error) {
	relpath, err := database.localRelpath(targetPath)
	if err != nil {
		return nil, err
	}
	current, err := database.readNode(ctx, "NODES_CURRENT", relpath)
	if errors.Is(err, svn.ErrWCPathNotFound) {
		return nil, svn.NewError(svn.ErrWCPathNotFound, fmt.Sprintf("The node '%s' was not found.", absolutePath(filepath.Join(database.wcRoot, relpath))))
	}
	if err != nil {
		return nil, err
	}
	base, baseErr := database.readNode(ctx, "NODES_BASE", relpath)
	if baseErr != nil && !errors.Is(baseErr, svn.ErrWCPathNotFound) {
		return nil, baseErr
	}
	actual, err := database.readActual(ctx, relpath)
	if err != nil {
		return nil, err
	}
	return database.infoFromRows(ctx, current, base, actual)
}

func (database *Database) readNode(ctx context.Context, table, relpath string) (*nodeRow, error) {
	row := &nodeRow{}
	var err error
	switch table {
	case "NODES_CURRENT":
		prepared, prepErr := database.prepare(ctx, stmtNodeCurrent) //nolint:sqlclosecheck // statement cached in Database.statements
		if prepErr != nil {
			return nil, prepErr
		}
		err = scanNode(prepared.QueryRowContext(ctx, database.wcID, relpath), row)
	case "NODES_BASE":
		prepared, prepErr := database.prepare(ctx, stmtNodeBase) //nolint:sqlclosecheck // statement cached in Database.statements
		if prepErr != nil {
			return nil, prepErr
		}
		err = scanNode(prepared.QueryRowContext(ctx, database.wcID, relpath), row)
	default:
		query := `SELECT ` + nodeColumns + ` FROM ` + table + ` WHERE wc_id = ? AND local_relpath = ?`
		err = scanNode(database.sql.QueryRowContext(ctx, query, database.wcID, relpath), row)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, svn.NewError(svn.ErrWCPathNotFound, relpath)
	}
	if err != nil {
		return nil, err
	}
	return row, nil
}

func (database *Database) infoFromRows(ctx context.Context, current, base *nodeRow, actual *actualRow) (*Info, error) {
	return database.infoFromRowsWithLock(ctx, current, base, actual, false, nil)
}

func (database *Database) infoFromRowsWithLock(ctx context.Context, current, base *nodeRow, actual *actualRow, haveLock bool, preloadedLock *svn.Lock) (*Info, error) {
	bottom := base
	base, err := database.resolveLowerBase(ctx, current, base)
	if err != nil {
		return nil, err
	}

	metadata := current
	if current.presence == string(PresenceBaseDeleted) && base != nil {
		metadata = base
	}
	info, err := database.buildBaseNodeInfo(current, base, metadata, actual)
	if err != nil {
		return nil, err
	}
	if err = database.refineReplaceSchedule(ctx, info, current); err != nil {
		return nil, err
	}
	if err = database.populateNodeURLAndMoves(ctx, info, current, metadata); err != nil {
		return nil, err
	}
	database.populateNodeActual(info, actual)
	if haveLock {
		info.Lock = preloadedLock
		return info, nil
	}
	// A lock belongs to the BASE node, not to a copy of it.
	if bottom != nil {
		info.Lock, err = database.readLock(ctx, bottom.reposID, bottom.reposPath)
	}
	return info, err
}

func (database *Database) resolveLowerBase(ctx context.Context, current, base *nodeRow) (*nodeRow, error) {
	// A delete or replacement inside a copy covers the next lower layer,
	// not necessarily BASE (libsvn_wc/wc_db.c: read_info).
	if current.opDepth <= 1 || (current.presence != string(PresenceBaseDeleted) && current.opDepth != relpathDepth(current.relpath)) {
		return base, nil
	}
	lowerStmt, prepErr := database.prepare(ctx, stmtNodeLower) //nolint:sqlclosecheck // statement cached in Database.statements
	if prepErr != nil {
		return nil, prepErr
	}
	var lower nodeRow
	err := scanNode(lowerStmt.QueryRowContext(ctx, database.wcID, current.relpath, current.opDepth), &lower)
	if err == nil {
		if lower.presence != string(PresenceNormal) {
			return nil, nil
		}
		return &lower, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return base, nil
}

func (database *Database) buildBaseNodeInfo(current, base, metadata *nodeRow, actual *actualRow) (*Info, error) {
	kind, err := svn.ParseNodeKind(metadata.kind)
	if err != nil {
		return nil, svn.Wrap(svn.ErrWCCorrupt, err.Error(), err)
	}
	depth := svn.DepthInfinity
	if metadata.depth != "" {
		depth, err = svn.ParseDepth(metadata.depth)
		if err != nil {
			return nil, svn.Wrap(svn.ErrWCCorrupt, err.Error(), err)
		}
	}
	workingProps, baseProps, copied, err := decodeLayerProperties(current, base, metadata, actual)
	if err != nil {
		return nil, err
	}
	info := &Info{
		Path: filepath.Join(database.wcRoot, filepath.FromSlash(current.relpath)), RelativePath: current.relpath,
		Kind: kind, Presence: Presence(current.presence), Revision: metadata.revision,
		RepositoryPath: metadata.reposPath, RepositoryRoot: database.repository.Root, RepositoryUUID: database.repository.UUID,
		Depth: depth, OperationDepth: current.opDepth, ChangedRevision: metadata.changedRevision,
		ChangedAuthor: metadata.changedAuthor, SymlinkTarget: metadata.symlinkTarget,
		TranslatedSize: metadata.translatedSize, Copied: copied,
		CopyFromRevision: svn.InvalidRevnum,
		FileExternal:     metadata.fileExternal, WorkingProperties: workingProps, BaseProperties: baseProps,
		Schedule: scheduleFor(current, base),
	}
	if copied {
		info.CopyFromPath, info.CopyFromRevision = metadata.reposPath, metadata.revision
	}
	if metadata.changedDate != 0 {
		info.ChangedDate = time.UnixMicro(metadata.changedDate).UTC()
	}
	if metadata.lastModified != 0 {
		info.LastModified = time.UnixMicro(metadata.lastModified)
	}
	if metadata.checksum != "" {
		checksum, parseErr := svn.ParseChecksum(metadata.checksum)
		if parseErr != nil {
			return nil, svn.Wrap(svn.ErrWCCorrupt, parseErr.Error(), parseErr)
		}
		info.Checksum = &checksum
	}
	return info, nil
}

func decodeLayerProperties(current, base, metadata *nodeRow, actual *actualRow) (svn.Props, svn.Props, bool, error) {
	properties, err := parseNodeProperties(metadata.properties)
	if err != nil {
		return nil, nil, false, err
	}
	copied := metadata.opDepth > 0 && metadata.revision.IsValid()
	var baseProperties svn.Props
	switch {
	case base != nil && !copied:
		if base.properties == metadata.properties {
			baseProperties = cloneOrEmptyProps(properties)
		} else {
			baseProperties, err = parseNodeProperties(base.properties)
			if err != nil {
				return nil, nil, false, err
			}
		}
	case current.opDepth > 0 && !copied:
		baseProperties = make(svn.Props)
	default:
		baseProperties = cloneOrEmptyProps(properties)
	}
	if actual != nil && actual.properties != nil {
		properties, err = parseProperties(actual.properties)
		if err != nil {
			return nil, nil, false, err
		}
	}
	return properties, baseProperties, copied, nil
}

func parseNodeProperties(raw string) (svn.Props, error) {
	if raw == "" || raw == "()" {
		return make(svn.Props), nil
	}
	return parseProperties([]byte(raw))
}

func cloneOrEmptyProps(properties svn.Props) svn.Props {
	if len(properties) == 0 {
		return make(svn.Props)
	}
	return properties.Clone()
}

func (database *Database) refineReplaceSchedule(ctx context.Context, info *Info, current *nodeRow) error {
	if info.Schedule != ScheduleReplace || info.Copied {
		return nil
	}
	// A deletion below a replaced directory belongs to the old tree.
	hiddenStmt, prepErr := database.prepare(ctx, stmtNodeHiddenDelete) //nolint:sqlclosecheck // statement cached in Database.statements
	if prepErr != nil {
		return prepErr
	}
	var hidden int
	if scanErr := hiddenStmt.QueryRowContext(ctx, database.wcID, current.relpath, current.opDepth).Scan(&hidden); scanErr != nil {
		return fmt.Errorf("scan hidden delete: %w", scanErr)
	}
	if hidden != 0 {
		info.Schedule = ScheduleAdd
	}
	info.BaseProperties = make(svn.Props)
	return nil
}

func (database *Database) populateNodeURLAndMoves(ctx context.Context, info *Info, current, metadata *nodeRow) error {
	if metadata.reposPath == "" && metadata.reposID != 0 {
		info.URL = database.repository.Root
	} else if metadata.reposPath != "" {
		nodeURL, err := database.joinRepositoryURL(metadata.reposPath)
		if err != nil {
			return err
		}
		info.URL = nodeURL
	}
	if current.movedTo != "" {
		info.MovedTo = filepath.Join(database.wcRoot, filepath.FromSlash(current.movedTo))
	}
	if !current.movedHere {
		return nil
	}
	movedStmt, prepErr := database.prepare(ctx, stmtNodeMovedFrom) //nolint:sqlclosecheck // statement cached in Database.statements
	if prepErr != nil {
		return prepErr
	}
	var movedFrom string
	if scanErr := movedStmt.QueryRowContext(ctx, database.wcID, current.relpath).Scan(&movedFrom); scanErr != nil && !errors.Is(scanErr, sql.ErrNoRows) {
		return fmt.Errorf("scan moved_from: %w", scanErr)
	}
	if movedFrom != "" {
		info.MovedFrom = filepath.Join(database.wcRoot, filepath.FromSlash(movedFrom))
	}
	return nil
}

func (database *Database) joinRepositoryURL(reposPath string) (string, error) {
	var baseURL url.URL
	if database.repositoryURL != nil {
		baseURL = *database.repositoryURL
	} else {
		parsedURL, parseErr := url.Parse(database.repository.Root)
		if parseErr != nil {
			return "", fmt.Errorf("parse repository root URL: %w", parseErr)
		}
		baseURL = *parsedURL
	}
	baseURL.Path = strings.TrimSuffix(baseURL.Path, "/") + "/" + strings.TrimPrefix(reposPath, "/")
	baseURL.RawPath = ""
	return baseURL.String(), nil
}

func (database *Database) populateNodeActual(info *Info, actual *actualRow) {
	if actual == nil {
		return
	}
	info.Changelist, info.Conflict = actual.changelist, actual.conflict
	if info.Conflict == nil {
		return
	}
	parent := filepath.Dir(info.Path)
	if info.Path == database.wcRoot {
		parent = info.Path
	}
	info.Conflict.OldPath = database.conflictMarkerPath(parent, info.Conflict.OldPath)
	info.Conflict.NewPath = database.conflictMarkerPath(parent, info.Conflict.NewPath)
	info.Conflict.WorkingPath = database.conflictMarkerPath(parent, info.Conflict.WorkingPath)
	info.Conflict.PropertyPath = database.conflictMarkerPath(parent, info.Conflict.PropertyPath)
}

func (database *Database) conflictMarkerPath(parent, marker string) string {
	if marker == "" || filepath.IsAbs(marker) {
		return marker
	}
	// Older Go WCs stored just a basename, native skels use WC-relative paths.
	if strings.Contains(marker, "/") {
		parent = database.wcRoot
	}
	return filepath.Join(parent, filepath.FromSlash(marker))
}

func scheduleFor(current, base *nodeRow) Schedule {
	if current.presence == string(PresenceBaseDeleted) || current.opDepth > 0 && current.presence == string(PresenceNotPresent) {
		return ScheduleDelete
	}
	if current.opDepth == 0 {
		return ScheduleNormal
	}
	if current.revision.IsValid() && current.opDepth < relpathDepth(current.relpath) {
		return ScheduleAdd
	}
	if base != nil && base.presence != string(PresenceNotPresent) {
		return ScheduleReplace
	}
	return ScheduleAdd
}
