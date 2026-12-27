package wc

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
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
	Started            func() // Called before the client connects, unless the target is skipped.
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
	movedEdited          bool // an edit in an anchor that is options.movedAncestor
	transactionOpen      bool
	workIDs              []int64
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
	parent       *updateDirectory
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
	notified     bool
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
	inlineData    []byte
	hasInline     bool
	sha1Hash      hash.Hash
	md5Hash       hash.Hash
	written       int64
	source        pristineReader
	textState     byte
	localModified bool
	localDeleted  bool
	localReplaced bool
	localAdded    bool
	adopted       bool
	obstructed    bool
	conflicted    bool
	shadowed      bool
	shadowDepth   int
}

type updateWindows struct {
	file      *updateFile
	buf       *bufio.Writer
	inlineBuf bytes.Buffer
	source    []byte
	closed    bool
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
	if err := database.beginImmediate(ctx); err != nil {
		return nil, sqlTargetError("begin update at", anchor, err)
	}
	if err := database.verifyNoWorkForPathLocked(ctx, svnpath.RelpathJoin(anchor, options.switchTarget)); err != nil {
		database.rollbackImmediate(ctx)
		return nil, err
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

// OpenRoot starts at the anchor. If that is deleted or replaced locally, the update
// asked for a node below it, so only BASE changes and there is no conflict.
//
// Ported from subversion/libsvn_wc/update_editor.c (1.15.0): open_root.
func (editor *updateEditor) OpenRoot(ctx context.Context, _ svn.Revnum) (delta.DirEditor, error) {
	current, err := editor.database.Info(ctx, editor.localPath(""))
	if err != nil {
		return nil, err
	}
	info, err := editor.database.BaseInfo(ctx, editor.localPath(""))
	if err != nil {
		return nil, err
	}
	if moved := editor.options.movedAncestor; moved != "" && moved != editor.localPath("") {
		if err := editor.conflictMovedAncestor(ctx); err != nil {
			return nil, err
		}
	}
	depth := info.Depth
	if editor.options.SetDepth != nil && editor.repositoryTarget == "" {
		depth = *editor.options.SetDepth
	}
	return &updateDirectory{editor: editor, path: "", props: initialDirectoryProps(info), baseProps: info.BaseProperties.Clone(), workingProps: current.WorkingProperties.Clone(), depth: depth, shadowDepth: current.OperationDepth}, nil
}

// A skipped incoming file must be reported missing on the next update
// if this edit also removed the obstructing external's definition.
func (editor *updateEditor) enqueueWork(ctx context.Context, item *skel.Node) error {
	id, err := editor.database.enqueueInTx(ctx, item)
	if err != nil {
		return err
	}
	editor.workIDs = append(editor.workIDs, id)
	return nil
}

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
	return editor.enqueueWork(ctx, FileRemoveWork(rel))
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
	if err := editor.database.runWorkEntriesInTx(ctx, editor.workIDs); err != nil {
		return err
	}
	err := editor.database.commitImmediate(ctx)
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

// CROSS JOIN forces SQLite to drive from tree t into NODES_BASE via I_NODES_PARENT
// (wc_id, parent_relpath) instead of flipping the join into an O(N^2) scan, and
// t.kind = 'dir' avoids probing children for leaf files.
const updateTree = `WITH RECURSIVE tree(local_relpath, presence, kind, level) AS (
 SELECT local_relpath, presence, kind, 0 FROM NODES_BASE WHERE wc_id=?1 AND local_relpath=?2
 AND presence IN ('normal','incomplete')
 UNION ALL
 SELECT n.local_relpath,n.presence,n.kind,t.level+1 FROM tree t CROSS JOIN NODES_BASE n
 ON n.wc_id=?1 AND n.parent_relpath=t.local_relpath
 WHERE t.kind='dir' AND t.presence IN ('normal','incomplete') AND COALESCE(n.file_external,0)=0
 AND n.local_relpath NOT IN (SELECT value FROM json_each(?5) WHERE value IS NOT NULL)
 AND (?3='infinity' OR (t.level=0 AND (?3='immediates' OR (?3='files' AND n.kind!='dir'))))
 ) `

// conflictMovedAncestor marks the moved-away directory that the update is anchored in.
func (editor *updateEditor) conflictMovedAncestor(ctx context.Context) error {
	if err := editor.database.RecordTreeConflict(ctx, editor.options.movedAncestor, svn.NodeDir, "moved-away", "edited", editor.target); err != nil {
		return err
	}
	editor.notifyMovedAncestor()
	return nil
}

// bumpMovedAncestor reports the conflict of a moved-away anchor, again after an edit,
// because the revision of a node in it changes.
func (editor *updateEditor) bumpMovedAncestor(ctx context.Context, target string) error {
	if editor.options.movedAncestor != editor.localPath("") {
		return nil
	}
	if _, err := editor.database.readNode(ctx, "NODES_BASE", target); err != nil {
		if errors.Is(err, svn.ErrWCPathNotFound) {
			return nil
		}
		return err
	}
	if !editor.movedEdited {
		return editor.conflictMovedAncestor(ctx)
	}
	editor.notifyMovedAncestor()
	return nil
}

func (editor *updateEditor) notifyMovedAncestor() {
	if fn := editor.options.Notify; fn != nil {
		fn(notify.Notify{Action: notify.ActionTreeConflict, Path: editor.options.movedAncestor, Kind: svn.NodeDir})
	}
}

// Like libsvn_wc/wc_db.c:bump_node_revision, visit BASE even for an empty edit.
func (editor *updateEditor) bumpRevisions(ctx context.Context) error {
	if !editor.target.IsValid() {
		return nil
	}
	db := editor.database
	target := editor.relpath(editor.repositoryTarget)
	if err := editor.bumpMovedAncestor(ctx, target); err != nil {
		return err
	}
	depth := editor.options.Depth
	// Fast path for full-WC non-switch updates with no skipped paths: avoids
	// running two 20k-row recursive CTEs + json_each when a flat op_depth=0
	// update over NODES is equivalent.
	if target == "" && depth == svn.DepthInfinity && len(editor.skipped) == 0 && editor.options.SwitchURL == "" {
		if done, fastErr := editor.bumpRevisionsFullWC(ctx); done || fastErr != nil {
			return fastErr
		}
	}
	skipped, err := json.Marshal(editor.skipped)
	if err != nil {
		return fmt.Errorf("encode skipped update paths: %w", err)
	}
	args := make([]any, 0, 6)
	args = append(args, db.wcID, target, depth.String(), editor.target, string(skipped))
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
		if err = editor.refreshSwitchedKeywords(ctx, args...); err != nil {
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

func (editor *updateEditor) bumpRevisionsFullWC(ctx context.Context) (bool, error) {
	db := editor.database
	// Only use the flat SQL update when the root itself is normal/incomplete
	// and there are no stale/excluded/non-normal BASE directories that would
	// stop the recursive CTE from descending.
	var hasSpecial bool
	err := db.sql.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM NODES WHERE wc_id=? AND op_depth=0 AND presence NOT IN ('normal','incomplete')
	)`, db.wcID).Scan(&hasSpecial)
	if err != nil {
		return false, sqlTargetError("check base presence under", "", err)
	}
	if hasSpecial {
		return false, nil
	}
	_, err = db.sql.ExecContext(ctx, `UPDATE NODES SET revision=?
		WHERE wc_id=? AND op_depth=0 AND COALESCE(file_external,0)=0 AND revision IS NOT ?`,
		editor.target, db.wcID, editor.target)
	return true, sqlTargetError("update base revisions under", "", err)
}

// Unchanged files may not receive an editor callback on switch. Close the
// query before looking up working properties on the same connection.
func (editor *updateEditor) refreshSwitchedKeywords(ctx context.Context, args ...any) error {
	rows, err := editor.database.sql.QueryContext(ctx, updateTree+`SELECT local_relpath FROM NODES_BASE WHERE wc_id=?1 AND presence='normal' AND kind='file'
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
		if err := editor.queueKeywordRefresh(ctx, name); err != nil {
			return err
		}
	}
	return nil
}

func (editor *updateEditor) queueKeywordRefresh(ctx context.Context, name string) error {
	local, err := editor.database.resolveWorkPath(name)
	if err != nil {
		return err
	}
	info, err := editor.database.Info(ctx, local)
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
	return editor.enqueueWork(ctx, FileInstallWork(name, false, false, name))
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
		editor.database.rollbackImmediate(ctx)
		editor.transactionOpen = false
	}
}

func (editor *updateEditor) relpath(editorPath string) string {
	return path.Join(editor.anchor, editorPath)
}

func (editor *updateEditor) localPath(editorPath string) string {
	return filepath.Join(editor.database.wcRoot, filepath.FromSlash(editor.relpath(editorPath)))
}

func (editor *updateEditor) rememberLink(ctx context.Context, name string, info *Info) error {
	editor.original[name] = nodeRow{reposPath: info.RepositoryPath, revision: info.Revision}
	reposPath := info.RepositoryPath
	if info.OperationDepth > 0 {
		base, err := editor.database.readNode(ctx, "NODES_BASE", editor.relpath(name))
		if errors.Is(err, svn.ErrWCPathNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		reposPath = base.reposPath
	}
	if editor.options.SwitchURL == "" && reposPath != editor.repositoryPath(name) {
		if editor.links == nil {
			editor.links = make(map[string]string)
		}
		editor.links[name] = reposPath
	}
	return nil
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
		return nil, sqlTargetError("list copy sources under", relpath, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var row nodeRow
		if err := scanNode(rows, &row); err != nil {
			return nil, sqlTargetError("scan copy source under", relpath, err)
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
	return removals, sqlTargetError("iterate copy sources under", relpath, rows.Err())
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
		return &cached, nil
	}
	row := &nodeRow{}
	err := scanNode(editor.database.sql.QueryRowContext(ctx, `SELECT `+nodeColumns+` FROM NODES_BASE
		WHERE wc_id=? AND repos_path=? AND revision=? LIMIT 1`, editor.database.wcID, repositoryPath, source.Rev), row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, sqlTargetError("read copy source", repositoryPath, err)
	}
	return row, nil
}

func (editor *updateEditor) directoryCopySources(ctx context.Context, sourcePath string, revision svn.Revnum) (map[string]nodeRow, error) {
	byPath := make(map[string]nodeRow)
	rows, err := editor.database.sql.QueryContext(ctx, `SELECT `+nodeColumns+` FROM NODES_BASE
		WHERE wc_id=? AND (repos_path=? OR repos_path LIKE ? ESCAPE '#') ORDER BY repos_path`, editor.database.wcID, sourcePath, descendantPattern(sourcePath))
	if err != nil {
		return nil, sqlTargetError("list directory copy sources under", sourcePath, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var row nodeRow
		if err := scanNode(rows, &row); err != nil {
			return nil, sqlTargetError("scan directory copy source under", sourcePath, err)
		}
		if row.revision != revision {
			return nil, sqlTargetError("close mixed-revision copy source", sourcePath, rows.Close())
		}
		byPath[row.reposPath] = row
	}
	if err := rows.Err(); err != nil {
		return nil, sqlTargetError("iterate directory copy sources under", sourcePath, err)
	}
	for _, row := range editor.copySources {
		if row.revision == revision && (row.reposPath == sourcePath || strings.HasPrefix(row.reposPath, sourcePath+"/")) {
			byPath[row.reposPath] = row
		}
	}
	return byPath, nil
}

func copyPathsParentFirst(byPath map[string]nodeRow) []string {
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
	return paths
}

func (editor *updateEditor) materializeCopyDirectory(ctx context.Context, editorPath string, source *delta.CopySource) (*nodeRow, error) {
	root, err := editor.copySourceNode(ctx, source)
	if err != nil || root == nil || root.kind != svn.NodeDir.String() || root.depth != svn.DepthInfinity.String() {
		return nil, err
	}
	sourcePath := root.reposPath
	byPath, err := editor.directoryCopySources(ctx, sourcePath, source.Rev)
	if err != nil || len(byPath) == 0 {
		return nil, err
	}
	for _, repositoryPath := range copyPathsParentFirst(byPath) {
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
			return nil, sqlTargetError("install copied node", relpath, err)
		}
		op := workFileInstall
		arguments := []string{relpath, boolString(editor.options.UseCommitTimes), "1"}
		if row.kind == svn.NodeDir.String() {
			op, arguments = workDirInstall, []string{relpath}
		}
		if err := editor.enqueueWork(ctx, WorkItem(op, arguments...)); err != nil {
			return nil, err
		}
	}
	return root, nil
}

func (database *Database) repositoryPathForAnchor(ctx context.Context, anchor string) string {
	var repositoryPath string
	_ = database.sql.QueryRowContext(ctx, `SELECT COALESCE(repos_path, '') FROM NODES_BASE WHERE wc_id = ? AND local_relpath = ?`, database.wcID, anchor).Scan(&repositoryPath)
	return repositoryPath
}

// Preserve mixed-revision and switched children as separate copy roots.
func (database *Database) preserveBase(ctx context.Context, rel string) error {
	var hidden string
	err := database.sql.QueryRowContext(ctx, `SELECT local_relpath FROM NODES_BASE WHERE wc_id=? AND presence='server-excluded' AND local_relpath LIKE ? ESCAPE '#' LIMIT 1`, database.wcID, descendantPattern(rel)).Scan(&hidden)
	if err == nil {
		return svn.NewError(svn.ErrWCPathUnexpectedStatus, fmt.Sprintf("Cannot copy '%s' excluded by server", filepath.Join(database.wcRoot, filepath.FromSlash(hidden))))
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return sqlTargetError("check server exclusions under", rel, err)
	}
	_, err = database.sql.ExecContext(ctx, `WITH RECURSIVE copies(rel,origin,rev,layer,level,node_kind) AS (
 SELECT local_relpath,repos_path,revision,?3,?3,kind FROM NODES_BASE WHERE wc_id=?1 AND local_relpath=?2
 UNION ALL
 SELECT n.local_relpath,n.repos_path,n.revision,
 CASE WHEN n.revision=p.rev AND n.repos_path=p.origin||substr(n.local_relpath,length(p.rel)+1) THEN p.layer ELSE p.level+1 END,p.level+1,n.kind
 FROM copies p CROSS JOIN NODES_BASE n ON n.wc_id=?1 AND n.parent_relpath=p.rel WHERE p.node_kind='dir' AND n.presence='normal'
 )
 INSERT OR IGNORE INTO NODES(wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind,properties,depth,checksum,symlink_target,changed_revision,changed_date,changed_author)
 SELECT wc_id,local_relpath,layer,parent_relpath,repos_id,repos_path,revision,'normal',kind,properties,depth,checksum,symlink_target,changed_revision,changed_date,changed_author
 FROM copies CROSS JOIN NODES_BASE ON wc_id=?1 AND local_relpath=rel`, database.wcID, rel, relpathDepth(rel))
	return sqlTargetError("preserve update base", rel, err)
}

func (directory *updateDirectory) DeleteEntry(ctx context.Context, name string, _ svn.Revnum) error {
	if err := validateEditorPath(name); err != nil {
		return err
	}
	if err := directory.markEdited(ctx); err != nil {
		return err
	}
	if directory.obstructed {
		return nil
	}
	editor := directory.editor
	relpath := editor.relpath(name)
	editor.deleted[name] = true
	removals, err := editor.rememberCopySources(ctx, relpath)
	if err != nil {
		return err
	}
	info, infoErr := directory.childInfo(ctx, name)
	if infoErr != nil {
		// Without a current node, drop BASE but leave the working tree alone.
		info, removals = nil, nil
	}
	reason, err := directory.prepareDelete(ctx, name, relpath, info)
	if err != nil {
		return err
	}
	if err = editor.deleteBase(ctx, name, relpath, info); err != nil {
		return err
	}
	if depth := directory.deletedAncestor(); info != nil && depth != 0 {
		return editor.deleteShadowed(ctx, name, relpath, info.Kind)
	}
	if info != nil && info.Schedule == ScheduleDelete {
		return directory.deleteLocallyDeleted(ctx, name, relpath, info)
	}
	if reason != "" {
		kind := svn.NodeUnknown
		if info != nil {
			kind = info.Kind
		}
		editor.markShadowDeleted(name)
		if err = editor.database.recordTreeConflict(ctx, editor, name, kind, reason, "deleted"); err != nil {
			return err
		}
		if fn := editor.options.Notify; fn != nil {
			fn(notify.Notify{Action: notify.ActionTreeConflict, Path: editor.localPath(name), Kind: kind})
		}
		return nil
	}
	return editor.queueDelete(ctx, name, removals)
}

// Only remove BASE children. Unversioned entries keep their directories alive.
func (editor *updateEditor) queueDelete(ctx context.Context, name string, removals []*skel.Node) error {
	if len(removals) > 0 {
		if err := editor.enqueueWork(ctx, skel.NewList(removals...)); err != nil {
			return err
		}
	}
	if fn := editor.options.Notify; fn != nil {
		fn(notify.Notify{Action: notify.ActionUpdateDelete, Path: editor.localPath(name)})
	}
	return nil
}

// childInfo reads the BASE node below a local deletion or replacement. The update leaves the nodes above it alone.
func (directory *updateDirectory) childInfo(ctx context.Context, name string) (*Info, error) {
	if directory.deletedAncestor() > 0 {
		return directory.editor.database.BaseInfo(ctx, directory.editor.localPath(name))
	}
	return directory.editor.database.Info(ctx, directory.editor.localPath(name))
}

// lowestLayer selects the lowest local layer of a node and its descendants.
// The bounds use the primary key: this runs once for each incoming deletion.
const lowestLayer = `s.wc_id=? AND (s.local_relpath=? OR s.local_relpath>? AND s.local_relpath<?)
 AND s.op_depth=(SELECT MIN(w.op_depth) FROM NODES w WHERE w.wc_id=s.wc_id AND w.local_relpath=s.local_relpath AND w.op_depth>0)`

// deleteShadowed removes the delete markers that hid a BASE node, but not those that hide a copy.
//
// Ported from subversion/libsvn_wc/wc_db.c (1.15.0): db_retract_parent_delete.
func (editor *updateEditor) deleteShadowed(ctx context.Context, name, relpath string, kind svn.NodeKind) error {
	db := editor.database
	args := []any{db.wcID, relpath, relpath + "/", relpath + "0"} // '0' follows '/'
	moves, err := db.movesFrom(ctx, relpath, args)
	if err != nil {
		return err
	}
	for _, move := range moves { // A move from here becomes a copy.
		if err := db.breakUpdateMove(ctx, move[0], move[1]); err != nil {
			return err
		}
	}
	if _, err := db.sql.ExecContext(ctx, `DELETE FROM NODES AS s WHERE s.presence='base-deleted' AND `+lowestLayer, args...); err != nil {
		return sqlTargetError("clear local delete markers under", relpath, err)
	}
	return editor.closeShadow(ctx, name, kind, 'D', 0)
}

// movesFrom returns the source and destination of each move in lowestLayer. It releases the query before the caller writes.
func (database *Database) movesFrom(ctx context.Context, relpath string, args []any) ([][2]string, error) {
	rows, err := database.sql.QueryContext(ctx, `SELECT s.local_relpath,s.moved_to FROM NODES s WHERE s.moved_to IS NOT NULL AND `+lowestLayer, args...)
	if err != nil {
		return nil, sqlTargetError("read moves from", relpath, err)
	}
	defer func() { _ = rows.Close() }()
	var moves [][2]string
	for rows.Next() {
		var move [2]string
		if err := rows.Scan(&move[0], &move[1]); err != nil {
			return nil, sqlTargetError("scan move from", relpath, err)
		}
		moves = append(moves, move)
	}
	return moves, sqlTargetError("read moves from", relpath, rows.Err())
}

func (directory *updateDirectory) prepareDelete(ctx context.Context, name, relpath string, info *Info) (string, error) {
	if info == nil {
		return "", nil
	}
	editor := directory.editor
	db := editor.database
	if err := editor.rememberLink(ctx, name, info); err != nil {
		return "", err
	}
	if info.Schedule == ScheduleReplace {
		base, err := db.readNode(ctx, "NODES_BASE", relpath)
		if err != nil {
			return "", err
		}
		editor.original[name] = *base
	}
	if info.Lock != nil {
		if err := db.RemoveLock(ctx, strings.TrimPrefix(info.Lock.Path, "/")); err != nil {
			return "", err
		}
	}
	if info.Schedule == ScheduleReplace {
		return "replaced", nil // The replacement stays without a copy of BASE.
	}
	var reason string
	if info.Schedule != ScheduleDelete && directory.deletedAncestor() == 0 {
		var err error
		reason, err = db.deleteConflictReason(ctx, info)
		if err != nil {
			return "", err
		}
	}
	if reason == "" || editor.options.Accept == ConflictTheirs && reason == "edited" {
		return "", nil
	}
	if reason == "obstructed" { // svn calls this an edit, but its own node must stay on disk.
		reason = "edited"
	}
	return reason, db.preserveBase(ctx, relpath)
}

func (database *Database) deleteConflictReason(ctx context.Context, info *Info) (string, error) {
	if info.Kind != svn.NodeDir {
		status, err := database.statusForInfo(ctx, info)
		if err != nil {
			return "", err
		}
		if status.TextStatus == StatusObstructed {
			return "obstructed", nil
		}
		if status.TextStatus == StatusModified || status.PropertyStatus == StatusModified {
			return "edited", nil
		}
		return "", nil
	}
	if st, err := os.Lstat(info.Path); err == nil {
		if !st.IsDir() {
			return "obstructed", nil
		}
		var reason string
		err = database.Diff(ctx, info.Path, svn.DepthInfinity, func(context.Context, *Difference) error {
			reason = "edited"
			return nil
		})
		return reason, err
	}
	return "", nil
}

func (editor *updateEditor) deleteBase(ctx context.Context, name, relpath string, info *Info) error {
	db := editor.database
	if _, err := db.sql.ExecContext(ctx, `DELETE FROM NODES WHERE wc_id = ? AND (local_relpath = ? OR local_relpath LIKE ? ESCAPE '#') AND op_depth = 0`, db.wcID, relpath, descendantPattern(relpath)); err != nil {
		return sqlTargetError("delete update base", relpath, err)
	}
	// A replacement's delete markers no longer hide anything once BASE is gone.
	if info != nil && info.Schedule == ScheduleReplace && info.Kind == svn.NodeDir {
		if _, err := db.sql.ExecContext(ctx, `DELETE FROM NODES WHERE wc_id=? AND local_relpath LIKE ? ESCAPE '#'
 AND op_depth=? AND presence='base-deleted' AND moved_to IS NULL`, db.wcID, descendantPattern(relpath), info.OperationDepth); err != nil {
			return sqlTargetError("clear replacement markers under", relpath, err)
		}
	}
	// The unchanged parent must report a deleted update target on its next crawl.
	if info != nil && (name == editor.repositoryTarget || info.Schedule == ScheduleNormal && !info.FileExternal && db.isSwitchedBase(ctx, relpath, info.RepositoryPath)) {
		if _, err := db.sql.ExecContext(ctx, `INSERT INTO NODES
(wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind)
VALUES (?,?,0,?,?,?,?,'not-present',?)`, db.wcID, relpath, svnpath.RelpathDirname(relpath), db.repository.ID, info.RepositoryPath, editor.target, info.Kind.String()); err != nil {
			return sqlTargetError("record deleted update target", relpath, err)
		}
	}
	// A folder of a local copy that covers BASE keeps its definitions.
	_, err := db.sql.ExecContext(ctx, `DELETE FROM EXTERNALS WHERE wc_id=? AND (def_local_relpath=? OR def_local_relpath LIKE ? ESCAPE '#')
 AND NOT EXISTS (SELECT 1 FROM NODES_CURRENT n WHERE n.wc_id=EXTERNALS.wc_id AND n.local_relpath=EXTERNALS.def_local_relpath AND n.op_depth>0 AND n.kind='dir' AND n.presence='normal')`, db.wcID, relpath, descendantPattern(relpath))
	return sqlTargetError("delete external definitions under", relpath, err)
}

func (directory *updateDirectory) deleteLocallyDeleted(ctx context.Context, name, relpath string, info *Info) error {
	db := directory.editor.database
	if _, err := db.sql.ExecContext(ctx, `DELETE FROM NODES WHERE wc_id=? AND (local_relpath=? OR local_relpath LIKE ? ESCAPE '#') AND presence='base-deleted'`, db.wcID, relpath, descendantPattern(relpath)); err != nil {
		return sqlTargetError("clear local delete markers under", relpath, err)
	}
	reason := "deleted"
	if info.MovedTo != "" {
		reason = "moved-away"
	}
	if err := db.recordTreeConflict(ctx, directory.editor, name, info.Kind, reason, "deleted"); err != nil {
		return err
	}
	directory.editor.markShadowDeleted(name)
	directory.editor.notifyChange(name, info.Kind, false, false, true, false, 0, 0)
	return nil
}

// The add half of a replacement must remain below the local deletion.
func (editor *updateEditor) markShadowDeleted(name string) {
	if editor.shadowDeleted == nil {
		editor.shadowDeleted = make(map[string]bool)
	}
	editor.shadowDeleted[name] = true
}

// addShadowDepth returns the layer for the delete marker of an added node: the one that covers BASE of its parent.
//
// Ported from subversion/libsvn_wc/wc_db.c (1.15.0): db_extend_parent_delete.
func (directory *updateDirectory) addShadowDepth(ctx context.Context, name string) (int, error) {
	db, rel := directory.editor.database, directory.editor.relpath(name)
	if directory.editor.shadowDeleted[name] {
		return relpathDepth(rel), nil
	}
	depth := directory.deletedAncestor()
	if depth <= 0 {
		return depth, nil
	}
	// An added parent has no node of this layer yet, but got its depth here. It can have a deeper local copy.
	err := db.sql.QueryRowContext(ctx, `SELECT MIN(?,COALESCE(MIN(op_depth),?)) FROM NODES WHERE wc_id=? AND local_relpath=? AND op_depth>0`, depth, depth, db.wcID, svnpath.RelpathDirname(rel)).Scan(&depth)
	return depth, sqlTargetError("read layer above parent of", rel, err)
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
		if err := editor.recordShadowReplacement(ctx, name, kind); err != nil {
			return err
		}
	} else if action == 'A' && depth > 0 {
		db := editor.database
		rel := editor.relpath(name)
		if _, err := db.sql.ExecContext(ctx, `INSERT OR IGNORE INTO NODES(wc_id,local_relpath,op_depth,parent_relpath,presence,kind)
 SELECT wc_id,local_relpath,?,parent_relpath,'base-deleted',kind FROM NODES_BASE WHERE wc_id=? AND local_relpath=?`, depth, db.wcID, rel); err != nil {
			return sqlTargetError("insert shadow delete layer for", rel, err)
		}
	}
	// An added directory was reported before its children.
	if kind != svn.NodeDir || action != 'A' {
		editor.notifyShadow(name, kind, action)
	}
	return nil
}

func (editor *updateEditor) notifyShadow(name string, kind svn.NodeKind, action byte) {
	if fn := editor.options.Notify; fn != nil {
		fn(notify.Notify{Action: notify.ActionUpdateShadowed, ContentState: action, Path: editor.localPath(name), Kind: kind})
	}
}

// The editor sends a replacement as delete followed by add. Keep non-tree conflicts.
func (editor *updateEditor) recordShadowReplacement(ctx context.Context, name string, kind svn.NodeKind) error {
	db := editor.database
	rel := editor.relpath(name)
	actual, err := db.readActual(ctx, rel)
	if err != nil {
		return err
	}
	if actual == nil || actual.conflict == nil || !actual.conflict.Tree || actual.conflict.Data == nil || len(actual.conflict.Data.Children) != 2 || actual.conflict.Data.Children[1] == nil {
		return svn.ErrWCCorrupt
	}
	c := actual.conflict
	records := skel.NewList()
	for _, record := range c.Data.Children[1].Children {
		if record == nil {
			return svn.ErrWCCorrupt
		}
		if len(record.Children) == 0 || skelAtom(record.Children[0]) != conflictKindTree {
			records.Children = append(records.Children, record)
		}
	}
	conflict := skel.NewList(editor.conflictHeader(name, c.Left.Revision, c.Left.Kind, kind), records)
	tree := skel.NewList(skel.NewString(conflictKindTree), skel.NewList(), skel.NewString(c.TreeReason), skel.NewString("replaced"))
	return db.storeConflict(ctx, rel, conflict, tree)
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
	return sqlTargetError("record skipped update add", rel, err)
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
	return err == nil, sqlTargetError("adopt local add", info.RelativePath, err)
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
	depth := directory.addDirectoryDepth(name)
	if d, err := directory.addShadowDepth(ctx, name); err != nil {
		return nil, err
	} else if d != 0 {
		if err := directory.markEdited(ctx); err != nil {
			return nil, err
		}
		directory.editor.notifyShadow(name, svn.NodeDir, 'A')
		return &updateDirectory{editor: directory.editor, parent: directory, path: name, added: true, props: make(svn.Props), depth: depth, shadowDepth: d, notified: true}, nil
	}
	if directory.obstructed {
		child := &updateDirectory{editor: directory.editor, path: name, added: true, props: make(svn.Props), depth: depth, obstructed: true, shadowed: true}
		return child.startAddition(ctx)
	}
	local := directory.editor.localPath(name)
	if info, err := directory.editor.database.Info(ctx, local); err == nil {
		switch info.Schedule {
		case ScheduleDelete:
			return &updateDirectory{editor: directory.editor, path: name, props: info.BaseProperties.Clone(), baseProps: info.BaseProperties.Clone(), workingProps: info.WorkingProperties.Clone(), depth: directory.editor.directoryDepth(name, info.Depth), localDeleted: true}, nil
		case ScheduleAdd:
			adopt, err := directory.editor.adoptAdd(ctx, info, svn.NodeDir)
			if err != nil {
				return nil, err
			}
			child := &updateDirectory{editor: directory.editor, path: name, added: true, localAdded: !adopt, adopted: adopt, existed: adopt, workingProps: info.WorkingProperties, props: make(svn.Props), depth: depth}
			return child.startAddition(ctx)
		case ScheduleNormal, ScheduleReplace:
			// Check the on-disk obstruction below.
		}
	}
	return directory.editor.addDirectoryOnDisk(ctx, name, local, depth, source)
}

func (directory *updateDirectory) addDirectoryDepth(name string) svn.Depth {
	if name == directory.editor.repositoryTarget {
		return directory.editor.options.Depth
	}
	if directory.depth == svn.DepthImmediates || directory.path == directory.editor.repositoryTarget && directory.editor.options.Depth == svn.DepthImmediates {
		return svn.DepthEmpty
	}
	return svn.DepthInfinity
}

func (directory *updateDirectory) startAddition(ctx context.Context) (delta.DirEditor, error) {
	if err := directory.writeNode(ctx, PresenceIncomplete); err != nil {
		return nil, err
	}
	// A local add taken over by the update is reported on close, with its property state.
	if !directory.adopted {
		directory.notifyAdded()
	}
	return directory, nil
}

// notifyAdded reports an added directory before its children, like add_directory
// in subversion/libsvn_wc/update_editor.c (1.15.0).
func (directory *updateDirectory) notifyAdded() {
	directory.notified = true
	directory.editor.notifyChange(directory.path, svn.NodeDir, true, directory.existed, directory.localAdded || directory.obstructed, directory.shadowed, 0, 0)
}

func (editor *updateEditor) addDirectoryOnDisk(ctx context.Context, name, local string, depth svn.Depth, source *delta.CopySource) (delta.DirEditor, error) {
	if st, err := os.Lstat(local); err == nil && !editor.deleted[name] {
		if st.IsDir() {
			if skip, skipErr := editor.skipNestedWorkingCopy(ctx, name, local); skipErr != nil || skip != nil {
				return skip, skipErr
			}
		}
		child := &updateDirectory{editor: editor, path: name, added: true, props: make(svn.Props), depth: depth, existed: true, obstructed: !editor.options.Force || !st.IsDir()}
		return child.startAddition(ctx)
	}
	sourceNode, err := editor.materializeCopyDirectory(ctx, name, source)
	if err != nil {
		return nil, err
	}
	if sourceNode != nil {
		properties, err := parseProperties([]byte(sourceNode.properties))
		if err != nil {
			return nil, err
		}
		child := &updateDirectory{editor: editor, path: name, added: true, props: properties.Clone(), baseProps: properties, workingProps: properties.Clone(), depth: depth}
		child.notifyAdded()
		return child, nil
	}
	child := &updateDirectory{editor: editor, path: name, added: true, props: make(svn.Props), depth: depth}
	if err := child.writeNode(ctx, PresenceIncomplete); err != nil {
		return nil, err
	}
	if err := editor.enqueueWork(ctx, WorkItem(workDirInstall, editor.relpath(name))); err != nil {
		return nil, err
	}
	child.notifyAdded()
	return child, nil
}

func (editor *updateEditor) skipNestedWorkingCopy(ctx context.Context, name, local string) (delta.DirEditor, error) {
	_, err := os.Lstat(filepath.Join(local, ".svn", "wc.db"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("check nested working copy %q: %w", name, err)
	}
	if err = editor.rememberSkippedAdd(ctx, name, svn.NodeDir); err != nil {
		return nil, err
	}
	if fn := editor.options.Notify; fn != nil {
		fn(notify.Notify{Action: notify.ActionSkip, ContentState: 'W', Path: local})
	}
	return delta.Noop().OpenRoot(ctx, editor.target)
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
	if err := validateEditorPath(name); err != nil {
		return nil, err
	}
	if directory.obstructed {
		return noopUpdateDirectory(ctx)
	}
	info, err := directory.childInfo(ctx, name)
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
	return directory.openVersionedDirectory(ctx, name, info)
}

func (directory *updateDirectory) openVersionedDirectory(ctx context.Context, name string, info *Info) (delta.DirEditor, error) {
	editor := directory.editor
	if err := editor.rememberLink(ctx, name, info); err != nil {
		return nil, err
	}
	treeConflict := info.Conflict != nil && info.Conflict.Tree && info.OperationDepth > 0
	var base *nodeRow
	if info.Schedule == ScheduleReplace || treeConflict {
		var err error
		base, err = editor.database.readNode(ctx, "NODES_BASE", editor.relpath(name))
		if err != nil {
			return nil, err
		}
		if info.Schedule == ScheduleReplace {
			editor.original[name] = *base
		}
	}
	if treeConflict {
		if base == nil {
			return nil, svn.ErrWCPathNotFound
		}
		baseProps, err := parseProperties([]byte(base.properties))
		if err != nil {
			return nil, err
		}
		return &updateDirectory{editor: editor, path: name, added: true, localAdded: true, conflicted: true, props: baseProps.Clone(), baseProps: baseProps, workingProps: info.WorkingProperties.Clone(), depth: info.Depth}, nil
	}
	shadow := directory.openDirectoryShadow(info)
	return &updateDirectory{editor: editor, parent: directory, path: name, props: initialDirectoryProps(info), baseProps: info.BaseProperties.Clone(), workingProps: info.WorkingProperties.Clone(), depth: editor.directoryDepth(name, info.Depth), localDeleted: info.Schedule == ScheduleDelete || info.Schedule == ScheduleReplace, shadowDepth: shadow, conflicted: shadow == obstructedAncestor && directory.shadowDepth != obstructedAncestor}, nil
}

func (directory *updateDirectory) openDirectoryShadow(info *Info) int {
	if shadow := directory.deletedAncestor(); shadow != 0 || info.Schedule != ScheduleNormal {
		return shadow
	}
	if st, err := os.Lstat(info.Path); err == nil && !st.IsDir() {
		return obstructedAncestor
	}
	return 0
}

func (directory *updateDirectory) ChangeProp(ctx context.Context, name string, value []byte) error {
	if svn.IsRegularProp(name) {
		if err := directory.markEdited(ctx); err != nil {
			return err
		}
	}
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
	if d, err := directory.addShadowDepth(ctx, name); err != nil {
		return nil, err
	} else if d != 0 {
		if err := directory.markEdited(ctx); err != nil {
			return nil, err
		}
		return &updateFile{editor: directory.editor, path: name, added: true, props: make(svn.Props), shadowDepth: d}, nil
	}
	if directory.obstructed {
		return &updateFile{editor: directory.editor, path: name, added: true, props: make(svn.Props), localModified: true, obstructed: true, shadowed: true}, nil
	}
	editor := directory.editor
	local := editor.localPath(name)
	info, err := editor.database.Info(ctx, local)
	if err == nil && info.FileExternal {
		editor.externalObstructions = append(editor.externalObstructions, name)
		if fn := editor.options.Notify; fn != nil {
			fn(notify.Notify{Action: notify.ActionSkip, Path: info.Path})
		}
		return noopUpdateFile(ctx)
	}
	if err == nil {
		switch info.Schedule {
		case ScheduleDelete:
			return &updateFile{editor: editor, path: name, props: info.BaseProperties.Clone(), baseProps: info.BaseProperties.Clone(), workingProps: info.WorkingProperties.Clone(), baseChecksum: info.Checksum, baseRevision: info.Revision, localDeleted: true}, nil
		case ScheduleAdd:
			adopt, err := editor.adoptAdd(ctx, info, svn.NodeFile)
			if err != nil {
				return nil, err
			}
			return &updateFile{editor: editor, path: name, added: true, props: make(svn.Props), localAdded: !adopt, adopted: adopt, localModified: adopt, workingProps: info.WorkingProperties}, nil
		case ScheduleNormal, ScheduleReplace:
			// Check the on-disk obstruction below.
		}
	}
	return editor.addFileOnDisk(ctx, name, local, source)
}

func (editor *updateEditor) addFileOnDisk(ctx context.Context, name, local string, source *delta.CopySource) (delta.FileEditor, error) {
	if st, err := os.Lstat(local); err == nil && !editor.deleted[name] {
		return &updateFile{editor: editor, path: name, added: true, props: make(svn.Props), localModified: true, obstructed: !editor.options.Force || !st.Mode().IsRegular()}, nil
	}
	sourceNode, err := editor.copySourceNode(ctx, source)
	if err != nil {
		return nil, err
	}
	if sourceNode == nil {
		return &updateFile{editor: editor, path: name, added: true, props: make(svn.Props)}, nil
	}
	properties, err := parseProperties([]byte(sourceNode.properties))
	if err != nil {
		return nil, err
	}
	checksum, err := updateBaseChecksum(sourceNode.checksum)
	if err != nil {
		return nil, err
	}
	return &updateFile{editor: editor, path: name, added: true, props: properties.Clone(), baseProps: properties, workingProps: properties.Clone(), baseChecksum: checksum, baseRevision: source.Rev}, nil
}

func updateBaseChecksum(value string) (*svn.Checksum, error) {
	if value == "" {
		return nil, nil
	}
	checksum, err := svn.ParseChecksum(value)
	if err != nil {
		return nil, err
	}
	return &checksum, nil
}

func (directory *updateDirectory) OpenFile(ctx context.Context, name string, _ svn.Revnum) (delta.FileEditor, error) {
	if err := validateEditorPath(name); err != nil {
		return nil, err
	}
	if directory.obstructed {
		return noopUpdateFile(ctx)
	}
	info, err := directory.childInfo(ctx, name)
	if err != nil {
		return directory.AddFile(ctx, name, nil)
	}
	if err = directory.editor.rememberLink(ctx, name, info); err != nil {
		return nil, err
	}
	if depth := directory.deletedAncestor(); depth != 0 {
		return &updateFile{editor: directory.editor, path: name, props: info.BaseProperties.Clone(), baseProps: info.BaseProperties, baseChecksum: info.Checksum, baseRevision: info.Revision, parent: directory, shadowDepth: depth}, nil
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
		return directory.editor.openReplacedFile(ctx, name, info)
	}
	return &updateFile{editor: directory.editor, path: name, props: info.BaseProperties.Clone(), baseProps: info.BaseProperties.Clone(), workingProps: info.WorkingProperties.Clone(), baseChecksum: info.Checksum, baseRevision: info.Revision, parent: directory, localModified: status.TextStatus == StatusModified, localDeleted: info.Schedule == ScheduleDelete}, nil
}

func (editor *updateEditor) openReplacedFile(ctx context.Context, name string, info *Info) (delta.FileEditor, error) {
	base, err := editor.database.readNode(ctx, "NODES_BASE", editor.relpath(name))
	if err != nil {
		return nil, err
	}
	editor.original[name] = *base
	checksum, err := updateBaseChecksum(base.checksum)
	if err != nil {
		return nil, err
	}
	baseProps, err := parseProperties([]byte(base.properties))
	if err != nil {
		return nil, err
	}
	return &updateFile{editor: editor, path: name, added: true, props: baseProps.Clone(), baseProps: baseProps, workingProps: info.WorkingProperties.Clone(), baseChecksum: checksum, baseRevision: base.revision, localAdded: true, localReplaced: true, conflicted: info.Conflict != nil && info.Conflict.Tree}, nil
}

func validateEditorPath(name string) error {
	if name == "" {
		return nil
	}
	if strings.ContainsAny(name, "\\\x00") || path.IsAbs(name) || path.Clean(name) != name {
		return svn.NewError(svn.ErrBadFilename, fmt.Sprintf("unsafe editor path %q", name))
	}
	for component := range strings.SplitSeq(name, "/") {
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
		if directory.shadowDepth != 0 && directory.childEdited && directory.editor.options.movedAncestor != directory.editor.localPath("") {
			directory.editor.notifyShadow("", svn.NodeDir, 'U')
		}
		return nil
	}
	if err := directory.writeNode(ctx, PresenceNormal); err != nil {
		return err
	}
	if directory.shadowDepth != 0 {
		return directory.closeShadow(ctx)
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
	if err := directory.recordDirectoryConflicts(ctx); err != nil {
		return err
	}
	if !directory.notified {
		directory.editor.notifyChange(directory.path, svn.NodeDir, directory.added, directory.existed, directory.localDeleted || directory.localAdded || directory.obstructed, directory.shadowed || directory.conflicted, 0, prop)
	}
	if directory.localDeleted {
		return directory.updateMovedChildren(ctx, prop)
	}
	return nil
}

// markEdited records a real incoming change for the directory and its parents,
// and only then the conflict of a directory deleted locally or obstructed by a file.
//
// Ported from subversion/libsvn_wc/update_editor.c (1.15.0): mark_directory_edited.
func (directory *updateDirectory) markEdited(ctx context.Context) error {
	if directory == nil || directory.childEdited {
		return nil
	}
	if err := directory.parent.markEdited(ctx); err != nil {
		return err
	}
	directory.childEdited = true
	if editor := directory.editor; directory.path == "" && editor.options.movedAncestor == editor.localPath("") {
		editor.movedEdited = true
		return editor.conflictMovedAncestor(ctx)
	}
	if directory.localDeleted && directory.shadowDepth == 0 {
		directory.notified = true
		if err := directory.editor.database.recordTreeConflict(ctx, directory.editor, directory.path, svn.NodeDir, "deleted", "edited"); err != nil {
			return err
		}
		directory.editor.notifyChange(directory.path, svn.NodeDir, directory.added, directory.existed, true, false, 0, 0)
		return nil
	}
	if directory.shadowDepth != obstructedAncestor || !directory.conflicted {
		return nil
	}
	editor := directory.editor
	if err := editor.database.recordTreeConflict(ctx, editor, directory.path, svn.NodeDir, "obstructed", "edited"); err != nil {
		return err
	}
	editor.notifyChange(directory.path, svn.NodeDir, false, false, true, false, 0, 0)
	return nil
}

func (directory *updateDirectory) closeShadow(ctx context.Context) error {
	if directory.conflicted {
		return nil
	}
	editor := directory.editor
	action := byte('A')
	if !directory.added {
		action = 'U'
		if !propsEqual(directory.props, directory.baseProps) {
			editor.shadowChanges = append(editor.shadowChanges, notify.Notify{Path: editor.relpath(directory.path)})
		}
		if !directory.childEdited {
			return nil
		}
	}
	return editor.closeShadow(ctx, directory.path, svn.NodeDir, action, directory.shadowDepth)
}

func (directory *updateDirectory) recordDirectoryConflicts(ctx context.Context) error {
	editor := directory.editor
	db := editor.database
	if directory.localDeleted && !directory.notified {
		if err := db.recordTreeConflict(ctx, editor, directory.path, svn.NodeDir, "deleted", "edited"); err != nil {
			return err
		}
	}
	if directory.localAdded && !directory.conflicted {
		if err := db.recordTreeConflict(ctx, editor, directory.path, svn.NodeDir, "added", "added"); err != nil {
			return err
		}
	}
	if !directory.obstructed {
		return nil
	}
	if err := db.insertDeleteLayer(ctx, editor.relpath(directory.path)); err != nil {
		return err
	}
	if directory.shadowed {
		return nil
	}
	return db.recordTreeConflict(ctx, editor, directory.path, svn.NodeDir, "unversioned", "added")
}

func (directory *updateDirectory) updateMovedChildren(ctx context.Context, prop byte) error {
	editor := directory.editor
	if directory.path == editor.repositoryTarget && editor.options.SwitchURL == "" {
		if _, err := editor.database.movedChildren(ctx, editor.relpath(directory.path), editor.target, editor.options.Notify); err != nil {
			return err
		}
	}
	if prop == 0 && editor.options.Accept == ConflictMineConflict {
		return editor.replayMovedAdds(ctx, directory.path)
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
	return sqlTargetError("write updated directory", relpath, err)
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
	normal := info != nil && info.Presence == PresenceNormal
	switch {
	case normal && info.FileExternal:
		if e.options.Notify != nil {
			e.options.Notify(notify.Notify{Action: notify.ActionSkip, Path: local})
		}
		return nil
	case normal && info.Schedule == ScheduleNormal:
		if err = directory.DeleteEntry(ctx, name, info.Revision); err != nil {
			return err
		}
	case normal && info.Schedule == ScheduleAdd && directory.deletedAncestor() == 0:
		if err = db.recordTreeConflict(ctx, e, name, kind, "added", "added"); err != nil {
			return err
		}
		e.notifyChange(name, kind, false, false, true, false, 0, 0)
	}
	rel := e.relpath(name)
	_, err = db.sql.ExecContext(ctx, `INSERT OR REPLACE INTO NODES
 (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind)
 VALUES(?,?,0,?,?,?,?,'server-excluded',?)`, db.wcID, rel, svnpath.RelpathDirname(rel), db.repository.ID, e.repositoryPath(name), e.target, kind.String())
	return sqlTargetError("record server-excluded node", rel, err)
}
