package wc

import (
	"bytes"
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/otuschhoff/go-svn/config"
	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

// StatusKind describes the state of a node, its text, or its properties.
type StatusKind string

// Status values apply to both working copy and repository changes.
const (
	StatusNone        StatusKind = "none"
	StatusNormal      StatusKind = "normal"
	StatusModified    StatusKind = "modified"
	StatusAdded       StatusKind = "added"
	StatusDeleted     StatusKind = "deleted"
	StatusReplaced    StatusKind = "replaced"
	StatusMissing     StatusKind = "missing"
	StatusObstructed  StatusKind = "obstructed"
	StatusConflicted  StatusKind = "conflicted"
	StatusIgnored     StatusKind = "ignored"
	StatusUnversioned StatusKind = "unversioned"
	StatusExternal    StatusKind = "external"
	StatusIncomplete  StatusKind = "incomplete"
)

// StatusOptions controls which paths to report and whether to check the repository.
type StatusOptions struct {
	Excluded             func(path string) // Report sparse or server-excluded nodes without probing disk.
	IncludeNotPresent    bool              // Report missing BASE children as deletions when copying a WC snapshot.
	IncludeHiddenDeletes bool              // Include the old tree below a replacement file for diff.
	Depth                svn.Depth
	Verbose              bool
	NoIgnore             bool
	IncludeExternals     bool
	ExternalStatus       func(path string, against svn.Revnum) // Finished a nested directory external.
	GlobalIgnores        []string
	Config               *config.Config
	ShowUpdates          bool
	Revision             *svn.Revnum
	Session              ra.Session
}

// Status describes a working copy path and any changes reported by the repository.
type Status struct {
	Path                     string
	RelativePath             string
	Kind                     svn.NodeKind
	NodeStatus               StatusKind
	TextStatus               StatusKind
	PropertyStatus           StatusKind
	HasProperties            bool
	Revision                 svn.Revnum
	ChangedRevision          svn.Revnum
	ChangedDate              time.Time
	ChangedAuthor            string
	RepositoryPath           string
	Copied                   bool
	Switched                 bool
	FileExternal             bool
	MovedFrom                string
	MovedTo                  string
	WCInfoLocked             bool
	Conflict                 *Conflict
	TreeConflicted           bool
	Conflicted               bool
	Changelist               string
	Lock                     *svn.Lock
	RepositoryStatus         StatusKind
	RepositoryTextStatus     StatusKind
	RepositoryPropertyStatus StatusKind
	RepositoryLock           *svn.Lock
}

var errShowUpdatesRequiresSession = errors.New("show updates requires an RA session")

// Status visits matching paths in relative path order until callback returns an error.
func (database *Database) Status(ctx context.Context, targetPath string, options StatusOptions, callback func(*Status) error) error {
	reportDepth := options.Depth
	if options.Depth == svn.DepthUnknown {
		options.Depth = svn.DepthInfinity
	}
	if options.GlobalIgnores == nil {
		clientConfig := options.Config
		if clientConfig == nil {
			clientConfig = config.New()
		} else if _, ok := clientConfig.File("config").Lookup("miscellany", "global-ignores"); !ok {
			clientConfig = config.New()
		}
		options.GlobalIgnores = clientConfig.GetList("miscellany", "global-ignores", nil)
	}
	targetRelpath, err := database.localRelpath(targetPath)
	if err != nil {
		return err
	}
	statuses, targetBelowDelete, err := database.versionedStatus(ctx, targetRelpath, &options)
	if err != nil {
		return err
	}
	if err := database.addUnversioned(ctx, targetRelpath, options, statuses); err != nil {
		return err
	}
	if err := database.addConflictVictims(ctx, targetRelpath, options.Depth, statuses); err != nil {
		return err
	}
	if options.ShowUpdates {
		if options.Session == nil {
			return errShowUpdatesRequiresSession
		}
		options.Depth = reportDepth
		if err := database.remoteStatus(ctx, targetPath, targetRelpath, options, statuses); err != nil {
			return err
		}
	}
	return reportStatuses(statuses, targetRelpath, targetBelowDelete, &options, callback)
}

func (database *Database) versionedStatus(ctx context.Context, targetRelpath string, options *StatusOptions) (map[string]*Status, bool, error) {
	if targetRelpath != "" && !options.ShowUpdates {
		if _, err := database.Info(ctx, filepath.Dir(filepath.Join(database.wcRoot, filepath.FromSlash(targetRelpath)))); err != nil {
			return nil, false, err
		}
	}
	versionedInfos, err := database.readSubtreeInfos(ctx, targetRelpath, options.Depth, options.IncludeHiddenDeletes)
	if err != nil {
		return nil, false, err
	}
	statuses := make(map[string]*Status, len(versionedInfos))
	targetBelowDelete := false
	for _, info := range versionedInfos {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		relpath := info.RelativePath
		if options.handleAbsent(info, statuses) {
			continue
		}
		status, statusErr := database.statusForInfo(ctx, info)
		if statusErr != nil {
			return nil, false, statusErr
		}
		if relpath == targetRelpath && info.Schedule == ScheduleDelete {
			targetBelowDelete = info.OperationDepth < relpathDepth(relpath)
		}
		statuses[relpath] = status
	}
	return statuses, targetBelowDelete, nil
}

func (options *StatusOptions) handleAbsent(info *Info, statuses map[string]*Status) bool {
	if info.Presence == PresenceExcluded || info.Presence == PresenceServerExcluded {
		if options.Excluded != nil {
			options.Excluded(info.Path)
		}
		return true
	}
	if info.Presence != PresenceNotPresent || info.OperationDepth != 0 {
		return false
	}
	if options.IncludeNotPresent {
		statuses[info.RelativePath] = &Status{Path: info.Path, RelativePath: info.RelativePath, Kind: info.Kind, NodeStatus: StatusDeleted, TextStatus: StatusDeleted}
	}
	return true
}

func reportStatuses(statuses map[string]*Status, targetRelpath string, targetBelowDelete bool, options *StatusOptions, callback func(*Status) error) error {
	paths := make([]string, 0, len(statuses))
	for relpath := range statuses {
		paths = append(paths, relpath)
	}
	slices.Sort(paths)
	target := statuses[targetRelpath]
	for _, relpath := range paths {
		status := statuses[relpath]
		if !options.Verbose && options.ShowUpdates && target != nil && target.NodeStatus == StatusDeleted &&
			(relpath != targetRelpath || targetBelowDelete) && status.NodeStatus == StatusDeleted && !status.Conflicted && status.RepositoryStatus == StatusNone {
			continue
		}
		if status.NodeStatus == StatusIgnored && !options.NoIgnore && relpath != targetRelpath && status.RepositoryStatus == StatusNone {
			continue
		}
		if !options.Verbose && status.Changelist == "" && !status.Conflicted &&
			status.NodeStatus == StatusNormal && status.PropertyStatus == StatusNormal &&
			!status.WCInfoLocked && !status.Switched && status.Lock == nil &&
			status.RepositoryStatus == StatusNone && status.RepositoryLock == nil {
			continue
		}
		if err := callback(status); err != nil {
			return err
		}
	}
	return nil
}

func (database *Database) remoteStatus(ctx context.Context, targetPath, targetRelpath string, options StatusOptions, statuses map[string]*Status) error {
	editor := &statusEditor{root: database.wcRoot, target: targetRelpath, statuses: statuses}
	revision := svn.InvalidRevnum
	if options.Revision != nil {
		revision = *options.Revision
	}
	target := ""
	if status := statuses[targetRelpath]; status == nil || status.Kind != svn.NodeDir || status.NodeStatus == StatusUnversioned {
		target = path.Base(targetRelpath)
		editor.target = strings.TrimSuffix(targetRelpath, target)
	}
	// libsvn_client/status.c: the report anchor itself may be gone at HEAD.
	kind, err := options.Session.CheckPath(ctx, "", svn.InvalidRevnum)
	if err != nil {
		return err
	}
	if kind == svn.NodeNone {
		for _, status := range statuses {
			if status.Revision.IsValid() && status.NodeStatus != StatusAdded {
				status.RepositoryStatus = StatusDeleted
			}
		}
		return nil
	}
	reporter, err := options.Session.DoStatus(ctx, target, revision, options.Depth, editor)
	if err != nil {
		return err
	}
	if err = database.Crawl(ctx, targetPath, options.Depth, reporter); err != nil {
		return err
	}
	// A deleted file no longer has a lock URL (DAV would return 404).
	if status := statuses[targetRelpath]; target != "" && status != nil && status.RepositoryStatus == StatusDeleted {
		return nil
	}
	return editor.addRepositoryLocks(ctx, options.Session, target, options.Depth)
}

func (editor *statusEditor) addRepositoryLocks(ctx context.Context, session ra.Session, target string, depth svn.Depth) error {
	if depth == svn.DepthUnknown {
		depth = svn.DepthInfinity
	}
	locks, err := session.GetLocks(ctx, target, depth)
	if err != nil || len(locks) == 0 {
		return err
	}
	locksByPath := make(map[string]*svn.Lock, len(locks))
	for _, lock := range locks {
		if lock != nil {
			locksByPath[strings.TrimPrefix(lock.Path, "/")] = lock
		}
	}
	for _, status := range editor.statuses {
		if lock, ok := locksByPath[status.RepositoryPath]; ok {
			status.RepositoryLock = lock
		}
	}
	return nil
}

type statusEditor struct {
	root     string
	target   string
	statuses map[string]*Status
}

func (editor *statusEditor) SetTargetRevision(context.Context, svn.Revnum) error { return nil }
func (editor *statusEditor) OpenRoot(context.Context, svn.Revnum) (delta.DirEditor, error) {
	return &statusDir{editor: editor}, nil
}
func (editor *statusEditor) CloseEdit(context.Context) error { return nil }
func (editor *statusEditor) AbortEdit(context.Context) error { return nil }

type statusDir struct {
	editor *statusEditor
	path   string
}

func (directory *statusDir) DeleteEntry(_ context.Context, name string, _ svn.Revnum) error {
	if err := validateEditorPath(name); err != nil {
		return err
	}
	directory.editor.mark(name, svn.NodeUnknown, StatusDeleted)
	return nil
}

func (directory *statusDir) AddDirectory(_ context.Context, name string, _ *delta.CopySource) (delta.DirEditor, error) {
	if err := validateEditorPath(name); err != nil {
		return nil, err
	}
	directory.editor.mark(name, svn.NodeDir, StatusAdded)
	return &statusDir{editor: directory.editor, path: name}, nil
}

func (directory *statusDir) OpenDirectory(_ context.Context, name string, _ svn.Revnum) (delta.DirEditor, error) {
	if err := validateEditorPath(name); err != nil {
		return nil, err
	}
	return &statusDir{editor: directory.editor, path: name}, nil
}

// Matches libsvn_wc/status.c: change_dir_prop and change_file_prop count only regular props.
func (directory *statusDir) ChangeProp(_ context.Context, name string, _ []byte) error {
	if !svn.IsRegularProp(name) {
		return nil
	}
	directory.editor.mark(directory.path, svn.NodeDir, StatusModified).RepositoryPropertyStatus = StatusModified
	return nil
}
func (directory *statusDir) AbsentDirectory(context.Context, string) error { return nil }
func (directory *statusDir) AddFile(_ context.Context, name string, _ *delta.CopySource) (delta.FileEditor, error) {
	if err := validateEditorPath(name); err != nil {
		return nil, err
	}
	directory.editor.mark(name, svn.NodeFile, StatusAdded)
	return &statusFile{editor: directory.editor, path: name}, nil
}

func (directory *statusDir) OpenFile(_ context.Context, name string, _ svn.Revnum) (delta.FileEditor, error) {
	if err := validateEditorPath(name); err != nil {
		return nil, err
	}
	return &statusFile{editor: directory.editor, path: name}, nil
}
func (directory *statusDir) AbsentFile(context.Context, string) error { return nil }
func (directory *statusDir) Close(context.Context) error              { return nil }

type statusFile struct {
	editor *statusEditor
	path   string
}

func (file *statusFile) ApplyTextDelta(context.Context, *svn.Checksum) (delta.WindowHandler, error) {
	file.editor.mark(file.path, svn.NodeFile, StatusModified).RepositoryTextStatus = StatusModified
	return delta.WindowHandlerFunc(func(*delta.Window) error { return nil }), nil
}

func (file *statusFile) ChangeProp(_ context.Context, name string, _ []byte) error {
	if !svn.IsRegularProp(name) {
		return nil
	}
	file.editor.mark(file.path, svn.NodeFile, StatusModified).RepositoryPropertyStatus = StatusModified
	return nil
}
func (file *statusFile) Close(context.Context, *svn.Checksum) error { return nil }

func (editor *statusEditor) mark(name string, kind svn.NodeKind, item StatusKind) *Status {
	relpath := path.Join(editor.target, name)
	if item == StatusAdded || item == StatusDeleted {
		parent, _ := path.Split(relpath)
		if dir := editor.statuses[strings.TrimSuffix(parent, "/")]; dir != nil {
			dir.RepositoryTextStatus = StatusModified
			if dir.RepositoryStatus == StatusNone {
				dir.RepositoryStatus = StatusModified
			}
		}
	}
	status := editor.statuses[relpath]
	if status == nil {
		status = &Status{Path: filepath.Join(editor.root, filepath.FromSlash(relpath)), RelativePath: relpath, Kind: kind, Revision: svn.InvalidRevnum, ChangedRevision: svn.InvalidRevnum, NodeStatus: StatusNone, TextStatus: StatusNone, PropertyStatus: StatusNone, RepositoryStatus: StatusNone}
		editor.statuses[relpath] = status
	} else if status.Kind == svn.NodeUnknown && kind != svn.NodeUnknown {
		status.Kind = kind
	}
	// Matches libsvn_wc/status.c: close_file/close_directory give adds precedence.
	if item == StatusAdded && status.RepositoryStatus == StatusDeleted {
		status.RepositoryStatus = StatusReplaced
	} else if item != StatusModified || status.RepositoryStatus == StatusNone {
		status.RepositoryStatus = item
	}
	return status
}

func (database *Database) versionedPaths(ctx context.Context, target string, depth svn.Depth) ([]string, error) {
	rows, err := database.sql.QueryContext(ctx, `SELECT local_relpath, kind FROM NODES_CURRENT WHERE wc_id = ? ORDER BY local_relpath`, database.wcID)
	if err != nil {
		return nil, sqlTargetError("query versioned paths under", target, err)
	}
	defer func() { _ = rows.Close() }()
	var result []string
	files := map[string]bool{}
	for rows.Next() {
		var candidate, kind string
		if err := rows.Scan(&candidate, &kind); err != nil {
			return nil, sqlTargetError("scan versioned path under", target, err)
		}
		// A replacement file hides deleted descendants of the old directory.
		if i := strings.LastIndexByte(candidate, '/'); i >= 0 && files[candidate[:i]] {
			files[candidate] = true
			continue
		}
		if kind == svn.NodeFile.String() {
			files[candidate] = true
		}
		if withinDepth(target, candidate, depth, kind != svn.NodeDir.String()) {
			result = append(result, candidate)
		}
	}
	return result, rows.Err()
}

// A merge can conflict on a path which never existed in this working copy.
func (database *Database) addConflictVictims(ctx context.Context, target string, depth svn.Depth, statuses map[string]*Status) error {
	victims, err := database.conflictVictimPaths(ctx, target, depth, statuses)
	if err != nil {
		return err
	}
	for _, rel := range victims {
		row, err := database.readActual(ctx, rel)
		if err != nil {
			return err
		}
		if row == nil || row.conflict == nil || !row.conflict.Tree {
			continue
		}
		c := row.conflict
		if !withinDepth(target, rel, depth, c.Left.Kind != svn.NodeDir && c.Right.Kind != svn.NodeDir) {
			continue
		}
		status, err := database.treeConflictStatus(ctx, rel, c, statuses[rel])
		if err != nil {
			return err
		}
		statuses[rel] = status
	}
	return nil
}

func (database *Database) conflictVictimPaths(ctx context.Context, target string, depth svn.Depth, statuses map[string]*Status) ([]string, error) {
	rows, err := database.sql.QueryContext(ctx, "SELECT local_relpath FROM ACTUAL_NODE WHERE wc_id=? AND conflict_data IS NOT NULL", database.wcID)
	if err != nil {
		return nil, sqlTargetError("query conflict victims under", target, err)
	}
	defer func() { _ = rows.Close() }()
	var victims []string
	for rows.Next() {
		var rel string
		if err := rows.Scan(&rel); err != nil {
			return nil, sqlTargetError("scan conflict victim under", target, err)
		}
		if s := statuses[rel]; (s == nil || s.NodeStatus == StatusUnversioned || s.NodeStatus == StatusIgnored) && withinDepth(target, rel, depth, true) {
			victims = append(victims, rel)
		}
	}
	return victims, sqlTargetError("iterate conflict victims under", target, rows.Err())
}

func (database *Database) treeConflictStatus(ctx context.Context, rel string, c *Conflict, existing *Status) (*Status, error) {
	localPath := filepath.Join(database.wcRoot, filepath.FromSlash(rel))
	item := StatusUnversioned
	// A replacement file hides ordinary children, but not their tree conflicts.
	if existing == nil {
		info, err := database.Info(ctx, localPath)
		if err != nil && !errors.Is(err, svn.ErrWCPathNotFound) {
			return nil, err
		}
		if info != nil && info.Schedule == ScheduleDelete {
			return database.statusForInfo(ctx, info)
		}
		item = StatusMissing
	}
	return &Status{
		Path: localPath, RelativePath: rel,
		Kind: svn.NodeNone, Revision: svn.InvalidRevnum, ChangedRevision: svn.InvalidRevnum,
		NodeStatus: item, TextStatus: StatusNone, PropertyStatus: StatusNone, RepositoryStatus: StatusNone,
		Conflict: c, TreeConflicted: true, Conflicted: true,
	}, nil
}

func (database *Database) statusForInfo(ctx context.Context, info *Info) (*Status, error) {
	status, err := database.scheduledStatus(ctx, info)
	if err != nil {
		return nil, err
	}
	status.checkConflictMarkers(info)
	status.HasProperties = len(info.WorkingProperties) != 0
	if info.Schedule != ScheduleDelete {
		status.PropertyStatus = propertyStatus(info.BaseProperties, info.WorkingProperties)
	}
	if info.Schedule != ScheduleDelete && info.Presence != PresenceNotPresent && info.Presence != PresenceExcluded && info.Presence != PresenceServerExcluded {
		filesystemStatus, err := database.filesystemStatus(ctx, info)
		if err != nil {
			return nil, err
		}
		status.applyFilesystemStatus(filesystemStatus)
	}
	if info.Conflict != nil && info.Conflict.Property {
		status.PropertyStatus = StatusConflicted
		if status.NodeStatus == StatusAdded && status.Copied {
			status.NodeStatus = StatusConflicted
			status.TextStatus = StatusNormal
		}
	}
	if info.Conflict != nil && info.Conflict.Text {
		status.NodeStatus = StatusConflicted
		status.TextStatus = StatusConflicted
	}
	status.Switched = database.isSwitched(ctx, info)
	if info.Kind == svn.NodeDir {
		status.WCInfoLocked, _ = database.isWCLocked(ctx, info.RelativePath)
	}
	return status, nil
}

func (database *Database) scheduledStatus(ctx context.Context, info *Info) (*Status, error) {
	status := &Status{
		Path: info.Path, RelativePath: info.RelativePath, Kind: info.Kind,
		NodeStatus: StatusNormal, TextStatus: StatusNormal, PropertyStatus: StatusNormal,
		Revision: info.Revision, ChangedRevision: info.ChangedRevision, ChangedDate: info.ChangedDate, ChangedAuthor: info.ChangedAuthor,
		RepositoryPath: info.RepositoryPath, RepositoryStatus: StatusNone,
		Copied: info.Copied, FileExternal: info.FileExternal, MovedFrom: info.MovedFrom, MovedTo: info.MovedTo,
		Changelist: info.Changelist, Lock: info.Lock,
	}
	switch info.Schedule {
	case ScheduleNormal:
		// Keep the initial status.
	case ScheduleAdd:
		// libsvn_wc/status.c: only the operation root is an addition.
		if !info.Copied || info.OperationDepth == relpathDepth(info.RelativePath) {
			status.NodeStatus, status.TextStatus = StatusAdded, StatusAdded
		}
	case ScheduleDelete:
		if status.Copied {
			status.Revision, status.ChangedRevision, status.ChangedAuthor = svn.InvalidRevnum, svn.InvalidRevnum, ""
		}
		status.NodeStatus, status.TextStatus = StatusDeleted, StatusDeleted
	case ScheduleReplace:
		status.NodeStatus, status.TextStatus = StatusReplaced, StatusReplaced
		base, err := database.readNode(ctx, "NODES_BASE", info.RelativePath)
		if errors.Is(err, svn.ErrWCPathNotFound) {
			status.Revision = svn.InvalidRevnum
			break
		}
		if err != nil {
			return nil, err
		}
		status.Revision = base.revision
	}
	if info.Presence == PresenceIncomplete {
		status.NodeStatus = StatusIncomplete
		if info.OperationDepth > 0 {
			status.Copied = false
			status.Revision = svn.InvalidRevnum
		}
	}
	return status, nil
}

// Removing all marker files is also a manual resolution.
func (status *Status) checkConflictMarkers(info *Info) {
	c := info.Conflict
	if c == nil {
		return
	}
	gone := func(p string) bool {
		if p == "" {
			return true
		}
		_, err := os.Lstat(p)
		return errors.Is(err, os.ErrNotExist)
	}
	if c.Text && (c.OldPath != "" || c.NewPath != "" || c.WorkingPath != "") && gone(c.OldPath) && gone(c.NewPath) && gone(c.WorkingPath) {
		c.Text = false
	}
	if c.Property && c.PropertyPath != "" && gone(c.PropertyPath) {
		c.Property = false
	}
	if !c.Text && !c.Property && !c.Tree {
		info.Conflict = nil
		return
	}
	status.Conflicted = true
	status.TreeConflicted = c.Tree
	status.Conflict = c
	if status.NodeStatus == StatusNormal && (c.Text || c.Property) {
		status.NodeStatus = StatusConflicted
	}
}

func (status *Status) applyFilesystemStatus(item StatusKind) {
	if item == StatusNormal {
		return
	}
	status.TextStatus = item
	unavailable := item == StatusObstructed || item == StatusMissing
	if unavailable && status.Copied {
		status.Revision = svn.InvalidRevnum
		status.Copied = false
	}
	if status.NodeStatus != StatusIncomplete && (status.NodeStatus == StatusNormal || unavailable) {
		status.NodeStatus = item
	}
}

func (database *Database) filesystemStatus(ctx context.Context, info *Info) (StatusKind, error) {
	stat, err := os.Lstat(info.Path)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return StatusMissing, nil
	}
	if err != nil {
		return StatusNone, fmt.Errorf("check working copy node: %w", err)
	}
	isDir := stat.IsDir()
	if isDir != (info.Kind == svn.NodeDir) {
		return StatusObstructed, nil
	}
	if isDir {
		return StatusNormal, nil
	}
	wantSymlink := len(info.WorkingProperties[props.Special]) != 0
	isSymlink := stat.Mode()&os.ModeSymlink != 0
	if isSymlink != wantSymlink {
		return StatusObstructed, nil
	}
	if info.Schedule == ScheduleAdd && !info.Copied {
		return StatusAdded, nil
	}
	if info.Checksum == nil {
		return StatusNormal, nil
	}
	if !wantSymlink && info.TranslatedSize >= 0 && stat.Size() == info.TranslatedSize && !info.LastModified.IsZero() && stat.ModTime().UnixMicro() == info.LastModified.UnixMicro() {
		return StatusNormal, nil
	}
	equal, err := database.matchesPristine(ctx, info, wantSymlink)
	if err != nil {
		return StatusNone, err
	}
	if !equal {
		return StatusModified, nil
	}
	if database.writable && !wantSymlink && info.Presence == PresenceNormal && propsEqual(info.BaseProperties, info.WorkingProperties) {
		return StatusNormal, database.saveFileInfo(ctx, info.RelativePath, stat)
	}
	return StatusNormal, nil
}

func (database *Database) matchesPristine(ctx context.Context, info *Info, special bool) (bool, error) {
	expected := info.Checksum.Digest
	if !database.optional {
		pristine, err := database.OpenPristine(ctx, *info.Checksum)
		if err != nil {
			return false, err
		}
		defer pristine.Close()
		hash := sha1.New()
		if _, err := io.Copy(hash, pristine); err != nil {
			return false, err
		}
		expected = hash.Sum(nil)
	}
	if special {
		target, err := os.Readlink(info.Path)
		if err != nil {
			return false, fmt.Errorf("read working copy symlink: %w", err)
		}
		actual := sha1.Sum(props.EncodeSpecial(target))
		return bytes.Equal(expected, actual[:]), nil
	}
	return matchesWorkingFile(info, expected)
}

func matchesWorkingFile(info *Info, expected []byte) (bool, error) {
	file, err := os.Open(info.Path)
	if err != nil {
		return false, fmt.Errorf("open working file: %w", err)
	}
	defer file.Close()
	actual := sha1.New()
	keywordSpec := string(info.WorkingProperties[props.Keywords])
	eolStyle := string(info.WorkingProperties[props.EOLStyle])
	if keywordSpec == "" && eolStyle == "" {
		_, err = io.Copy(actual, file)
		return err == nil && bytes.Equal(expected, actual.Sum(nil)), err
	}
	keywords := props.ParseKeywords(keywordSpec, props.KeywordContext{})
	if err := props.DetranslateFile(file, actual, eolStyle, keywords, true); err != nil {
		return false, err
	}
	// A fixed EOL property can be applied to an LF repository text without a delta.
	if (eolStyle == "CRLF" || eolStyle == "CR") && !bytes.Equal(expected, actual.Sum(nil)) {
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			return false, fmt.Errorf("rewind working file: %w", err)
		}
		actual.Reset()
		if err := props.DetranslateFile(file, actual, "LF", keywords, true); err != nil {
			return false, err
		}
	}
	return bytes.Equal(expected, actual.Sum(nil)), nil
}

func propertyStatus(base, working svn.Props) StatusKind {
	if !propsEqual(base, working) {
		return StatusModified
	}
	return StatusNormal
}

func (database *Database) addUnversioned(ctx context.Context, target string, options StatusOptions, statuses map[string]*Status) error {
	root := filepath.Join(database.wcRoot, filepath.FromSlash(target))
	err := filepath.WalkDir(root, func(localPath string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, os.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() && entry.Name() == ".svn" {
			return filepath.SkipDir
		}
		return database.visitStatusPath(ctx, target, localPath, entry, &options, statuses)
	})
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return fmt.Errorf("walk working copy %q: %w", target, err)
	}
	return nil
}

func (database *Database) visitStatusPath(ctx context.Context, target, localPath string, entry os.DirEntry, options *StatusOptions, statuses map[string]*Status) error {
	relative, err := filepath.Rel(database.wcRoot, localPath)
	if err != nil {
		return fmt.Errorf("make status path relative: %w", err)
	}
	relpath := filepath.ToSlash(relative)
	if relpath == "." {
		relpath = ""
	}
	var skip error
	if entry.IsDir() {
		skip = filepath.SkipDir
	}
	if !withinDepth(target, relpath, options.Depth, !entry.IsDir()) {
		return skip
	}
	if s := statuses[relpath]; s != nil {
		if s.Kind == svn.NodeDir {
			return nil
		}
		return skip
	}
	if status := database.unversionedStatus(ctx, localPath, relpath, entry, relpath == target, options); status != nil {
		statuses[relpath] = status
	}
	return skip
}

func (database *Database) unversionedStatus(ctx context.Context, localPath, relpath string, entry os.DirEntry, isTarget bool, options *StatusOptions) *Status {
	kind := svn.NodeFile
	if entry.IsDir() {
		kind = svn.NodeDir
	} else if entry.Type()&os.ModeSymlink != 0 {
		kind = svn.NodeSymlink
	}
	item := StatusUnversioned
	if kind == svn.NodeDir && !isTarget {
		if info, err := os.Stat(filepath.Join(localPath, ".svn", "wc.db")); err == nil && !info.IsDir() {
			item = StatusExternal
		}
	}
	if item != StatusExternal && database.isIgnored(ctx, relpath, options.GlobalIgnores) {
		if !options.NoIgnore && !isTarget && !options.ShowUpdates {
			return nil
		}
		item = StatusIgnored
	}
	return &Status{Path: localPath, RelativePath: relpath, Kind: kind, NodeStatus: item, TextStatus: item, PropertyStatus: StatusNone, RepositoryStatus: StatusNone}
}

func (database *Database) isIgnored(ctx context.Context, relpath string, global []string) bool {
	name := path.Base(relpath)
	patterns := append([]string(nil), global...)
	parent := path.Dir(relpath)
	if parent == "." {
		parent = ""
	}
	if parentInfo, err := database.Info(ctx, filepath.Join(database.wcRoot, filepath.FromSlash(parent))); err == nil {
		patterns = append(patterns, propertyIgnorePatterns(parentInfo.WorkingProperties[props.Ignore])...)
	}
	for ancestor := parent; ; ancestor = path.Dir(ancestor) {
		if info, err := database.Info(ctx, filepath.Join(database.wcRoot, filepath.FromSlash(ancestor))); err == nil {
			patterns = append(patterns, propertyIgnorePatterns(info.WorkingProperties[props.GlobalIgnores])...)
		}
		if ancestor == "" || ancestor == "." {
			break
		}
	}
	for _, pattern := range patterns {
		if matched, _ := path.Match(pattern, name); matched {
			return true
		}
	}
	return false
}

func propertyIgnorePatterns(value []byte) []string {
	lines := strings.Split(strings.ReplaceAll(string(value), "\r\n", "\n"), "\n")
	result := make([]string, 0, len(lines))
	for _, line := range lines {
		if pattern := strings.TrimSpace(strings.TrimSuffix(line, "\r")); pattern != "" {
			result = append(result, pattern)
		}
	}
	return result
}

func (database *Database) isSwitched(ctx context.Context, info *Info) bool {
	if info.RelativePath == "" || info.FileExternal || info.Schedule != ScheduleNormal {
		return false
	}
	parent := path.Dir(info.RelativePath)
	if parent == "." {
		parent = ""
	}
	parentInfo, err := database.Info(ctx, filepath.Join(database.wcRoot, filepath.FromSlash(parent)))
	if err != nil {
		return false
	}
	return info.RepositoryPath != path.Join(parentInfo.RepositoryPath, path.Base(info.RelativePath))
}

func (database *Database) isWCLocked(ctx context.Context, relpath string) (bool, error) {
	rows, err := database.sql.QueryContext(ctx, `SELECT local_dir_relpath, locked_levels FROM WC_LOCK WHERE wc_id = ?`, database.wcID)
	if err != nil {
		return false, sqlTargetError("list working-copy locks", relpath, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var lockPath string
		var levels int
		if err := rows.Scan(&lockPath, &levels); err != nil {
			return false, sqlTargetError("scan working-copy lock", relpath, err)
		}
		if relpath == lockPath {
			return true, nil
		}
		prefix := lockPath
		if prefix != "" {
			prefix += "/"
		}
		if strings.HasPrefix(relpath, prefix) {
			remainder := strings.TrimPrefix(relpath, prefix)
			distance := strings.Count(remainder, "/") + 1
			if levels < 0 || distance <= levels {
				return true, nil
			}
		}
	}
	return false, rows.Err()
}

func withinDepth(target, candidate string, depth svn.Depth, file bool) bool {
	if candidate == target {
		return true
	}
	prefix := target
	if prefix != "" {
		prefix += "/"
	}
	if !strings.HasPrefix(candidate, prefix) {
		return false
	}
	remainder := strings.TrimPrefix(candidate, prefix)
	level := strings.Count(remainder, "/") + 1
	switch depth {
	case svn.DepthEmpty, svn.DepthExclude:
		return false
	case svn.DepthFiles:
		return level == 1 && file
	case svn.DepthImmediates:
		return level == 1
	case svn.DepthUnknown, svn.DepthInfinity:
		// No limit on descendant depth.
	}
	return true
}
