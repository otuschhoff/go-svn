package wc

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
	"github.com/otuschhoff/go-svn/svn/skel"
)

// UpdateOptions controls checkout, update, and switch operations.
type UpdateOptions struct {
	Format             int
	StorePristine      *bool
	Callbacks          *ra.Callbacks
	Depth              svn.Depth
	SetDepth           *svn.Depth
	Parents            bool
	IgnoreExternals    bool
	IgnoreAncestry     bool
	Force              bool
	AddsAsModification bool
	Accept             ConflictChoice
	ExternalDiff3      string // Explicitly trusted merge executable, run without a shell.
	SwitchURL          string
	switchTarget       string
	movedAncestor      string
	dirents            []svn.Dirent
	UseCommitTimes     bool
	Notify             notify.Func
}

// ConflictChoice selects how to resolve incoming conflicts.
type ConflictChoice uint8

// Conflict resolution choices; the default leaves conflicts for later resolution.
const (
	ConflictPostpone ConflictChoice = iota
	ConflictWorking
	ConflictBase
	ConflictMine
	ConflictTheirs
	ConflictMineConflict
	ConflictTheirsConflict
)

type updateEditor struct {
	database             *Database
	anchor               string
	repositoryBase       string
	repositoryTarget     string
	links                map[string]string
	options              UpdateOptions
	target               svn.Revnum
	aborted              bool
	corruptPath          string
	deleted              map[string]bool
	shadowDeleted        map[string]bool
	copySources          map[string]nodeRow
	original             map[string]nodeRow
	transactionOpen      bool
	shadowChanges        []notify.Notify
	skipped              []string
	externalObstructions []string
}

type entryMetadata struct {
	revision *svn.Revnum
	date     *int64
	author   *string
}

type updateDirectory struct {
	childEdited  bool
	entry        entryMetadata
	editor       *updateEditor
	path         string
	added        bool
	props        svn.Props
	baseProps    svn.Props
	workingProps svn.Props
	depth        svn.Depth
	localDeleted bool
	localAdded   bool
	adopted      bool
	conflicted   bool
	obstructed   bool
	existed      bool
	shadowed     bool
	shadowDepth  int
}

type updateFile struct {
	parent        *updateDirectory
	lockBroken    bool
	entry         entryMetadata
	editor        *updateEditor
	path          string
	added         bool
	props         svn.Props
	baseProps     svn.Props
	workingProps  svn.Props
	baseChecksum  *svn.Checksum
	baseRevision  svn.Revnum
	temporary     *os.File
	source        pristineReader
	textState     byte
	localModified bool
	localDeleted  bool
	localAdded    bool
	adopted       bool
	obstructed    bool
	conflicted    bool
	shadowed      bool
	shadowDepth   int
}

type updateWindows struct {
	file   *updateFile
	closed bool
}

// NewUpdateEditor starts an update transaction anchored at anchorPath.
// The caller must finish the edit with CloseEdit or AbortEdit.
func NewUpdateEditor(ctx context.Context, database *Database, anchorPath string, options UpdateOptions) (delta.Editor, error) {
	if database == nil || !database.writable {
		return nil, svn.NewError(svn.ErrWCNotLocked, "writable working copy required")
	}
	anchor, err := database.localRelpath(anchorPath)
	if err != nil {
		return nil, err
	}
	if options.Depth == svn.DepthUnknown {
		options.Depth = svn.DepthInfinity
	}
	repositoryBase := database.repositoryPathForAnchor(ctx, anchor)
	if options.SwitchURL != "" {
		var ok bool
		repositoryBase, ok = svnpath.URISkipAncestor(database.repository.Root, options.SwitchURL)
		if !ok {
			return nil, svn.NewError(svn.ErrWCInvalidSwitch, options.SwitchURL)
		}
	}
	if _, err := database.sql.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return nil, sqlTargetError("begin update at", anchor, err)
	}
	return &updateEditor{database: database, anchor: anchor, repositoryBase: repositoryBase, repositoryTarget: options.switchTarget, options: options, target: svn.InvalidRevnum, deleted: make(map[string]bool), copySources: make(map[string]nodeRow), original: make(map[string]nodeRow), transactionOpen: true}, nil
}

func (editor *updateEditor) SetTargetRevision(_ context.Context, revision svn.Revnum) error {
	editor.target = revision
	return nil
}

// A start-empty report supplies a complete property list (issue #1672).
func initialDirectoryProps(info *Info) svn.Props {
	if info.Presence == PresenceIncomplete {
		return make(svn.Props)
	}
	return info.BaseProperties.Clone()
}

func (editor *updateEditor) OpenRoot(ctx context.Context, _ svn.Revnum) (delta.DirEditor, error) {
	info, err := editor.database.Info(ctx, editor.localPath(""))
	if err != nil {
		return nil, err
	}
	depth := info.Depth
	if editor.options.SetDepth != nil && editor.repositoryTarget == "" {
		depth = *editor.options.SetDepth
	}
	return &updateDirectory{editor: editor, path: "", props: initialDirectoryProps(info), baseProps: info.BaseProperties.Clone(), workingProps: info.WorkingProperties.Clone(), depth: depth}, nil
}

// A skipped incoming file must be reported missing on the next update
// if this edit also removed the obstructing external's definition.
func (editor *updateEditor) retireFileExternal(ctx context.Context, name string) error {
	db := editor.database
	rel := editor.relpath(name)
	var active bool
	if err := db.sql.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM EXTERNALS WHERE wc_id=? AND local_relpath=?)", db.wcID, rel).Scan(&active); err != nil || active {
		return sqlTargetError("check file external", rel, err)
	}
	info, err := db.Info(ctx, editor.localPath(name))
	if err != nil {
		return err
	}
	s, err := db.statusForInfo(ctx, info)
	if err != nil {
		return err
	}
	if s.NodeStatus != StatusNormal || s.PropertyStatus == StatusModified || s.Conflicted {
		return svn.ErrWCLeftLocalMod
	}
	if _, err = db.sql.ExecContext(ctx, `UPDATE NODES SET presence='not-present',file_external=NULL,checksum=NULL,properties=NULL,repos_path=?,revision=? WHERE wc_id=? AND local_relpath=? AND op_depth=0 AND file_external=1`, editor.repositoryPath(name), editor.target, db.wcID, rel); err != nil {
		return sqlTargetError("retire file external", rel, err)
	}
	_, err = db.Enqueue(ctx, FileRemoveWork(rel))
	return err
}

func (editor *updateEditor) CloseEdit(ctx context.Context) error {
	if editor.aborted {
		return svn.NewError(svn.ErrCancelled, "update was aborted")
	}
	if err := editor.commitUpdate(ctx); err != nil {
		editor.rollback(ctx)
		return err
	}
	editor.transactionOpen = false
	if err := editor.database.syncPristines(ctx); err != nil {
		return err
	}
	if editor.options.Notify != nil {
		editor.options.Notify(notify.Notify{Action: notify.ActionUpdateCompleted, Path: editor.localPath(""), Revision: editor.target})
	}
	return nil
}

func (editor *updateEditor) commitUpdate(ctx context.Context) error {
	if err := editor.bumpRevisions(ctx); err != nil {
		return err
	}
	if err := editor.recordMissingChildren(ctx); err != nil {
		return err
	}
	if !editor.options.IgnoreExternals && editor.options.Depth == svn.DepthInfinity {
		if err := editor.database.collectExternals(ctx, editor.relpath(editor.repositoryTarget), editor.repositoryBase, editor.anchor); err != nil {
			return err
		}
		for _, name := range editor.externalObstructions {
			if err := editor.retireFileExternal(ctx, name); err != nil {
				return err
			}
		}
	}
	if err := editor.database.runWorkQueue(ctx); err != nil {
		return err
	}
	_, err := editor.database.sql.ExecContext(ctx, "COMMIT")
	return sqlError("commit working copy update", err)
}

func (editor *updateEditor) recordMissingChildren(ctx context.Context) error {
	for _, child := range editor.options.dirents {
		if !validCopyName(child.Path) {
			return svn.ErrBadFilename
		}
		if child.Kind != svn.NodeDir && editor.options.Depth == svn.DepthFiles {
			continue
		}
		parent := editor.relpath(editor.repositoryTarget)
		if _, err := editor.database.sql.ExecContext(ctx, `INSERT INTO NODES(wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind)
 SELECT wc_id,?,0,local_relpath,repos_id,?,revision,'not-present',? FROM NODES_BASE
 WHERE wc_id=? AND local_relpath=? AND presence='normal' AND kind='dir'
 ON CONFLICT(wc_id,local_relpath,op_depth) DO NOTHING`, path.Join(parent, child.Path), editor.repositoryPath(path.Join(editor.repositoryTarget, child.Path)), child.Kind.String(), editor.database.wcID, parent); err != nil {
			return sqlTargetError("record missing update child", child.Path, err)
		}
	}
	return nil
}

const updateTree = `WITH RECURSIVE tree(local_relpath, presence, level) AS (
 SELECT local_relpath, presence, 0 FROM NODES_BASE WHERE wc_id=?1 AND local_relpath=?2
 AND presence IN ('normal','incomplete')
 UNION ALL
 SELECT n.local_relpath,n.presence,t.level+1 FROM tree t JOIN NODES_BASE n
 ON n.wc_id=?1 AND n.parent_relpath=t.local_relpath
 WHERE t.presence IN ('normal','incomplete') AND COALESCE(n.file_external,0)=0
 AND n.local_relpath NOT IN (SELECT value FROM json_each(?5) WHERE value IS NOT NULL)
 AND (?3='infinity' OR (t.level=0 AND (?3='immediates' OR (?3='files' AND n.kind!='dir'))))
 ) `

// Like libsvn_wc/wc_db.c:bump_node_revision, visit BASE even for an empty edit.
func (editor *updateEditor) bumpRevisions(ctx context.Context) error {
	if !editor.target.IsValid() {
		return nil
	}
	db := editor.database
	target := editor.relpath(editor.repositoryTarget)
	if moved := editor.options.movedAncestor; moved != "" {
		if err := db.RecordTreeConflict(ctx, moved, svn.NodeDir, "moved-away", "edited", editor.target); err != nil {
			return err
		}
		if fn := editor.options.Notify; fn != nil {
			fn(notify.Notify{Action: notify.ActionTreeConflict, Path: moved, Kind: svn.NodeDir})
		}
	}
	depth := editor.options.Depth
	skipped, err := json.Marshal(editor.skipped)
	if err != nil {
		return fmt.Errorf("encode skipped update paths: %w", err)
	}
	args := []any{db.wcID, target, depth.String(), editor.target, string(skipped)}
	if _, err = db.sql.ExecContext(ctx, updateTree+`DELETE FROM NODES WHERE wc_id=?1 AND op_depth=0
 AND (presence='server-excluded' AND revision IS NOT ?4 OR presence='not-present' AND
 (revision IS NOT ?4 OR EXISTS (SELECT 1 FROM NODES_BASE p WHERE p.wc_id=?1 AND p.local_relpath=NODES.parent_relpath
 AND NODES.repos_path=trim(p.repos_path||'/'||ltrim(substr(NODES.local_relpath,length(p.local_relpath)+1),'/'),'/'))
 AND NOT EXISTS(SELECT 1 FROM ACTUAL_NODE a WHERE a.wc_id=?1 AND a.local_relpath=NODES.local_relpath AND a.conflict_data IS NOT NULL)))
 AND local_relpath IN (SELECT local_relpath FROM tree)`, args...); err != nil {
		return sqlTargetError("remove stale update markers under", target, err)
	}
	// A normal update follows links reported by Crawl; only switch rewrites their URLs.
	var switchRoot any
	if editor.options.SwitchURL != "" {
		switchRoot = editor.repositoryBase
	}
	args = append(args, switchRoot)
	if switchRoot != nil {
		if err = db.refreshSwitchedKeywords(ctx, args...); err != nil {
			return err
		}
	}
	_, err = db.sql.ExecContext(ctx, updateTree+`UPDATE NODES SET revision=?4,
 repos_path=CASE WHEN ?6 IS NULL THEN repos_path ELSE
 trim(?6 || '/' || ltrim(substr(local_relpath,length(?2)+1),'/'),'/') END
 WHERE wc_id=?1 AND op_depth=0 AND (revision IS NOT ?4 OR ?6 IS NOT NULL)
 AND local_relpath IN (SELECT local_relpath FROM tree)`, args...)
	return sqlTargetError("update base revisions under", target, err)
}

// Unchanged files may not receive an editor callback on switch. Close the
// query before looking up working properties on the same connection.
func (database *Database) refreshSwitchedKeywords(ctx context.Context, args ...any) error {
	rows, err := database.sql.QueryContext(ctx, updateTree+`SELECT local_relpath FROM NODES_BASE WHERE wc_id=?1 AND presence='normal' AND kind='file'
 AND local_relpath IN (SELECT local_relpath FROM tree) AND instr(properties,'svn:keywords')>0
 AND repos_path != trim(?6 || '/' || ltrim(substr(local_relpath,length(?2)+1),'/'),'/')`, args...)
	if err != nil {
		return sqlError("list switched keyword files", err)
	}
	defer func() { _ = rows.Close() }()
	var files []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return sqlError("scan switched keyword file", err)
		}
		files = append(files, name)
	}
	if err := rows.Close(); err != nil {
		return sqlError("close switched keyword query", err)
	}
	if err := rows.Err(); err != nil {
		return sqlError("iterate switched keyword files", err)
	}
	for _, name := range files {
		if err := database.queueKeywordRefresh(ctx, name); err != nil {
			return err
		}
	}
	return nil
}

func (database *Database) queueKeywordRefresh(ctx context.Context, name string) error {
	local, err := database.resolveWorkPath(name)
	if err != nil {
		return err
	}
	info, err := database.Info(ctx, local)
	if err != nil {
		return err
	}
	if info.OperationDepth != 0 || info.Conflict != nil || len(info.WorkingProperties[props.Keywords]) == 0 || len(info.WorkingProperties[props.Special]) != 0 {
		return nil
	}
	st, err := os.Lstat(local)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check switched keyword file %q: %w", name, err)
	}
	if !st.Mode().IsRegular() {
		return nil
	}
	_, err = database.Enqueue(ctx, FileInstallWork(name, false, false, name))
	return err
}

func (editor *updateEditor) AbortEdit(ctx context.Context) error {
	if editor.aborted {
		return nil
	}
	editor.aborted = true
	editor.rollback(ctx)
	// On a corrupt base, retry open directories from scratch, not the damaged file.
	if editor.corruptPath != "" && editor.target.IsValid() && editor.options.SwitchURL == "" {
		_, err := editor.database.sql.ExecContext(ctx, `UPDATE NODES SET presence='incomplete',revision=?
WHERE wc_id=? AND op_depth=0 AND kind='dir' AND presence IN ('normal','incomplete')
AND (local_relpath=? OR local_relpath LIKE ? ESCAPE '#')
AND (local_relpath='' OR instr(?,local_relpath||'/')=1)`, editor.target, editor.database.wcID, editor.relpath(editor.repositoryTarget), descendantPattern(editor.relpath(editor.repositoryTarget)), editor.corruptPath)
		return sqlTargetError("mark incomplete update ancestors for", editor.corruptPath, err)
	}
	return nil
}

func (editor *updateEditor) rollback(ctx context.Context) {
	if editor.transactionOpen {
		_, _ = editor.database.sql.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		editor.transactionOpen = false
	}
}

func (editor *updateEditor) relpath(editorPath string) string {
	return path.Join(editor.anchor, editorPath)
}

func (editor *updateEditor) localPath(editorPath string) string {
	return filepath.Join(editor.database.wcRoot, filepath.FromSlash(editor.relpath(editorPath)))
}

func (editor *updateEditor) rememberLink(name string, info *Info) {
	editor.original[name] = nodeRow{reposPath: info.RepositoryPath, revision: info.Revision}
	if editor.options.SwitchURL == "" && info.OperationDepth == 0 && info.RepositoryPath != editor.repositoryPath(name) {
		if editor.links == nil {
			editor.links = make(map[string]string)
		}
		editor.links[name] = info.RepositoryPath
	}
}

func (editor *updateEditor) repositoryPath(editorPath string) string {
	if len(editor.links) > 0 {
		for p := editorPath; p != ""; p = svnpath.RelpathDirname(p) {
			if base, ok := editor.links[p]; ok {
				return svnpath.RelpathJoin(base, strings.TrimPrefix(editorPath, p))
			}
		}
	}
	if editor.options.SwitchURL != "" && editor.repositoryTarget != "" {
		if editorPath == editor.repositoryTarget {
			return editor.repositoryBase
		}
		if relative, ok := strings.CutPrefix(editorPath, editor.repositoryTarget+"/"); ok {
			return path.Join(editor.repositoryBase, relative)
		}
	}
	return path.Join(editor.repositoryBase, editorPath)
}

func (editor *updateEditor) directoryDepth(editorPath string, current svn.Depth) svn.Depth {
	if editor.options.SetDepth == nil {
		return current
	}
	if *editor.options.SetDepth == svn.DepthInfinity {
		return svn.DepthInfinity
	}
	if editor.repositoryTarget == "" {
		return current
	}
	if editorPath == editor.repositoryTarget {
		return *editor.options.SetDepth
	}
	relative, ok := strings.CutPrefix(editorPath, editor.repositoryTarget+"/")
	if ok && *editor.options.SetDepth == svn.DepthImmediates && !strings.Contains(relative, "/") {
		return svn.DepthEmpty
	}
	return current
}

func copySourceKey(repositoryPath string, revision svn.Revnum) string {
	return strings.TrimPrefix(repositoryPath, "/") + "@" + strconv.FormatInt(int64(revision), 10)
}

func (editor *updateEditor) rememberCopySources(ctx context.Context, relpath string) ([]*skel.Node, error) {
	var removals []*skel.Node
	rows, err := editor.database.sql.QueryContext(ctx, `SELECT `+nodeColumns+` FROM NODES_BASE
		WHERE wc_id=? AND (local_relpath=? OR local_relpath LIKE ? ESCAPE '#') ORDER BY local_relpath DESC`, editor.database.wcID, relpath, descendantPattern(relpath))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var row nodeRow
		if err := scanNode(rows, &row); err != nil {
			return nil, err
		}
		editor.copySources[copySourceKey(row.reposPath, row.revision)] = row
		if row.presence == string(PresenceNormal) {
			// A replacement can re-add these paths before the removal queue runs.
			if name, ok := svnpath.RelpathSkipAncestor(editor.anchor, row.relpath); ok {
				editor.deleted[name] = true
			}
			item := FileRemoveWork(row.relpath)
			if row.kind == "dir" {
				item = DirectoryRemoveWork(row.relpath, false)
			}
			removals = append(removals, item)
		}
	}
	return removals, rows.Err()
}

func (editor *updateEditor) copySourceNode(ctx context.Context, source *delta.CopySource) (*nodeRow, error) {
	if source == nil || !source.Rev.IsValid() {
		return nil, nil
	}
	repositoryPath := source.Path
	if svnpath.IsURL(repositoryPath) {
		var ok bool
		repositoryPath, ok = svnpath.URISkipAncestor(editor.database.repository.Root, repositoryPath)
		if !ok {
			return nil, svn.NewError(svn.ErrRAIllegalURL, source.Path)
		}
	}
	repositoryPath = strings.TrimPrefix(repositoryPath, "/")
	if cached, ok := editor.copySources[copySourceKey(repositoryPath, source.Rev)]; ok {
		copy := cached
		return &copy, nil
	}
	row := &nodeRow{}
	err := editor.database.sql.QueryRowContext(ctx, `SELECT `+nodeColumns+` FROM NODES_BASE
		WHERE wc_id=? AND repos_path=? AND revision=? LIMIT 1`, editor.database.wcID, repositoryPath, source.Rev).Scan(
		&row.relpath, &row.opDepth, &row.reposID, &row.reposPath, &row.revision, &row.presence,
		&row.movedHere, &row.movedTo, &row.kind, &row.properties, &row.depth, &row.checksum,
		&row.symlinkTarget, &row.changedRevision, &row.changedDate, &row.changedAuthor,
		&row.translatedSize, &row.lastModified, &row.fileExternal,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return row, nil
}

func (editor *updateEditor) materializeCopyDirectory(ctx context.Context, editorPath string, source *delta.CopySource) (*nodeRow, error) {
	root, err := editor.copySourceNode(ctx, source)
	if err != nil || root == nil || root.kind != svn.NodeDir.String() || root.depth != svn.DepthInfinity.String() {
		return nil, err
	}
	sourcePath := root.reposPath
	byPath := make(map[string]nodeRow)
	rows, err := editor.database.sql.QueryContext(ctx, `SELECT `+nodeColumns+` FROM NODES_BASE
		WHERE wc_id=? AND (repos_path=? OR repos_path LIKE ? ESCAPE '#') ORDER BY repos_path`, editor.database.wcID, sourcePath, descendantPattern(sourcePath))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var row nodeRow
		if err := scanNode(rows, &row); err != nil {
			rows.Close()
			return nil, err
		}
		if row.revision != source.Rev {
			rows.Close()
			return nil, nil
		}
		byPath[row.reposPath] = row
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	for _, row := range editor.copySources {
		if row.revision == source.Rev && (row.reposPath == sourcePath || strings.HasPrefix(row.reposPath, sourcePath+"/")) {
			byPath[row.reposPath] = row
		}
	}
	if len(byPath) == 0 {
		return nil, nil
	}
	paths := make([]string, 0, len(byPath))
	for repositoryPath := range byPath {
		paths = append(paths, repositoryPath)
	}
	slices.SortFunc(paths, func(left, right string) int {
		if c := cmp.Compare(strings.Count(left, "/"), strings.Count(right, "/")); c != 0 {
			return c
		}
		return cmp.Compare(left, right)
	})
	for _, repositoryPath := range paths {
		row := byPath[repositoryPath]
		suffix := strings.TrimPrefix(strings.TrimPrefix(repositoryPath, sourcePath), "/")
		relpath := editor.relpath(path.Join(editorPath, suffix))
		parent := path.Dir(relpath)
		if parent == "." {
			parent = ""
		}
		presence := PresenceNormal
		if suffix == "" {
			presence = PresenceIncomplete
		}
		_, err := editor.database.sql.ExecContext(ctx, `INSERT INTO NODES
			(wc_id, local_relpath, op_depth, parent_relpath, repos_id, repos_path, revision, presence, kind, properties,
			depth, checksum, symlink_target, changed_revision, changed_date, changed_author, file_external)
			VALUES (?, ?, 0, ?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''),
			NULLIF(?, -1), NULLIF(?, 0), NULLIF(?, ''), ?)
			ON CONFLICT(wc_id, local_relpath, op_depth) DO UPDATE SET repos_id=excluded.repos_id, repos_path=excluded.repos_path,
			revision=excluded.revision, presence=excluded.presence, kind=excluded.kind, properties=excluded.properties,
			depth=excluded.depth, checksum=excluded.checksum, symlink_target=excluded.symlink_target,
			changed_revision=excluded.changed_revision, changed_date=excluded.changed_date, changed_author=excluded.changed_author,
			file_external=excluded.file_external`, editor.database.wcID, relpath, nullableParent(relpath, parent), editor.database.repository.ID,
			editor.repositoryPath(path.Join(editorPath, suffix)), editor.target, string(presence), row.kind, []byte(row.properties),
			row.depth, row.checksum, row.symlinkTarget, row.changedRevision, row.changedDate, row.changedAuthor, row.fileExternal)
		if err != nil {
			return nil, err
		}
		op := workFileInstall
		arguments := []string{relpath, boolString(editor.options.UseCommitTimes), "1"}
		if row.kind == svn.NodeDir.String() {
			op, arguments = workDirInstall, []string{relpath}
		}
		if _, err := editor.database.Enqueue(ctx, WorkItem(op, arguments...)); err != nil {
			return nil, err
		}
	}
	return root, nil
}

func (database *Database) repositoryPathForAnchor(ctx context.Context, anchor string) string {
	var repositoryPath string
	_ = database.sql.QueryRowContext(ctx, `SELECT COALESCE(repos_path, '') FROM NODES_CURRENT WHERE wc_id = ? AND local_relpath = ?`, database.wcID, anchor).Scan(&repositoryPath)
	return repositoryPath
}

// Preserve mixed-revision and switched children as separate copy roots.
func (db *Database) preserveBase(ctx context.Context, rel string) error {
	var hidden string
	err := db.sql.QueryRowContext(ctx, `SELECT local_relpath FROM NODES_BASE WHERE wc_id=? AND presence='server-excluded' AND local_relpath LIKE ? ESCAPE '#' LIMIT 1`, db.wcID, descendantPattern(rel)).Scan(&hidden)
	if err == nil {
		return svn.NewError(svn.ErrWCPathUnexpectedStatus, fmt.Sprintf("Cannot copy '%s' excluded by server", filepath.Join(db.wcRoot, filepath.FromSlash(hidden))))
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	_, err = db.sql.ExecContext(ctx, `WITH RECURSIVE copies(rel,origin,rev,layer,level) AS (
 SELECT local_relpath,repos_path,revision,?3,?3 FROM NODES_BASE WHERE wc_id=?1 AND local_relpath=?2
 UNION ALL
 SELECT n.local_relpath,n.repos_path,n.revision,
 CASE WHEN n.revision=p.rev AND n.repos_path=p.origin||substr(n.local_relpath,length(p.rel)+1) THEN p.layer ELSE p.level+1 END,p.level+1
 FROM NODES_BASE n JOIN copies p ON n.parent_relpath=p.rel WHERE n.wc_id=?1 AND n.presence='normal'
 )
 INSERT OR IGNORE INTO NODES(wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind,properties,depth,checksum,symlink_target,changed_revision,changed_date,changed_author)
 SELECT wc_id,local_relpath,layer,parent_relpath,repos_id,repos_path,revision,'normal',kind,properties,depth,checksum,symlink_target,changed_revision,changed_date,changed_author
 FROM NODES_BASE JOIN copies ON local_relpath=rel WHERE wc_id=?1`, db.wcID, rel, relpathDepth(rel))
	return err
}

func (directory *updateDirectory) DeleteEntry(ctx context.Context, name string, _ svn.Revnum) error {
	directory.childEdited = true
	if err := validateEditorPath(name); err != nil {
		return err
	}
	if directory.obstructed {
		return nil
	}
	relpath := directory.editor.relpath(name)
	directory.editor.deleted[name] = true
	removals, err := directory.editor.rememberCopySources(ctx, relpath)
	if err != nil {
		return err
	}
	info, infoErr := directory.editor.database.Info(ctx, directory.editor.localPath(name))
	if infoErr == nil {
		directory.editor.rememberLink(name, info)
		if info.Schedule == ScheduleReplace {
			base, err := directory.editor.database.readNode(ctx, "NODES_BASE", relpath)
			if err != nil {
				return err
			}
			directory.editor.original[name] = *base
		}
	}
	locallyModified := false
	reason := "edited"
	if infoErr == nil && info.Lock != nil {
		if err := directory.editor.database.RemoveLock(ctx, info.RepositoryPath); err != nil {
			return err
		}
	}
	if infoErr == nil && info.Schedule != ScheduleDelete && directory.shadowDepth != obstructedAncestor {
		if info.Kind == svn.NodeDir {
			if st, err := os.Lstat(directory.editor.localPath(name)); err == nil && !st.IsDir() {
				locallyModified, reason = true, "replaced"
			} else if err == nil {
				err = directory.editor.database.Diff(ctx, directory.editor.localPath(name), svn.DepthInfinity, func(context.Context, *Difference) error {
					locallyModified = true
					return nil
				})
				if err != nil {
					return err
				}
			}
		} else {
			status, err := directory.editor.database.statusForInfo(ctx, info)
			if err != nil {
				return err
			}
			locallyModified = status.TextStatus == StatusModified || status.PropertyStatus == StatusModified
			if status.TextStatus == StatusObstructed {
				locallyModified, reason = true, "replaced"
			}
		}
	}
	if infoErr == nil && info.Schedule == ScheduleReplace {
		locallyModified, reason = true, "replaced"
	}
	if directory.editor.options.Accept == ConflictTheirs && reason != "replaced" {
		locallyModified = false
	}
	if locallyModified {
		if err := directory.editor.database.preserveBase(ctx, relpath); err != nil {
			return err
		}
	}
	if _, err := directory.editor.database.sql.ExecContext(ctx, `DELETE FROM NODES WHERE wc_id = ? AND (local_relpath = ? OR local_relpath LIKE ? ESCAPE '#') AND op_depth = 0`, directory.editor.database.wcID, relpath, descendantPattern(relpath)); err != nil {
		return err
	}
	// A replacement's delete markers no longer hide anything once BASE is gone.
	if infoErr == nil && info.Schedule == ScheduleReplace && info.Kind == svn.NodeDir {
		db := directory.editor.database
		if _, err := db.sql.ExecContext(ctx, `DELETE FROM NODES WHERE wc_id=? AND local_relpath LIKE ? ESCAPE '#'
 AND op_depth=? AND presence='base-deleted' AND moved_to IS NULL`, db.wcID, descendantPattern(relpath), info.OperationDepth); err != nil {
			return err
		}
	}
	// The unchanged parent must report a deleted update target on its next crawl.
	if infoErr == nil && (name == directory.editor.repositoryTarget || directory.editor.database.isSwitched(ctx, info)) {
		db := directory.editor.database
		if _, err := db.sql.ExecContext(ctx, `INSERT INTO NODES
(wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind)
VALUES (?,?,0,?,?,?,?,'not-present',?)`, db.wcID, relpath, svnpath.RelpathDirname(relpath), db.repository.ID, info.RepositoryPath, directory.editor.target, info.Kind.String()); err != nil {
			return err
		}
	}
	if _, err := directory.editor.database.sql.ExecContext(ctx, `DELETE FROM EXTERNALS WHERE wc_id=? AND (def_local_relpath=? OR def_local_relpath LIKE ? ESCAPE '#')`, directory.editor.database.wcID, relpath, descendantPattern(relpath)); err != nil {
		return err
	}
	if directory.shadowDepth == obstructedAncestor && infoErr == nil {
		return directory.editor.closeShadow(ctx, name, info.Kind, 'D', obstructedAncestor)
	}
	if infoErr == nil && info.Schedule == ScheduleDelete {
		db := directory.editor.database
		if _, err := db.sql.ExecContext(ctx, `DELETE FROM NODES WHERE wc_id=? AND (local_relpath=? OR local_relpath LIKE ? ESCAPE '#') AND presence='base-deleted'`, db.wcID, relpath, descendantPattern(relpath)); err != nil {
			return err
		}
		if directory.deletedAncestor() != 0 {
			return directory.editor.closeShadow(ctx, name, info.Kind, 'D', directory.deletedAncestor())
		}
		reason = "deleted"
		if info.MovedTo != "" {
			reason = "moved-away"
		}
		if err := db.recordTreeConflict(ctx, directory.editor, name, info.Kind, reason, "deleted"); err != nil {
			return err
		}
		// The add half of a replacement must remain below the local deletion.
		if directory.editor.shadowDeleted == nil {
			directory.editor.shadowDeleted = make(map[string]bool)
		}
		directory.editor.shadowDeleted[name] = true
		directory.editor.notifyChange(name, info.Kind, false, false, true, false, 0, 0)
		return nil
	}
	if locallyModified {
		if directory.editor.shadowDeleted == nil {
			directory.editor.shadowDeleted = make(map[string]bool)
		}
		directory.editor.shadowDeleted[name] = true
		if err := directory.editor.database.recordTreeConflict(ctx, directory.editor, name, info.Kind, reason, "deleted"); err != nil {
			return err
		}
		if fn := directory.editor.options.Notify; fn != nil {
			fn(notify.Notify{Action: notify.ActionTreeConflict, Path: directory.editor.localPath(name), Kind: info.Kind})
		}
		return nil
	}
	// Only remove BASE children. Unversioned entries keep their directories alive.
	if infoErr == nil && len(removals) > 0 {
		if _, err := directory.editor.database.Enqueue(ctx, skel.NewList(removals...)); err != nil {
			return err
		}
	}
	if directory.editor.options.Notify != nil {
		directory.editor.options.Notify(notify.Notify{Action: notify.ActionUpdateDelete, Path: directory.editor.localPath(name)})
	}
	return nil
}

func (directory *updateDirectory) addShadowDepth(name string) int {
	if directory.editor.shadowDeleted[name] {
		return relpathDepth(directory.editor.relpath(name))
	}
	return directory.deletedAncestor()
}

func (directory *updateDirectory) deletedAncestor() int {
	if directory.shadowDepth != 0 {
		return directory.shadowDepth
	}
	if directory.localDeleted || directory.localAdded {
		return relpathDepth(directory.editor.relpath(directory.path))
	}
	return 0
}

// A wrong-kind ancestor shadows the edit without a working delete layer.
const obstructedAncestor = -1

// The delete op-root owns the conflict. Descendants advance BASE only.
func (editor *updateEditor) closeShadow(ctx context.Context, name string, kind svn.NodeKind, action byte, depth int) error {
	if editor.options.Accept == ConflictMineConflict && (action != 'U' || kind != svn.NodeDir) {
		editor.shadowChanges = append(editor.shadowChanges, notify.Notify{ContentState: action, Path: editor.relpath(name), Kind: kind})
	}
	if action == 'A' && editor.shadowDeleted[name] {
		// The editor sends a replacement as delete followed by add.
		db := editor.database
		rel := editor.relpath(name)
		actual, err := db.readActual(ctx, rel)
		if err != nil {
			return err
		}
		if actual == nil || actual.conflict == nil || !actual.conflict.Tree || actual.conflict.Data == nil || len(actual.conflict.Data.Children) != 2 {
			return svn.ErrWCCorrupt
		}
		c := actual.conflict
		records := skel.NewList()
		for _, record := range c.Data.Children[1].Children {
			if len(record.Children) == 0 || string(record.Children[0].Atom) != "tree" {
				records.Children = append(records.Children, record)
			}
		}
		conflict := skel.NewList(editor.conflictHeader(name, c.Left.Revision, c.Left.Kind, kind), records)
		tree := skel.NewList(skel.NewString("tree"), skel.NewList(), skel.NewString(c.TreeReason), skel.NewString("replaced"))
		if err := db.storeConflict(ctx, rel, conflict, tree); err != nil {
			return err
		}
	} else if action == 'A' && depth > 0 {
		db := editor.database
		if _, err := db.sql.ExecContext(ctx, `INSERT OR IGNORE INTO NODES(wc_id,local_relpath,op_depth,parent_relpath,presence,kind)
 SELECT wc_id,local_relpath,?,parent_relpath,'base-deleted',kind FROM NODES_BASE WHERE wc_id=? AND local_relpath=?`, depth, db.wcID, editor.relpath(name)); err != nil {
			return err
		}
	}
	if fn := editor.options.Notify; fn != nil {
		fn(notify.Notify{Action: notify.ActionUpdateShadowed, ContentState: action, Path: editor.localPath(name), Kind: kind})
	}
	return nil
}

// Leave a not-present BASE row so a skipped add is retried on the next crawl.
func (editor *updateEditor) skipConflictedAdd(ctx context.Context, name string, kind svn.NodeKind) (bool, error) {
	if editor.deleted[name] {
		return false, nil
	}
	db := editor.database
	rel := editor.relpath(name)
	actual, err := db.readActual(ctx, rel)
	if err != nil || actual == nil || actual.conflict == nil || !actual.conflict.Tree {
		return false, err
	}
	err = editor.rememberSkippedAdd(ctx, name, kind)
	if err == nil && editor.options.Notify != nil {
		editor.options.Notify(notify.Notify{Action: notify.ActionSkip, Path: editor.localPath(name), ContentState: 'C'})
	}
	return true, err
}

func (editor *updateEditor) rememberSkippedAdd(ctx context.Context, name string, kind svn.NodeKind) error {
	db := editor.database
	rel := editor.relpath(name)
	editor.skipped = append(editor.skipped, rel)
	_, err := db.sql.ExecContext(ctx, `INSERT OR IGNORE INTO NODES(wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind)
 VALUES(?,?,0,?,?,?,?,'not-present',?)`, db.wcID, rel, svnpath.RelpathDirname(rel), db.repository.ID, editor.repositoryPath(name), editor.target, kind.String())
	return err
}

// A plain local add can become a modification against an empty base.
func (editor *updateEditor) adoptAdd(ctx context.Context, info *Info, kind svn.NodeKind) (bool, error) {
	if !editor.options.AddsAsModification || info.Copied || info.Kind != kind || len(info.WorkingProperties[props.Special]) != 0 {
		return false, nil
	}
	st, err := os.Lstat(info.Path)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check local add: %w", err)
	}
	if (!st.IsDir() || kind != svn.NodeDir) && (!st.Mode().IsRegular() || kind != svn.NodeFile) {
		return false, nil
	}
	_, err = editor.database.sql.ExecContext(ctx, "DELETE FROM NODES WHERE wc_id=? AND local_relpath=? AND op_depth=? AND op_depth>0", editor.database.wcID, info.RelativePath, info.OperationDepth)
	return err == nil, err
}

func (directory *updateDirectory) AddDirectory(ctx context.Context, name string, source *delta.CopySource) (delta.DirEditor, error) {
	if strings.EqualFold(path.Base(name), ".svn") {
		return nil, svn.NewError(svn.ErrWCObstructedUpdate, fmt.Sprintf("Failed to add directory '%s': object of the same name as the administrative directory", directory.editor.localPath(name)))
	}
	if err := validateEditorPath(name); err != nil {
		return nil, err
	}
	if skip, err := directory.editor.skipConflictedAdd(ctx, name, svn.NodeDir); err != nil {
		return nil, err
	} else if skip {
		return noopUpdateDirectory(ctx)
	}
	depth := svn.DepthInfinity
	if name == directory.editor.repositoryTarget {
		depth = directory.editor.options.Depth
	} else if directory.depth == svn.DepthImmediates || directory.path == directory.editor.repositoryTarget && directory.editor.options.Depth == svn.DepthImmediates {
		depth = svn.DepthEmpty
	}
	if d := directory.addShadowDepth(name); d != 0 {
		directory.childEdited = true
		return &updateDirectory{editor: directory.editor, path: name, added: true, props: make(svn.Props), depth: depth, shadowDepth: d}, nil
	}
	if directory.obstructed {
		child := &updateDirectory{editor: directory.editor, path: name, added: true, props: make(svn.Props), depth: depth, obstructed: true, shadowed: true}
		if err := child.writeNode(ctx, PresenceIncomplete); err != nil {
			return nil, err
		}
		return child, nil
	}
	if info, err := directory.editor.database.Info(ctx, directory.editor.localPath(name)); err == nil {
		switch info.Schedule {
		case ScheduleDelete:
			return &updateDirectory{editor: directory.editor, path: name, props: info.BaseProperties.Clone(), baseProps: info.BaseProperties.Clone(), workingProps: info.WorkingProperties.Clone(), depth: directory.editor.directoryDepth(name, info.Depth), localDeleted: true}, nil
		case ScheduleAdd:
			adopt, err := directory.editor.adoptAdd(ctx, info, svn.NodeDir)
			if err != nil {
				return nil, err
			}
			child := &updateDirectory{editor: directory.editor, path: name, added: true, localAdded: !adopt, adopted: adopt, existed: adopt, workingProps: info.WorkingProperties, props: make(svn.Props), depth: depth}
			if err := child.writeNode(ctx, PresenceIncomplete); err != nil {
				return nil, err
			}
			return child, nil
		}
	}
	if st, err := os.Lstat(directory.editor.localPath(name)); err == nil && !directory.editor.deleted[name] {
		if st.IsDir() {
			if _, err := os.Lstat(filepath.Join(directory.editor.localPath(name), ".svn", "wc.db")); err == nil {
				if err := directory.editor.rememberSkippedAdd(ctx, name, svn.NodeDir); err != nil {
					return nil, err
				}
				if fn := directory.editor.options.Notify; fn != nil {
					fn(notify.Notify{Action: notify.ActionSkip, ContentState: 'W', Path: directory.editor.localPath(name)})
				}
				return delta.Noop().OpenRoot(ctx, directory.editor.target)
			} else if !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
		}
		child := &updateDirectory{editor: directory.editor, path: name, added: true, props: make(svn.Props), depth: depth, existed: true, obstructed: !directory.editor.options.Force || !st.IsDir()}
		if err := child.writeNode(ctx, PresenceIncomplete); err != nil {
			return nil, err
		}
		return child, nil
	}
	if source != nil {
		sourceNode, err := directory.editor.materializeCopyDirectory(ctx, name, source)
		if err != nil {
			return nil, err
		}
		if sourceNode != nil {
			properties, err := parseProperties([]byte(sourceNode.properties))
			if err != nil {
				return nil, err
			}
			return &updateDirectory{editor: directory.editor, path: name, added: true, props: properties.Clone(), baseProps: properties.Clone(), workingProps: properties.Clone(), depth: depth}, nil
		}
	}
	child := &updateDirectory{editor: directory.editor, path: name, added: true, props: make(svn.Props), depth: depth}
	if err := child.writeNode(ctx, PresenceIncomplete); err != nil {
		return nil, err
	}
	if _, err := directory.editor.database.Enqueue(ctx, WorkItem(workDirInstall, directory.editor.relpath(name))); err != nil {
		return nil, err
	}
	return child, nil
}

func (editor *updateEditor) skipUnresolved(info *Info) bool {
	c := info.Conflict
	if c == nil || c.Tree || !c.Text && !c.Property {
		return false
	}
	editor.skipped = append(editor.skipped, info.RelativePath)
	if fn := editor.options.Notify; fn != nil {
		fn(notify.Notify{Action: notify.ActionSkip, Path: info.Path, ContentState: 'C'})
	}
	return true
}

func (directory *updateDirectory) OpenDirectory(ctx context.Context, name string, _ svn.Revnum) (delta.DirEditor, error) {
	directory.childEdited = true
	if err := validateEditorPath(name); err != nil {
		return nil, err
	}
	if directory.obstructed {
		return noopUpdateDirectory(ctx)
	}
	info, err := directory.editor.database.Info(ctx, directory.editor.localPath(name))
	if err != nil {
		return directory.AddDirectory(ctx, name, nil)
	}
	if info.Conflict != nil {
		if _, err := directory.editor.database.statusForInfo(ctx, info); err != nil {
			return nil, err
		}
		if directory.editor.skipUnresolved(info) {
			return noopUpdateDirectory(ctx)
		}
	}
	directory.editor.rememberLink(name, info)
	if info.Schedule == ScheduleReplace {
		base, err := directory.editor.database.readNode(ctx, "NODES_BASE", directory.editor.relpath(name))
		if err != nil {
			return nil, err
		}
		directory.editor.original[name] = *base
	}
	if info.Conflict != nil && info.Conflict.Tree && info.OperationDepth > 0 {
		base, err := directory.editor.database.readNode(ctx, "NODES_BASE", directory.editor.relpath(name))
		if err != nil {
			return nil, err
		}
		baseProps, err := parseProperties([]byte(base.properties))
		if err != nil {
			return nil, err
		}
		return &updateDirectory{editor: directory.editor, path: name, added: true, localAdded: true, conflicted: true, props: baseProps.Clone(), baseProps: baseProps, workingProps: info.WorkingProperties.Clone(), depth: info.Depth}, nil
	}
	shadow := directory.deletedAncestor()
	if shadow == 0 && info.Schedule == ScheduleNormal {
		if st, err := os.Lstat(info.Path); err == nil && !st.IsDir() {
			if err := directory.editor.database.recordTreeConflict(ctx, directory.editor, name, svn.NodeDir, "obstructed", "edited"); err != nil {
				return nil, err
			}
			directory.editor.notifyChange(name, svn.NodeDir, false, false, true, false, 0, 0)
			shadow = obstructedAncestor
		}
	}
	return &updateDirectory{editor: directory.editor, path: name, props: initialDirectoryProps(info), baseProps: info.BaseProperties.Clone(), workingProps: info.WorkingProperties.Clone(), depth: directory.editor.directoryDepth(name, info.Depth), localDeleted: info.Schedule == ScheduleDelete || info.Schedule == ScheduleReplace, shadowDepth: shadow, conflicted: shadow == obstructedAncestor && directory.shadowDepth != obstructedAncestor}, nil
}

func (directory *updateDirectory) ChangeProp(_ context.Context, name string, value []byte) error {
	return directory.entry.changeProperty(directory.props, name, value)
}

func (directory *updateDirectory) AbsentDirectory(ctx context.Context, name string) error {
	return directory.absentNode(ctx, name, svn.NodeDir)
}

func (directory *updateDirectory) AddFile(ctx context.Context, name string, source *delta.CopySource) (delta.FileEditor, error) {
	if err := validateEditorPath(name); err != nil {
		return nil, err
	}
	if skip, err := directory.editor.skipConflictedAdd(ctx, name, svn.NodeFile); err != nil {
		return nil, err
	} else if skip {
		return noopUpdateFile(ctx)
	}
	if d := directory.addShadowDepth(name); d != 0 {
		directory.childEdited = true
		return &updateFile{editor: directory.editor, path: name, added: true, props: make(svn.Props), shadowDepth: d}, nil
	}
	if directory.obstructed {
		return &updateFile{editor: directory.editor, path: name, added: true, props: make(svn.Props), localModified: true, obstructed: true, shadowed: true}, nil
	}
	if info, err := directory.editor.database.Info(ctx, directory.editor.localPath(name)); err == nil {
		if info.FileExternal {
			directory.editor.externalObstructions = append(directory.editor.externalObstructions, name)
			if fn := directory.editor.options.Notify; fn != nil {
				fn(notify.Notify{Action: notify.ActionSkip, Path: info.Path})
			}
			return noopUpdateFile(ctx)
		}
		switch info.Schedule {
		case ScheduleDelete:
			return &updateFile{editor: directory.editor, path: name, props: info.BaseProperties.Clone(), baseProps: info.BaseProperties.Clone(), workingProps: info.WorkingProperties.Clone(), baseChecksum: info.Checksum, baseRevision: info.Revision, localDeleted: true}, nil
		case ScheduleAdd:
			adopt, err := directory.editor.adoptAdd(ctx, info, svn.NodeFile)
			if err != nil {
				return nil, err
			}
			return &updateFile{editor: directory.editor, path: name, added: true, props: make(svn.Props), localAdded: !adopt, adopted: adopt, localModified: adopt, workingProps: info.WorkingProperties}, nil
		}
	}
	if st, err := os.Lstat(directory.editor.localPath(name)); err == nil && !directory.editor.deleted[name] {
		return &updateFile{editor: directory.editor, path: name, added: true, props: make(svn.Props), localModified: true, obstructed: !directory.editor.options.Force || !st.Mode().IsRegular()}, nil
	}
	if sourceNode, err := directory.editor.copySourceNode(ctx, source); err == nil && sourceNode != nil {
		properties, err := parseProperties([]byte(sourceNode.properties))
		if err != nil {
			return nil, err
		}
		var checksum *svn.Checksum
		if sourceNode.checksum != "" {
			parsed, err := svn.ParseChecksum(sourceNode.checksum)
			if err != nil {
				return nil, err
			}
			checksum = &parsed
		}
		return &updateFile{editor: directory.editor, path: name, added: true, props: properties.Clone(), baseProps: properties.Clone(), workingProps: properties.Clone(), baseChecksum: checksum, baseRevision: source.Rev}, nil
	} else if err != nil && source != nil {
		return nil, err
	}
	return &updateFile{editor: directory.editor, path: name, added: true, props: make(svn.Props)}, nil
}

func (directory *updateDirectory) OpenFile(ctx context.Context, name string, _ svn.Revnum) (delta.FileEditor, error) {
	if err := validateEditorPath(name); err != nil {
		return nil, err
	}
	if directory.obstructed {
		return noopUpdateFile(ctx)
	}
	info, err := directory.editor.database.Info(ctx, directory.editor.localPath(name))
	if err != nil {
		return directory.AddFile(ctx, name, nil)
	}
	directory.editor.rememberLink(name, info)
	if directory.shadowDepth == obstructedAncestor {
		return &updateFile{editor: directory.editor, path: name, props: info.BaseProperties.Clone(), baseProps: info.BaseProperties, baseChecksum: info.Checksum, baseRevision: info.Revision, shadowDepth: obstructedAncestor}, nil
	}
	status, err := directory.editor.database.statusForInfo(ctx, info)
	if err != nil {
		return nil, err
	}
	if status.TextStatus == StatusObstructed && info.Schedule == ScheduleNormal {
		if err := directory.editor.database.recordTreeConflict(ctx, directory.editor, name, svn.NodeFile, "obstructed", "edited"); err != nil {
			return nil, err
		}
		directory.editor.notifyChange(name, svn.NodeFile, false, false, true, false, 0, 0)
		return &updateFile{editor: directory.editor, path: name, props: info.BaseProperties.Clone(), baseProps: info.BaseProperties, baseChecksum: info.Checksum, baseRevision: info.Revision, localModified: true, conflicted: true}, nil
	}
	if directory.editor.skipUnresolved(info) {
		return noopUpdateFile(ctx)
	}
	if info.Schedule == ScheduleReplace || info.Conflict != nil && info.Conflict.Tree && info.OperationDepth > 0 {
		base, err := directory.editor.database.readNode(ctx, "NODES_BASE", directory.editor.relpath(name))
		if err != nil {
			return nil, err
		}
		directory.editor.original[name] = *base
		var checksum *svn.Checksum
		if base.checksum != "" {
			parsed, err := svn.ParseChecksum(base.checksum)
			if err != nil {
				return nil, err
			}
			checksum = &parsed
		}
		baseProps, err := parseProperties([]byte(base.properties))
		if err != nil {
			return nil, err
		}
		return &updateFile{editor: directory.editor, path: name, added: true, props: baseProps.Clone(), baseProps: baseProps, workingProps: info.WorkingProperties.Clone(), baseChecksum: checksum, baseRevision: base.revision, localAdded: true, conflicted: info.Conflict != nil && info.Conflict.Tree}, nil
	}
	return &updateFile{editor: directory.editor, path: name, props: info.BaseProperties.Clone(), baseProps: info.BaseProperties.Clone(), workingProps: info.WorkingProperties.Clone(), baseChecksum: info.Checksum, baseRevision: info.Revision, parent: directory, localModified: status.TextStatus == StatusModified, localDeleted: info.Schedule == ScheduleDelete, shadowDepth: directory.deletedAncestor()}, nil
}

func validateEditorPath(name string) error {
	if name == "" {
		return nil
	}
	if strings.ContainsAny(name, "\\\x00") || path.IsAbs(name) || path.Clean(name) != name {
		return svn.NewError(svn.ErrBadFilename, fmt.Sprintf("unsafe editor path %q", name))
	}
	for _, component := range strings.Split(name, "/") {
		if component == ".." || strings.EqualFold(component, ".svn") {
			return svn.NewError(svn.ErrBadFilename, fmt.Sprintf("unsafe editor path %q", name))
		}
	}
	return nil
}

func (directory *updateDirectory) AbsentFile(ctx context.Context, name string) error {
	return directory.absentNode(ctx, name, svn.NodeFile)
}

func (directory *updateDirectory) Close(ctx context.Context) error {
	// Matches libsvn_wc/update_editor.c: close_directory leaves a non-target anchor alone.
	if directory.path == "" && directory.editor.repositoryTarget != "" {
		return nil
	}
	if err := directory.writeNode(ctx, PresenceNormal); err != nil {
		return err
	}
	if directory.shadowDepth != 0 {
		if directory.conflicted {
			return nil
		}
		if !directory.added && !propsEqual(directory.props, directory.baseProps) {
			directory.editor.shadowChanges = append(directory.editor.shadowChanges, notify.Notify{Path: directory.editor.relpath(directory.path)})
		}
		action := byte('A')
		if !directory.added {
			action = 'U'
		}
		return directory.editor.closeShadow(ctx, directory.path, svn.NodeDir, action, directory.shadowDepth)
	}
	var prop byte
	if !directory.added || directory.adopted {
		if err := directory.editor.database.reconcileUpdateProperties(ctx, directory.editor, directory.path, svn.NodeDir, directory.baseProps, directory.workingProps, directory.props, &prop); err != nil {
			return err
		}
	}
	// Opening a directory just to bump entry metadata is not an incoming edit.
	if directory.localDeleted && prop == 0 && !directory.childEdited {
		return nil
	}
	if directory.localDeleted {
		if err := directory.editor.database.recordTreeConflict(ctx, directory.editor, directory.path, svn.NodeDir, "deleted", "edited"); err != nil {
			return err
		}
	}
	if directory.localAdded && !directory.conflicted {
		if err := directory.editor.database.recordTreeConflict(ctx, directory.editor, directory.path, svn.NodeDir, "added", "added"); err != nil {
			return err
		}
	}
	if directory.obstructed {
		if err := directory.editor.database.insertDeleteLayer(ctx, directory.editor.relpath(directory.path)); err != nil {
			return err
		}
		if !directory.shadowed {
			if err := directory.editor.database.recordTreeConflict(ctx, directory.editor, directory.path, svn.NodeDir, "unversioned", "added"); err != nil {
				return err
			}
		}
	}
	directory.editor.notifyChange(directory.path, svn.NodeDir, directory.added, directory.existed, directory.localDeleted || directory.localAdded || directory.obstructed, directory.shadowed || directory.conflicted, 0, prop)
	if directory.localDeleted && directory.path == directory.editor.repositoryTarget && directory.editor.options.SwitchURL == "" {
		if _, err := directory.editor.database.movedChildren(ctx, directory.editor.relpath(directory.path), directory.editor.target, directory.editor.options.Notify); err != nil {
			return err
		}
	}
	if directory.localDeleted && prop == 0 && directory.editor.options.Accept == ConflictMineConflict {
		return directory.editor.replayMovedAdds(ctx, directory.path)
	}
	return nil
}

func noopUpdateDirectory(ctx context.Context) (delta.DirEditor, error) {
	return delta.Noop().OpenRoot(ctx, svn.InvalidRevnum)
}

func noopUpdateFile(ctx context.Context) (delta.FileEditor, error) {
	directory, err := noopUpdateDirectory(ctx)
	if err != nil {
		return nil, err
	}
	return directory.AddFile(ctx, "", nil)
}

func (directory *updateDirectory) writeNode(ctx context.Context, presence Presence) error {
	relpath := directory.editor.relpath(directory.path)
	parent := path.Dir(relpath)
	if parent == "." {
		parent = ""
	}
	_, err := directory.editor.database.sql.ExecContext(ctx, `INSERT INTO NODES
		(wc_id, local_relpath, op_depth, parent_relpath, repos_id, repos_path, revision, presence, kind, properties, depth, changed_revision, changed_date, changed_author)
		VALUES (?, ?, 0, ?, ?, ?, ?, ?, 'dir', ?, ?, COALESCE(?, ?), ?, ?)
		ON CONFLICT(wc_id, local_relpath, op_depth) DO UPDATE SET repos_id=excluded.repos_id, repos_path=excluded.repos_path,
		revision=excluded.revision, presence=excluded.presence, kind='dir', properties=excluded.properties, depth=excluded.depth,
		changed_revision=COALESCE(?, NODES.changed_revision), changed_date=COALESCE(excluded.changed_date, NODES.changed_date),
		changed_author=COALESCE(excluded.changed_author, NODES.changed_author)`, directory.editor.database.wcID, relpath, nullableParent(relpath, parent),
		directory.editor.database.repository.ID, directory.editor.repositoryPath(directory.path), directory.editor.target,
		string(presence), propertyBytes(directory.props), directory.depth.String(), directory.entry.revision, directory.editor.target, directory.entry.date, directory.entry.author, directory.entry.revision)
	return err
}

// update_editor.c:absent_node. Losing read access is a delete for an
// existing node, but an incoming add against a local addition.
func (directory *updateDirectory) absentNode(ctx context.Context, name string, kind svn.NodeKind) error {
	if err := validateEditorPath(name); err != nil {
		return err
	}
	if directory.obstructed {
		return nil
	}
	e := directory.editor
	db := e.database
	local := e.localPath(name)
	info, err := db.Info(ctx, local)
	if err != nil && !errors.Is(err, svn.ErrWCPathNotFound) {
		return err
	}
	if info != nil && info.Presence == PresenceNormal {
		switch {
		case info.FileExternal:
			if e.options.Notify != nil {
				e.options.Notify(notify.Notify{Action: notify.ActionSkip, Path: local})
			}
			return nil
		case info.Schedule == ScheduleNormal:
			if err := directory.DeleteEntry(ctx, name, info.Revision); err != nil {
				return err
			}
		case info.Schedule == ScheduleAdd && directory.deletedAncestor() == 0:
			if err := db.recordTreeConflict(ctx, e, name, kind, "added", "added"); err != nil {
				return err
			}
			e.notifyChange(name, kind, false, false, true, false, 0, 0)
		}
	}
	rel := e.relpath(name)
	_, err = db.sql.ExecContext(ctx, `INSERT OR REPLACE INTO NODES
 (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind)
 VALUES(?,?,0,?,?,?,?,'server-excluded',?)`, db.wcID, rel, svnpath.RelpathDirname(rel), db.repository.ID, e.repositoryPath(name), e.target, kind.String())
	return err
}
