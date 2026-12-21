package wc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/otuschhoff/go-svn/svn"
)

type Presence string

const (
	PresenceNormal         Presence = "normal"
	PresenceIncomplete     Presence = "incomplete"
	PresenceNotPresent     Presence = "not-present"
	PresenceExcluded       Presence = "excluded"
	PresenceServerExcluded Presence = "server-excluded"
	PresenceBaseDeleted    Presence = "base-deleted"
)

type Schedule string

const (
	ScheduleNormal  Schedule = "normal"
	ScheduleAdd     Schedule = "add"
	ScheduleDelete  Schedule = "delete"
	ScheduleReplace Schedule = "replace"
)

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
	return &Info{Path: filepath.Join(database.wcRoot, filepath.FromSlash(rel)), RelativePath: rel, Presence: PresenceNotPresent,
		Revision: svn.InvalidRevnum, ChangedRevision: svn.InvalidRevnum, Kind: svn.NodeNone, Schedule: ScheduleNormal, Depth: svn.DepthUnknown, Conflict: row.conflict}, nil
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
	if err := visit(root); err != nil {
		return err
	}
	if root.Kind != svn.NodeDir || depth == svn.DepthEmpty {
		return nil
	}
	paths, err := database.versionedPaths(ctx, root.RelativePath, depth)
	if err != nil {
		return err
	}
	victims := map[string]*Status{}
	if err := database.addConflictVictims(ctx, root.RelativePath, depth, victims); err != nil {
		return err
	}
	for path := range victims {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	for i, path := range paths {
		if path == root.RelativePath || i > 0 && paths[i-1] == path {
			continue
		}
		info, err := database.InfoIncludingConflicts(ctx, filepath.Join(database.wcRoot, filepath.FromSlash(path)))
		if err != nil {
			return err
		}
		if info.Presence == PresenceServerExcluded || info.Presence == PresenceNotPresent && info.Conflict == nil {
			continue
		}
		if err := visit(info); err != nil {
			return err
		}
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

func (database *Database) Info(ctx context.Context, targetPath string) (*Info, error) {
	relpath, err := database.localRelpath(targetPath)
	if err != nil {
		return nil, err
	}
	current, err := database.readNode(ctx, "NODES_CURRENT", relpath)
	if errors.Is(err, svn.ErrWCPathNotFound) {
		return nil, svn.NewError(svn.ErrWCPathNotFound, fmt.Sprintf("The node '%s' was not found.", filepath.Join(database.wcRoot, relpath)))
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
	query := `SELECT ` + nodeColumns + ` FROM ` + table + ` WHERE wc_id = ? AND local_relpath = ?`
	row := &nodeRow{}
	err := database.sql.QueryRowContext(ctx, query, database.wcID, relpath).Scan(
		&row.relpath, &row.opDepth, &row.reposID, &row.reposPath, &row.revision, &row.presence,
		&row.movedHere, &row.movedTo, &row.kind, &row.properties, &row.depth, &row.checksum,
		&row.symlinkTarget, &row.changedRevision, &row.changedDate, &row.changedAuthor,
		&row.translatedSize, &row.lastModified, &row.fileExternal,
	)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("%w: %s", svn.ErrWCPathNotFound, relpath)
	}
	if err != nil {
		return nil, err
	}
	return row, nil
}

func (database *Database) infoFromRows(ctx context.Context, current, base *nodeRow, actual *actualRow) (*Info, error) {
	// A delete or replacement inside a copy covers the next lower layer,
	// not necessarily BASE (libsvn_wc/wc_db.c: read_info).
	if current.opDepth > 1 && (current.presence == string(PresenceBaseDeleted) || current.opDepth == relpathDepth(current.relpath)) {
		var lower nodeRow
		err := scanNode(database.sql.QueryRowContext(ctx, `SELECT `+nodeColumns+` FROM NODES WHERE wc_id=? AND local_relpath=? AND op_depth>0 AND op_depth<? ORDER BY op_depth DESC LIMIT 1`, database.wcID, current.relpath, current.opDepth), &lower)
		if err == nil {
			base = &lower
			if lower.presence != string(PresenceNormal) {
				base = nil
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	metadata := current
	if current.presence == string(PresenceBaseDeleted) && base != nil {
		metadata = base
	}
	kind, err := svn.ParseNodeKind(metadata.kind)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", svn.ErrWCCorrupt, err)
	}
	depth := svn.DepthInfinity
	if metadata.depth != "" {
		depth, err = svn.ParseDepth(metadata.depth)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", svn.ErrWCCorrupt, err)
		}
	}
	properties, err := parseProperties([]byte(metadata.properties))
	if err != nil {
		return nil, err
	}
	baseProperties := properties.Clone()
	copied := metadata.opDepth > 0 && metadata.revision.IsValid()
	if base != nil && !copied {
		baseProperties, err = parseProperties([]byte(base.properties))
		if err != nil {
			return nil, err
		}
	} else if current.opDepth > 0 && !copied {
		baseProperties = make(svn.Props)
	}
	if actual != nil && actual.properties != nil {
		properties, err = parseProperties(actual.properties)
		if err != nil {
			return nil, err
		}
	}
	info := &Info{
		Path: filepath.Join(database.wcRoot, filepath.FromSlash(current.relpath)), RelativePath: current.relpath,
		Kind: kind, Presence: Presence(current.presence), Revision: metadata.revision,
		RepositoryPath: metadata.reposPath, RepositoryRoot: database.repository.Root, RepositoryUUID: database.repository.UUID,
		Depth: depth, OperationDepth: current.opDepth, ChangedRevision: metadata.changedRevision,
		ChangedAuthor: metadata.changedAuthor, SymlinkTarget: metadata.symlinkTarget,
		TranslatedSize: metadata.translatedSize, Copied: copied,
		CopyFromRevision: svn.InvalidRevnum,
		FileExternal:     metadata.fileExternal, WorkingProperties: properties, BaseProperties: baseProperties,
	}
	if copied {
		info.CopyFromPath, info.CopyFromRevision = metadata.reposPath, metadata.revision
	}
	info.Schedule = scheduleFor(current, base)
	if info.Schedule == ScheduleReplace && !copied {
		// A deletion below a replaced directory belongs to the old tree.
		var hidden int
		err := database.sql.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM NODES WHERE wc_id=? AND local_relpath=? AND op_depth<? AND presence='base-deleted')`, database.wcID, current.relpath, current.opDepth).Scan(&hidden)
		if err != nil {
			return nil, err
		}
		if hidden != 0 {
			info.Schedule = ScheduleAdd
		}
		info.BaseProperties = make(svn.Props)
	}
	if metadata.changedDate != 0 {
		info.ChangedDate = time.UnixMicro(metadata.changedDate).UTC()
	}
	if metadata.lastModified != 0 {
		info.LastModified = time.UnixMicro(metadata.lastModified)
	}
	if metadata.checksum != "" {
		checksum, err := svn.ParseChecksum(metadata.checksum)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", svn.ErrWCCorrupt, err)
		}
		info.Checksum = &checksum
	}
	if metadata.reposPath == "" && metadata.reposID != 0 {
		info.URL = database.repository.Root
	} else if metadata.reposPath != "" {
		baseURL, err := url.Parse(database.repository.Root)
		if err != nil {
			return nil, err
		}
		baseURL.Path = strings.TrimSuffix(baseURL.Path, "/") + "/" + strings.TrimPrefix(metadata.reposPath, "/")
		info.URL = baseURL.String()
	}
	if current.movedTo != "" {
		info.MovedTo = filepath.Join(database.wcRoot, filepath.FromSlash(current.movedTo))
	}
	if current.movedHere {
		var movedFrom string
		err := database.sql.QueryRowContext(ctx, `SELECT local_relpath FROM NODES WHERE wc_id = ? AND moved_to = ? ORDER BY op_depth DESC LIMIT 1`, database.wcID, current.relpath).Scan(&movedFrom)
		if err != nil && err != sql.ErrNoRows {
			return nil, err
		}
		if movedFrom != "" {
			info.MovedFrom = filepath.Join(database.wcRoot, filepath.FromSlash(movedFrom))
		}
	}
	if actual != nil {
		info.Changelist, info.Conflict = actual.changelist, actual.conflict
		if info.Conflict != nil {
			parent := filepath.Dir(info.Path)
			if info.Path == database.wcRoot {
				parent = info.Path
			}
			info.Conflict.OldPath = database.conflictMarkerPath(parent, info.Conflict.OldPath)
			info.Conflict.NewPath = database.conflictMarkerPath(parent, info.Conflict.NewPath)
			info.Conflict.WorkingPath = database.conflictMarkerPath(parent, info.Conflict.WorkingPath)
			info.Conflict.PropertyPath = database.conflictMarkerPath(parent, info.Conflict.PropertyPath)
		}
	}
	info.Lock, err = database.readLock(ctx, metadata.reposID, metadata.reposPath)
	return info, err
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
