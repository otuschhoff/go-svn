package wc

import (
	"bytes"
	"context"
	"crypto/sha1"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/otuschhoff/go-svn/config"
	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

const (
	configFileName            = "config"
	configSectionMiscellany   = "miscellany"
	configOptionIgnores       = "global-ignores"
	nodesBaseView             = "NODES_BASE"
	eolStyleLF                = "LF"
	eolStyleCRLF              = "CRLF"
	eolStyleCR                = "CR"
	adminDirName              = ".svn"
	wcDBFileName              = "wc.db"
	statusParallelThreshold   = 256
	maxStatusWorkers          = maxWCWorkers
	maxLeanStatusDirtyDivisor = 4
	statusFileInfoSavepoint   = "SAVEPOINT status_fileinfo"
	statusFileInfoRollback    = "ROLLBACK TO SAVEPOINT status_fileinfo"
	statusFileInfoRelease     = "RELEASE SAVEPOINT status_fileinfo"
)

// defaultGlobalIgnores parses the built-in global-ignores list once so Status
// calls without custom miscellany/global-ignores settings avoid cloning full
// Config documents on every invocation. Callers must treat the slice as read-only.
//
//nolint:gochecknoglobals // immutable lazily initialized default ignore pattern list
var defaultGlobalIgnores = sync.OnceValue(func() []string {
	return config.New().GetList(configSectionMiscellany, configOptionIgnores, nil)
})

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
	skipUnversioned      bool // Internal: diff/commit ignore unversioned files, avoiding ReadDir walks, and need all deletions.
	keepCopiedClean      bool // Internal: diff needs copied nodes even when NodeStatus == StatusNormal.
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
	belowDelete              bool // a parent was deleted with it
}

var errShowUpdatesRequiresSession = errors.New("show updates requires an RA session")

// Status visits matching paths in relative path order until callback returns an error.
func (database *Database) Status(ctx context.Context, targetPath string, options StatusOptions, callback func(*Status) error) error {
	if database == nil || database.sql == nil {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	reportDepth := options.Depth
	if options.Depth == svn.DepthUnknown {
		options.Depth = svn.DepthInfinity
	}
	if options.GlobalIgnores == nil {
		options.GlobalIgnores = defaultStatusIgnores(options.Config)
	}
	targetRelpath, err := database.localRelpath(targetPath)
	if err != nil {
		return err
	}
	if handled, fastErr := database.tryPureBaseStatus(ctx, targetRelpath, &options, callback); handled || fastErr != nil {
		return fastErr
	}
	statuses, cache, err := database.versionedStatus(ctx, targetRelpath, &options)
	if err != nil {
		return err
	}
	if !options.skipUnversioned {
		if err := database.addUnversionedCached(ctx, targetRelpath, options, statuses, cache); err != nil {
			return err
		}
	}
	if err := database.addConflictVictimsCached(ctx, targetRelpath, options.Depth, statuses, cache); err != nil {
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
	return reportStatuses(ctx, statuses, targetRelpath, &options, callback)
}

func defaultStatusIgnores(cfg *config.Config) []string {
	if cfg == nil {
		return defaultGlobalIgnores()
	}
	doc := cfg.File(configFileName)
	if doc == nil {
		return defaultGlobalIgnores()
	}
	if _, ok := doc.Lookup(configSectionMiscellany, configOptionIgnores); ok {
		return cfg.GetList(configSectionMiscellany, configOptionIgnores, nil)
	}
	return defaultGlobalIgnores()
}

type wcLockRow struct {
	relpath string
	levels  int
}

type pendingFileInfoUpdate struct {
	relpath string
	stat    os.FileInfo
}

type precomputedFSStatus struct {
	ready   bool
	kind    StatusKind
	pending *pendingFileInfoUpdate
	err     error
}

// statusWalkCache reuses versioned node metadata, parsed directory ignore
// patterns, and WC_LOCK rows across a single Status call so switched, lock,
// and unversioned-ignore checks avoid N+1 SQLite queries.
type statusWalkCache struct {
	infos           map[string]*Info    // nil entry records a known ErrWCPathNotFound miss
	dirIgnores      map[string][]string // directory relpath -> local svn:ignore + ancestor svn:global-ignores
	locks           []wcLockRow
	pendingFileInfo []pendingFileInfoUpdate
	precomputedFS   map[string]precomputedFSStatus
	missingByCase   map[string]bool // relpaths that only a name in other case makes accessible
}

type leanStatusRow struct {
	relpath        string
	reposPath      string
	kind           string
	presence       string
	properties     string
	translatedSize int64
	lastModTime    int64
	fileExternal   bool
}

func leanRelpaths(rows []leanStatusRow) iter.Seq[string] {
	return func(yield func(string) bool) {
		for i := range rows {
			if !yield(rows[i].relpath) {
				return
			}
		}
	}
}

// tryPureBaseStatus handles non-verbose Status/diff/commit on pure-BASE working
// copies (no working layers, ACTUAL_NODE, LOCK, or WC_LOCK rows) by scanning
// only 8 columns and parallel-probing os.Lstat, constructing full Info/Status
// objects only for nodes that are modified, switched, special, or missing.
func (database *Database) tryPureBaseStatus(ctx context.Context, targetRelpath string, options *StatusOptions, callback func(*Status) error) (bool, error) {
	if options.Verbose || options.ShowUpdates || options.IncludeNotPresent || options.Excluded != nil || options.IncludeHiddenDeletes {
		return false, nil
	}
	ok, err := database.isPureBaseStatusEligible(ctx, targetRelpath, options.skipUnversioned)
	if err != nil || !ok {
		return false, err
	}
	rows, rootReposPath, ok, err := database.scanLeanStatusRows(ctx, targetRelpath, options.Depth)
	if err != nil || !ok {
		return false, err
	}
	if !options.skipUnversioned {
		missing, caseErr := database.missingByCase(ctx, leanRelpaths(rows))
		if caseErr != nil || len(missing) != 0 {
			return false, caseErr
		}
	}
	dirty, versionedSet, dirs := database.probeLeanStatusRows(ctx, rows, rootReposPath, targetRelpath, options)
	// If many rows have stale/mismatched mtimes (e.g. after touch or an Apache
	// svn checkout with coarser mtime precision), fall back to the bulk query +
	// parallel SHA-1 worker pool instead of issuing N individual Info() queries.
	if len(dirty) > len(rows)/maxLeanStatusDirtyDivisor {
		return false, nil
	}
	statuses, cache, dirs, err := database.resolveDirtyLeanRows(ctx, rows, dirty, dirs, targetRelpath, options)
	if err != nil {
		return true, err
	}
	if !options.skipUnversioned {
		if err := database.addUnversionedFromDirs(ctx, targetRelpath, dirs, versionedSet, options, statuses, cache); err != nil {
			return true, err
		}
	}
	return true, reportStatuses(ctx, statuses, targetRelpath, options, callback)
}

func (database *Database) isPureBaseStatusEligible(ctx context.Context, targetRelpath string, ignoreWCLocks bool) (bool, error) {
	state, err := database.subtreeTableState(ctx)
	if err != nil || state.hasWorking || state.hasActual || state.hasLock {
		return false, err
	}
	// diff/commit hold a WC_LOCK while harvesting and never report WCInfoLocked,
	// so ignore WC_LOCK rows when skipUnversioned is set.
	if ignoreWCLocks {
		return true, nil
	}
	locks, err := database.readWCLocks(ctx, targetRelpath)
	if err != nil || len(locks) != 0 {
		return false, err
	}
	return true, nil
}

func (database *Database) resolveDirtyLeanRows(ctx context.Context, rows []leanStatusRow, dirty []int, dirs []*Status, targetRelpath string, options *StatusOptions) (map[string]*Status, *statusWalkCache, []*Status, error) {
	statuses := make(map[string]*Status, len(dirty)+1)
	cache := &statusWalkCache{
		infos:      make(map[string]*Info, len(dirty)+len(dirs)+1),
		dirIgnores: make(map[string][]string),
	}
	shallow := options.Depth == svn.DepthFiles || options.Depth == svn.DepthImmediates
	for _, idx := range dirty {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, nil, nil, ctxErr
		}
		info, infoErr := database.Info(ctx, filepath.Join(database.wcRoot, filepath.FromSlash(rows[idx].relpath)))
		if infoErr != nil {
			return nil, nil, nil, infoErr
		}
		cache.infos[info.RelativePath] = info
		st, stErr := database.statusForInfoCached(ctx, info, cache)
		if stErr != nil {
			return nil, nil, nil, stErr
		}
		if shouldScanUnversionedDir(st, targetRelpath, shallow, options.skipUnversioned) {
			dirs = append(dirs, st)
		}
		if !isCleanStatusForFilter(st, options) {
			statuses[st.RelativePath] = st
		}
	}
	if err := database.flushStatusFileInfo(ctx, cache.pendingFileInfo); err != nil {
		return nil, nil, nil, err
	}
	return statuses, cache, dirs, nil
}

func shouldScanUnversionedDir(st *Status, targetRelpath string, shallow, skipUnversioned bool) bool {
	if skipUnversioned || st.Kind != svn.NodeDir {
		return false
	}
	if st.NodeStatus == StatusMissing || st.NodeStatus == StatusObstructed || st.NodeStatus == StatusDeleted {
		return false
	}
	return !shallow || st.RelativePath == targetRelpath
}

func (database *Database) scanLeanStatusRows(ctx context.Context, target string, depth svn.Depth) ([]leanStatusRow, string, bool, error) {
	prepared, err := database.prepare(ctx, stmtStatusPureBase) //nolint:sqlclosecheck // statement cached in Database.statements
	if err != nil {
		return nil, "", false, err
	}
	sqlRows, err := prepared.QueryContext(ctx, database.wcID)
	if err != nil {
		return nil, "", false, fmt.Errorf("query pure base status: %w", err)
	}
	defer func() { _ = sqlRows.Close() }()
	rows := make([]leanStatusRow, 0, 64)
	rootReposPath := ""
	hasRoot := false
	hasTarget := false
	for sqlRows.Next() {
		var r leanStatusRow
		if scanErr := sqlRows.Scan(&r.relpath, &r.reposPath, &r.kind, &r.presence, &r.properties, &r.translatedSize, &r.lastModTime, &r.fileExternal); scanErr != nil {
			return nil, "", false, fmt.Errorf("scan pure base status: %w", scanErr)
		}
		if r.relpath == "" {
			rootReposPath = r.reposPath
			hasRoot = true
		}
		if r.relpath == target {
			hasTarget = true
		}
		if withinDepth(target, r.relpath, depth, r.kind != svn.NodeDir.String()) {
			rows = append(rows, r)
		}
	}
	if err := sqlRows.Err(); err != nil {
		return nil, "", false, fmt.Errorf("iterate pure base status: %w", err)
	}
	if err := sqlRows.Close(); err != nil {
		return nil, "", false, fmt.Errorf("close pure base status: %w", err)
	}
	// If target is not in NODES (e.g. unversioned target), fall back to full path.
	if !hasRoot || !hasTarget || len(rows) < statusParallelThreshold {
		return nil, "", false, nil
	}
	return rows, rootReposPath, true, nil
}

func (database *Database) probeLeanStatusRows(ctx context.Context, rows []leanStatusRow, rootReposPath, target string, options *StatusOptions) ([]int, map[string]bool, []*Status) {
	isDirty := database.markDirtyLeanRows(ctx, rows, rootReposPath)
	dirty := make([]int, 0, 16)
	var versionedSet map[string]bool
	var dirs []*Status
	shallow := options.Depth == svn.DepthFiles || options.Depth == svn.DepthImmediates
	if !options.skipUnversioned {
		versionedSet = make(map[string]bool, len(rows))
		dirs = make([]*Status, 0, 64)
	}
	for i := range rows {
		r := &rows[i]
		if versionedSet != nil {
			versionedSet[r.relpath] = true
		}
		if isDirty[i] {
			dirty = append(dirty, i)
			continue
		}
		if versionedSet != nil && r.kind == svn.NodeDir.String() && (!shallow || r.relpath == target) {
			dirs = append(dirs, &Status{
				Path:         filepath.Join(database.wcRoot, filepath.FromSlash(r.relpath)),
				RelativePath: r.relpath,
				Kind:         svn.NodeDir,
				NodeStatus:   StatusNormal,
			})
		}
	}
	return dirty, versionedSet, dirs
}

func (database *Database) markDirtyLeanRows(ctx context.Context, rows []leanStatusRow, rootReposPath string) []bool {
	isDirty := make([]bool, len(rows))
	runParallel(ctx, len(rows), func(idx int) {
		if !isLeanRowClean(database.wcRoot, rootReposPath, &rows[idx]) {
			isDirty[idx] = true
		}
	})
	return isDirty
}

func isLeanRowClean(wcRoot, rootReposPath string, r *leanStatusRow) bool {
	if r.presence != string(PresenceNormal) || r.fileExternal {
		return false
	}
	if r.relpath != "" && !matchesExpectedReposPath(r.reposPath, rootReposPath, r.relpath) {
		return false
	}
	if r.properties != "" && r.properties != "()" && strings.Contains(r.properties, props.Special) {
		return false
	}
	st, err := os.Lstat(filepath.Join(wcRoot, filepath.FromSlash(r.relpath)))
	if err != nil {
		return false
	}
	if r.kind == svn.NodeDir.String() {
		return st.IsDir()
	}
	if !st.Mode().IsRegular() {
		return false
	}
	return r.translatedSize >= 0 && r.lastModTime != 0 &&
		st.Size() == r.translatedSize && st.ModTime().UnixMicro() == r.lastModTime
}

func matchesExpectedReposPath(reposPath, rootReposPath, relpath string) bool {
	if rootReposPath == "" {
		return reposPath == relpath
	}
	return len(reposPath) == len(rootReposPath)+1+len(relpath) &&
		reposPath[len(rootReposPath)] == '/' &&
		strings.HasPrefix(reposPath, rootReposPath) &&
		strings.HasSuffix(reposPath, relpath)
}

func (database *Database) addUnversionedFromDirs(ctx context.Context, target string, dirs []*Status, versionedSet map[string]bool, options *StatusOptions, statuses map[string]*Status, cache *statusWalkCache) error {
	if len(dirs) == 0 || options.Depth == svn.DepthEmpty || options.Depth == svn.DepthExclude {
		return nil
	}
	results := readDirsParallel(ctx, dirs)
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, res := range results {
		if res.err != nil {
			if errors.Is(res.err, os.ErrNotExist) {
				continue
			}
			return fmt.Errorf("walk working copy %q: %w", target, res.err)
		}
		if err := database.recordLeanUnversionedEntries(ctx, target, res.dir, res.entries, versionedSet, options, statuses, cache); err != nil {
			return err
		}
	}
	return nil
}

func (database *Database) recordLeanUnversionedEntries(ctx context.Context, target string, dir *Status, entries []os.DirEntry, versionedSet map[string]bool, options *StatusOptions, statuses map[string]*Status, cache *statusWalkCache) error {
	for _, entry := range entries {
		if entry.IsDir() && strings.EqualFold(entry.Name(), adminDirName) {
			continue
		}
		relpath := entry.Name()
		if dir.RelativePath != "" {
			relpath = dir.RelativePath + "/" + entry.Name()
		}
		if versionedSet[relpath] || statuses[relpath] != nil {
			continue
		}
		localPath := filepath.Join(dir.Path, entry.Name())
		// SkipDir only tells a directory walk not to descend.
		if err := database.visitStatusPath(ctx, target, localPath, entry, options, statuses, cache); err != nil && !errors.Is(err, filepath.SkipDir) {
			return err
		}
	}
	return nil
}

func (database *Database) prepareStatusWalk(ctx context.Context, targetRelpath string, options *StatusOptions) ([]*Info, *statusWalkCache, error) {
	// Validate the parent directory before scanning the subtree to preserve error precedence.
	var parentInfo *Info
	if targetRelpath != "" && !options.ShowUpdates {
		parentRel := svnpath.RelpathDirname(targetRelpath)
		var err error
		parentInfo, err = database.Info(ctx, filepath.Join(database.wcRoot, filepath.FromSlash(parentRel)))
		if err != nil {
			return nil, nil, err
		}
	}
	versionedInfos, err := database.readSubtreeInfos(ctx, targetRelpath, options.Depth, options.IncludeHiddenDeletes)
	if err != nil {
		return nil, nil, err
	}
	locks, err := database.readWCLocks(ctx, targetRelpath)
	if err != nil {
		return nil, nil, err
	}
	cache := &statusWalkCache{
		infos:      make(map[string]*Info, len(versionedInfos)+1),
		dirIgnores: make(map[string][]string),
		locks:      locks,
	}
	if parentInfo != nil {
		cache.infos[parentInfo.RelativePath] = parentInfo
	}
	for _, info := range versionedInfos {
		cache.infos[info.RelativePath] = info
	}
	if !options.skipUnversioned {
		var caseErr error
		cache.missingByCase, caseErr = database.missingByCase(ctx, maps.Keys(cache.infos))
		if caseErr != nil {
			return nil, nil, caseErr
		}
	}
	return versionedInfos, cache, nil
}

func (database *Database) versionedStatus(ctx context.Context, targetRelpath string, options *StatusOptions) (map[string]*Status, *statusWalkCache, error) {
	versionedInfos, cache, err := database.prepareStatusWalk(ctx, targetRelpath, options)
	if err != nil {
		return nil, nil, err
	}
	if len(versionedInfos) >= statusParallelThreshold {
		cache.precomputedFS = database.precomputeFilesystemStatus(ctx, versionedInfos)
	}
	keepAll := !options.skipUnversioned || options.Verbose || options.ShowUpdates || options.IncludeNotPresent
	initialCap := 16
	if keepAll {
		initialCap = len(versionedInfos)
	}
	statuses := make(map[string]*Status, initialCap)
	for _, info := range versionedInfos {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		relpath := info.RelativePath
		if options.handleAbsent(info, statuses) {
			continue
		}
		status, statusErr := database.statusForInfoCached(ctx, info, cache)
		if statusErr != nil {
			return nil, nil, statusErr
		}
		if keepAll || relpath == targetRelpath || !isCleanStatusForFilter(status, options) {
			statuses[relpath] = status
		}
	}
	if err := database.flushStatusFileInfo(ctx, cache.pendingFileInfo); err != nil {
		return nil, nil, err
	}
	return statuses, cache, nil
}

// precomputeFilesystemStatus runs read-only os.Lstat and direct SHA-1 working
// file comparisons concurrently across a bounded worker pool for large subtrees.
// Workers never touch database.sql; legacy non-SHA1 checksums fall back to the
// sequential loop.
func (database *Database) precomputeFilesystemStatus(ctx context.Context, infos []*Info) map[string]precomputedFSStatus {
	if min(runtime.GOMAXPROCS(0), maxStatusWorkers) <= 1 {
		return nil
	}
	results := make([]precomputedFSStatus, len(infos))
	runParallel(ctx, len(infos), func(idx int) {
		info := infos[idx]
		if !needsFilesystemStatus(info) || (info.Checksum != nil && info.Checksum.Kind != svn.ChecksumSHA1) {
			return
		}
		kind, pending, err := probeFilesystemStatus(info, database.writable)
		results[idx] = precomputedFSStatus{ready: true, kind: kind, pending: pending, err: err}
	})
	byPath := make(map[string]precomputedFSStatus, len(infos))
	for i, info := range infos {
		if results[i].ready {
			byPath[info.RelativePath] = results[i]
		}
	}
	return byPath
}

func needsFilesystemStatus(info *Info) bool {
	return info.Schedule != ScheduleDelete &&
		info.Presence != PresenceNotPresent &&
		info.Presence != PresenceExcluded &&
		info.Presence != PresenceServerExcluded
}

// flushStatusFileInfo batches mtime/size cache repairs from a writable Status
// walk (such as commit harvesting) into a single SQLite savepoint transaction.
func (database *Database) flushStatusFileInfo(ctx context.Context, updates []pendingFileInfoUpdate) error {
	if len(updates) == 0 {
		return nil
	}
	// Stat-cache repairs are purely an optimization: skip when txGate is
	// already held (e.g. an incoming directory deletion calling Diff -> Status
	// inside updateEditor's BEGIN IMMEDIATE) so we never self-deadlock or
	// nest a savepoint inside another goroutine's transaction.
	if !database.tryAcquireTxGate() {
		return nil
	}
	defer database.releaseTxGate()
	if _, err := database.sql.ExecContext(ctx, statusFileInfoSavepoint); err != nil {
		return fmt.Errorf("begin status file info batch: %w", err)
	}
	for _, u := range updates {
		if err := database.saveFileInfo(ctx, u.relpath, u.stat); err != nil {
			noCancel := withoutCancel(ctx)
			_, _ = database.sql.ExecContext(noCancel, statusFileInfoRollback)
			_, _ = database.sql.ExecContext(noCancel, statusFileInfoRelease)
			return err
		}
	}
	if _, err := database.sql.ExecContext(ctx, statusFileInfoRelease); err != nil {
		noCancel := withoutCancel(ctx)
		_, _ = database.sql.ExecContext(noCancel, statusFileInfoRollback)
		_, _ = database.sql.ExecContext(noCancel, statusFileInfoRelease)
		return fmt.Errorf("commit status file info batch: %w", err)
	}
	return nil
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

func reportStatuses(ctx context.Context, statuses map[string]*Status, targetRelpath string, options *StatusOptions, callback func(*Status) error) error {
	if callback == nil {
		return nil
	}
	for _, relpath := range slices.Sorted(maps.Keys(statuses)) {
		status := statuses[relpath]
		if skipReportedStatus(status, targetRelpath, options) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := callback(status); err != nil {
			return err
		}
	}
	return nil
}

func isCleanStatusForFilter(status *Status, options *StatusOptions) bool {
	if options.keepCopiedClean && status.Copied {
		return false
	}
	return status.Changelist == "" && status.MovedTo == "" && !status.Conflicted &&
		status.NodeStatus == StatusNormal && status.PropertyStatus == StatusNormal &&
		!status.WCInfoLocked && !status.Switched && !status.FileExternal && status.Lock == nil &&
		status.RepositoryStatus == StatusNone && status.RepositoryLock == nil
}

// isPlainDelete tells whether a deletion has nothing to report besides itself.
func isPlainDelete(status *Status) bool {
	return status.MovedTo == "" && status.Changelist == "" && status.Lock == nil && !status.Conflicted &&
		status.RepositoryStatus == StatusNone && status.RepositoryLock == nil
}

func skipReportedStatus(status *Status, targetRelpath string, options *StatusOptions) bool {
	relpath := status.RelativePath
	if status.belowDelete && !options.Verbose && !options.skipUnversioned && isPlainDelete(status) {
		return true
	}
	if status.NodeStatus == StatusIgnored && !options.NoIgnore && relpath != targetRelpath && status.RepositoryStatus == StatusNone {
		return true
	}
	return !options.Verbose && isCleanStatusForFilter(status, options)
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
		status.RepositoryLock = locksByPath[editor.committedPath(status)]
	}
	return nil
}

// committedPath returns the repository path that a commit gives the node. A copy records its source.
func (editor *statusEditor) committedPath(status *Status) string {
	switch {
	case status == nil:
		return ""
	case status.Lock != nil:
		return strings.TrimPrefix(status.Lock.Path, "/")
	case status.RelativePath != "" && (status.Copied || status.NodeStatus == StatusAdded || status.NodeStatus == StatusReplaced):
		parent := svnpath.RelpathDirname(status.RelativePath)
		if parent == status.RelativePath {
			return status.RepositoryPath
		}
		return svnpath.RelpathJoin(editor.committedPath(editor.statuses[parent]), svnpath.RelpathBasename(status.RelativePath))
	default:
		return status.RepositoryPath
	}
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
		if err := ctx.Err(); err != nil {
			return nil, err
		}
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
	return result, sqlTargetError("iterate versioned paths under", target, rows.Err())
}

type conflictVictim struct {
	rel      string
	conflict *Conflict
}

// A merge can conflict on a path which never existed in this working copy.
func (database *Database) addConflictVictims(ctx context.Context, target string, depth svn.Depth, statuses map[string]*Status) error {
	return database.addConflictVictimsCached(ctx, target, depth, statuses, nil)
}

func (database *Database) addConflictVictimsCached(ctx context.Context, target string, depth svn.Depth, statuses map[string]*Status, cache *statusWalkCache) error {
	victims, err := database.statusConflictVictims(ctx, target, depth, statuses)
	if err != nil {
		return err
	}
	for _, v := range victims {
		if err := ctx.Err(); err != nil {
			return err
		}
		c := v.conflict
		if c == nil || !c.Tree {
			continue
		}
		if !withinDepth(target, v.rel, depth, c.Left.Kind != svn.NodeDir && c.Right.Kind != svn.NodeDir) {
			continue
		}
		status, err := database.treeConflictStatus(ctx, v.rel, c, statuses[v.rel], cache)
		if err != nil {
			return err
		}
		statuses[v.rel] = status
	}
	return nil
}

func (database *Database) statusConflictVictims(ctx context.Context, target string, depth svn.Depth, statuses map[string]*Status) ([]conflictVictim, error) {
	rows, err := database.sql.QueryContext(ctx, `SELECT local_relpath, properties, conflict_old, conflict_new, conflict_working, prop_reject, changelist, tree_conflict_data, conflict_data
		FROM ACTUAL_NODE WHERE wc_id=? AND conflict_data IS NOT NULL`, database.wcID)
	if err != nil {
		return nil, sqlTargetError("query conflict victims under", target, err)
	}
	defer func() { _ = rows.Close() }()
	var victims []conflictVictim
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var rel string
		var properties, conflictData []byte
		var oldPath, newPath, workingPath, propertyPath, changelist, treeData sql.NullString
		if err := rows.Scan(&rel, &properties, &oldPath, &newPath, &workingPath, &propertyPath, &changelist, &treeData, &conflictData); err != nil {
			return nil, sqlTargetError("scan conflict victim under", target, err)
		}
		if !withinDepth(target, rel, depth, true) {
			continue
		}
		if s := statuses[rel]; s != nil && s.NodeStatus != StatusUnversioned && s.NodeStatus != StatusIgnored {
			continue
		}
		row, decodeErr := decodeActualColumns(properties, oldPath, newPath, workingPath, propertyPath, changelist, treeData, conflictData)
		if decodeErr != nil {
			return nil, decodeErr
		}
		if row.conflict != nil {
			victims = append(victims, conflictVictim{rel: rel, conflict: row.conflict})
		}
	}
	return victims, sqlTargetError("iterate conflict victims under", target, rows.Err())
}

func (database *Database) treeConflictStatus(ctx context.Context, rel string, c *Conflict, existing *Status, cache *statusWalkCache) (*Status, error) {
	localPath := filepath.Join(database.wcRoot, filepath.FromSlash(rel))
	item := StatusUnversioned
	// A replacement file hides ordinary children, but not their tree conflicts.
	if existing == nil {
		info, err := database.cachedInfo(ctx, rel, cache)
		if err != nil && !errors.Is(err, svn.ErrWCPathNotFound) {
			return nil, err
		}
		if info != nil && info.Schedule == ScheduleDelete {
			return database.statusForInfoCached(ctx, info, cache)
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
	return database.statusForInfoCached(ctx, info, nil)
}

func (database *Database) statusForInfoCached(ctx context.Context, info *Info, cache *statusWalkCache) (*Status, error) {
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
		filesystemStatus, fsErr := database.filesystemStatusCached(ctx, info, cache)
		if fsErr != nil {
			return nil, fsErr
		}
		status.applyFilesystemStatus(filesystemStatus)
	}
	status.applyConflictStatus(info.Conflict)
	status.Switched = database.isSwitchedCached(ctx, info, cache)
	if info.Kind == svn.NodeDir {
		locked, lockErr := database.hasWCLock(ctx, info.RelativePath, cache)
		if lockErr != nil {
			return nil, lockErr
		}
		status.WCInfoLocked = locked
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
		status.belowDelete = info.OperationDepth < relpathDepth(info.RelativePath)
	case ScheduleReplace:
		status.NodeStatus, status.TextStatus = StatusReplaced, StatusReplaced
		base, err := database.readNode(ctx, nodesBaseView, info.RelativePath)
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

// dropResolved clears the text and property conflicts whose marker files are all removed, a manual resolution.
func (c *Conflict) dropResolved() {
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
}

func (status *Status) checkConflictMarkers(info *Info) {
	c := info.Conflict
	if c == nil {
		return
	}
	c.dropResolved()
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

func (status *Status) applyConflictStatus(conflict *Conflict) {
	if conflict == nil {
		return
	}
	if conflict.Property {
		status.PropertyStatus = StatusConflicted
		if status.NodeStatus == StatusAdded && status.Copied {
			status.NodeStatus = StatusConflicted
			status.TextStatus = StatusNormal
		}
	}
	if conflict.Text {
		status.NodeStatus = StatusConflicted
		status.TextStatus = StatusConflicted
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
	return database.filesystemStatusCached(ctx, info, nil)
}

func (database *Database) filesystemStatusCached(ctx context.Context, info *Info, cache *statusWalkCache) (StatusKind, error) {
	if cache != nil && cache.missingByCase[info.RelativePath] {
		return StatusMissing, nil
	}
	if pre, ok := lookupPrecomputedFS(cache, info.RelativePath); ok {
		if pre.err != nil {
			return StatusNone, pre.err
		}
		if pre.pending != nil && cache != nil {
			cache.pendingFileInfo = append(cache.pendingFileInfo, *pre.pending)
		}
		return pre.kind, nil
	}
	if info.Checksum != nil && info.Checksum.Kind != svn.ChecksumSHA1 {
		return database.filesystemStatusLegacy(ctx, info, cache)
	}
	kind, pending, err := probeFilesystemStatus(info, database.writable)
	if err != nil || pending == nil {
		return kind, err
	}
	if cache != nil {
		cache.pendingFileInfo = append(cache.pendingFileInfo, *pending)
		return kind, nil
	}
	return kind, database.saveFileInfo(ctx, pending.relpath, pending.stat)
}

func lookupPrecomputedFS(cache *statusWalkCache, relpath string) (precomputedFSStatus, bool) {
	if cache == nil || cache.precomputedFS == nil {
		return precomputedFSStatus{}, false
	}
	pre, ok := cache.precomputedFS[relpath]
	return pre, ok
}

func probeFilesystemStatus(info *Info, writable bool) (StatusKind, *pendingFileInfoUpdate, error) {
	stat, err := os.Lstat(info.Path)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return StatusMissing, nil, nil
	}
	if err != nil {
		return StatusNone, nil, fmt.Errorf("check working copy node: %w", err)
	}
	isDir := stat.IsDir()
	if isDir != (info.Kind == svn.NodeDir) {
		return StatusObstructed, nil, nil
	}
	if isDir {
		return StatusNormal, nil, nil
	}
	wantSymlink := len(info.WorkingProperties[props.Special]) != 0
	isSymlink := stat.Mode()&os.ModeSymlink != 0
	// Reject FIFOs, sockets, and devices as obstructed before matchesWorkingFile
	// can call os.Open and block indefinitely in the kernel (libsvn_wc/status.c).
	if isSymlink != wantSymlink || (!wantSymlink && !stat.Mode().IsRegular()) {
		return StatusObstructed, nil, nil
	}
	if info.Schedule == ScheduleAdd && !info.Copied {
		return StatusAdded, nil, nil
	}
	if info.Checksum == nil {
		return StatusNormal, nil, nil
	}
	if !wantSymlink && info.TranslatedSize >= 0 && stat.Size() == info.TranslatedSize && !info.LastModified.IsZero() && stat.ModTime().UnixMicro() == info.LastModified.UnixMicro() {
		return StatusNormal, nil, nil
	}
	// When no keyword/EOL translation applies, a size mismatch proves modification without hashing.
	if !wantSymlink && info.TranslatedSize >= 0 && stat.Size() != info.TranslatedSize &&
		len(info.WorkingProperties[props.Keywords]) == 0 && len(info.WorkingProperties[props.EOLStyle]) == 0 {
		return StatusModified, nil, nil
	}
	equal, err := matchesDigest(info, info.Checksum.Digest, wantSymlink)
	if err != nil {
		return StatusNone, nil, err
	}
	if !equal {
		return StatusModified, nil, nil
	}
	if writable && !wantSymlink && info.Presence == PresenceNormal && propsEqual(info.BaseProperties, info.WorkingProperties) {
		return StatusNormal, &pendingFileInfoUpdate{relpath: info.RelativePath, stat: stat}, nil
	}
	return StatusNormal, nil, nil
}

func (database *Database) filesystemStatusLegacy(ctx context.Context, info *Info, cache *statusWalkCache) (StatusKind, error) {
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
	if (stat.Mode()&os.ModeSymlink != 0) != wantSymlink || (!wantSymlink && !stat.Mode().IsRegular()) {
		return StatusObstructed, nil
	}
	if info.Schedule == ScheduleAdd && !info.Copied {
		return StatusAdded, nil
	}
	equal, err := database.matchesPristine(ctx, info, wantSymlink)
	if err != nil {
		return StatusNone, err
	}
	if !equal {
		return StatusModified, nil
	}
	if database.writable && !wantSymlink && info.Presence == PresenceNormal && propsEqual(info.BaseProperties, info.WorkingProperties) {
		if cache != nil {
			cache.pendingFileInfo = append(cache.pendingFileInfo, pendingFileInfoUpdate{relpath: info.RelativePath, stat: stat})
			return StatusNormal, nil
		}
		return StatusNormal, database.saveFileInfo(ctx, info.RelativePath, stat)
	}
	return StatusNormal, nil
}

func (database *Database) matchesPristine(ctx context.Context, info *Info, special bool) (bool, error) {
	expected := info.Checksum.Digest
	// WC-NG format 31/32 checksums are already SHA-1; only re-hash the pristine
	// file for legacy non-SHA1 checksums.
	if !database.optional && info.Checksum.Kind != svn.ChecksumSHA1 {
		pristine, err := database.OpenPristine(ctx, *info.Checksum)
		if err != nil {
			return false, err
		}
		defer func() { _ = pristine.Close() }()
		hash := sha1.New()
		if _, err := io.Copy(hash, pristine); err != nil {
			return false, err
		}
		expected = hash.Sum(nil)
	}
	return matchesDigest(info, expected, special)
}

func matchesDigest(info *Info, expected []byte, special bool) (bool, error) {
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
	defer func() { _ = file.Close() }()
	actual := sha1.New()
	var sumBuf [sha1.Size]byte
	keywordSpec := string(info.WorkingProperties[props.Keywords])
	eolStyle := string(info.WorkingProperties[props.EOLStyle])
	if keywordSpec == "" && eolStyle == "" {
		bufPtr := acquireCopyBuf()
		_, err = io.CopyBuffer(actual, file, *bufPtr)
		releaseCopyBuf(bufPtr)
		return err == nil && bytes.Equal(expected, actual.Sum(sumBuf[:0])), err
	}
	keywords := props.ParseKeywords(keywordSpec, props.KeywordContext{})
	if err := props.DetranslateFile(file, actual, eolStyle, keywords, true); err != nil {
		return false, err
	}
	// A fixed EOL property can be applied to an LF repository text without a delta.
	if (eolStyle == eolStyleCRLF || eolStyle == eolStyleCR) && !bytes.Equal(expected, actual.Sum(sumBuf[:0])) {
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			return false, fmt.Errorf("rewind working file: %w", err)
		}
		actual.Reset()
		if err := props.DetranslateFile(file, actual, eolStyleLF, keywords, true); err != nil {
			return false, err
		}
	}
	return bytes.Equal(expected, actual.Sum(sumBuf[:0])), nil
}

func propertyStatus(base, working svn.Props) StatusKind {
	if !propsEqual(base, working) {
		return StatusModified
	}
	return StatusNormal
}

func (database *Database) addUnversioned(ctx context.Context, target string, options StatusOptions, statuses map[string]*Status) error {
	return database.addUnversionedCached(ctx, target, options, statuses, nil)
}

func (database *Database) addUnversionedCached(ctx context.Context, target string, options StatusOptions, statuses map[string]*Status, cache *statusWalkCache) error {
	if cache == nil {
		cache = &statusWalkCache{infos: make(map[string]*Info), dirIgnores: make(map[string][]string)}
	}
	if (options.Depth == svn.DepthEmpty || options.Depth == svn.DepthExclude) && statuses[target] != nil {
		return nil
	}
	if targetStatus := statuses[target]; targetStatus != nil && targetStatus.Kind == svn.NodeDir && len(statuses) >= statusParallelThreshold {
		return database.addUnversionedParallel(ctx, target, options, statuses, cache)
	}
	return database.walkUnversionedTree(ctx, target, options, statuses, cache)
}

func (database *Database) walkUnversionedTree(ctx context.Context, target string, options StatusOptions, statuses map[string]*Status, cache *statusWalkCache) error {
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
		if entry.IsDir() && strings.EqualFold(entry.Name(), adminDirName) {
			return filepath.SkipDir
		}
		return database.visitStatusPath(ctx, target, localPath, entry, &options, statuses, cache)
	})
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(err, ctxErr) {
			return ctxErr
		}
		return fmt.Errorf("walk working copy %q: %w", target, err)
	}
	return nil
}

type dirReadResult struct {
	dir     *Status
	entries []os.DirEntry
	err     error
}

// addUnversionedParallel reads all existing versioned directories concurrently
// via os.ReadDir instead of running a sequential filepath.WalkDir across the
// entire working tree.
func (database *Database) addUnversionedParallel(ctx context.Context, target string, options StatusOptions, statuses map[string]*Status, cache *statusWalkCache) error {
	dirs := collectVersionedDirs(target, options.Depth, statuses)
	if len(dirs) == 0 {
		return nil
	}
	results := readDirsParallel(ctx, dirs)
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, res := range results {
		if res.err != nil {
			if errors.Is(res.err, os.ErrNotExist) {
				continue
			}
			return fmt.Errorf("walk working copy %q: %w", target, res.err)
		}
		database.recordUnversionedEntries(ctx, target, res.dir, res.entries, &options, statuses, cache)
	}
	return nil
}

func collectVersionedDirs(target string, depth svn.Depth, statuses map[string]*Status) []*Status {
	shallow := depth == svn.DepthFiles || depth == svn.DepthImmediates
	dirs := make([]*Status, 0, 64)
	for _, s := range statuses {
		if s.Kind != svn.NodeDir || s.NodeStatus == StatusMissing || s.NodeStatus == StatusObstructed || s.NodeStatus == StatusDeleted {
			continue
		}
		if shallow && s.RelativePath != target {
			continue
		}
		dirs = append(dirs, s)
	}
	return dirs
}

func readDirsParallel(ctx context.Context, dirs []*Status) []dirReadResult {
	results := make([]dirReadResult, len(dirs))
	runParallel(ctx, len(dirs), func(idx int) {
		entries, err := os.ReadDir(dirs[idx].Path)
		results[idx] = dirReadResult{dir: dirs[idx], entries: entries, err: err}
	})
	return results
}

func (database *Database) recordUnversionedEntries(ctx context.Context, target string, dir *Status, entries []os.DirEntry, options *StatusOptions, statuses map[string]*Status, cache *statusWalkCache) {
	for _, entry := range entries {
		if entry.IsDir() && strings.EqualFold(entry.Name(), adminDirName) {
			continue
		}
		relpath := entry.Name()
		if dir.RelativePath != "" {
			relpath = dir.RelativePath + "/" + entry.Name()
		}
		if statuses[relpath] != nil || !withinDepth(target, relpath, options.Depth, !entry.IsDir()) {
			continue
		}
		localPath := filepath.Join(dir.Path, entry.Name())
		if status := database.unversionedStatus(ctx, localPath, relpath, entry, relpath == target, options, cache); status != nil {
			statuses[relpath] = status
		}
	}
}

func (database *Database) statusRelpath(localPath string) (string, error) {
	root := database.wcRoot
	if localPath == root {
		return "", nil
	}
	if len(localPath) > len(root) && localPath[len(root)] == filepath.Separator && strings.HasPrefix(localPath, root) {
		return filepath.ToSlash(localPath[len(root)+1:]), nil
	}
	relative, err := filepath.Rel(root, localPath)
	if err != nil {
		return "", fmt.Errorf("make status path relative: %w", err)
	}
	relpath := filepath.ToSlash(relative)
	if relpath == "." {
		return "", nil
	}
	return relpath, nil
}

func (database *Database) visitStatusPath(ctx context.Context, target, localPath string, entry os.DirEntry, options *StatusOptions, statuses map[string]*Status, cache *statusWalkCache) error {
	relpath, err := database.statusRelpath(localPath)
	if err != nil {
		return err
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
	if status := database.unversionedStatus(ctx, localPath, relpath, entry, relpath == target, options, cache); status != nil {
		statuses[relpath] = status
	}
	return skip
}

func (database *Database) unversionedStatus(ctx context.Context, localPath, relpath string, entry os.DirEntry, isTarget bool, options *StatusOptions, cache *statusWalkCache) *Status {
	kind := svn.NodeFile
	if entry.IsDir() {
		kind = svn.NodeDir
	} else if entry.Type()&os.ModeSymlink != 0 {
		kind = svn.NodeSymlink
	}
	item := StatusUnversioned
	if kind == svn.NodeDir && !isTarget {
		if info, err := os.Stat(filepath.Join(localPath, adminDirName, wcDBFileName)); err == nil && !info.IsDir() {
			item = StatusExternal
		}
	}
	if item != StatusExternal && database.isIgnoredCached(ctx, relpath, options.GlobalIgnores, cache) {
		if !options.NoIgnore && !isTarget && !options.ShowUpdates {
			return nil
		}
		item = StatusIgnored
	}
	return &Status{Path: localPath, RelativePath: relpath, Kind: kind, NodeStatus: item, TextStatus: item, PropertyStatus: StatusNone, RepositoryStatus: StatusNone}
}

func (database *Database) isIgnored(ctx context.Context, relpath string, global []string) bool {
	return database.isIgnoredCached(ctx, relpath, global, nil)
}

func (database *Database) isIgnoredCached(ctx context.Context, relpath string, global []string, cache *statusWalkCache) bool {
	name := path.Base(relpath)
	if matchesIgnorePatterns(global, name) {
		return true
	}
	parent := svnpath.RelpathDirname(relpath)
	return matchesIgnorePatterns(database.dirIgnorePatterns(ctx, parent, cache), name)
}

func matchesIgnorePatterns(patterns []string, name string) bool {
	for _, pattern := range patterns {
		if matched, _ := path.Match(pattern, name); matched {
			return true
		}
	}
	return false
}

func (database *Database) dirIgnorePatterns(ctx context.Context, parent string, cache *statusWalkCache) []string {
	if cache != nil {
		if patterns, ok := cache.dirIgnores[parent]; ok {
			return patterns
		}
	}
	var patterns []string
	if parentInfo, err := database.cachedInfo(ctx, parent, cache); err == nil {
		patterns = append(patterns, propertyIgnorePatterns(parentInfo.WorkingProperties[props.Ignore])...)
	}
	for ancestor := parent; ; ancestor = svnpath.RelpathDirname(ancestor) {
		if info, err := database.cachedInfo(ctx, ancestor, cache); err == nil {
			patterns = append(patterns, propertyIgnorePatterns(info.WorkingProperties[props.GlobalIgnores])...)
		}
		if ancestor == "" {
			break
		}
	}
	if cache != nil && ctx.Err() == nil {
		cache.dirIgnores[parent] = patterns
	}
	return patterns
}

func propertyIgnorePatterns(value []byte) []string {
	if len(value) == 0 {
		return nil
	}
	result := make([]string, 0, bytes.Count(value, []byte{'\n'})+1)
	for line := range bytes.Lines(value) {
		if trimmed := bytes.TrimSpace(line); len(trimmed) != 0 {
			result = append(result, string(trimmed))
		}
	}
	return result
}

func (database *Database) cachedInfo(ctx context.Context, relpath string, cache *statusWalkCache) (*Info, error) {
	if cache != nil {
		if info, ok := cache.infos[relpath]; ok {
			if info == nil {
				return nil, svn.NewError(svn.ErrWCPathNotFound, relpath)
			}
			return info, nil
		}
	}
	info, err := database.Info(ctx, filepath.Join(database.wcRoot, filepath.FromSlash(relpath)))
	if cache != nil {
		if err == nil {
			cache.infos[relpath] = info
		} else if errors.Is(err, svn.ErrWCPathNotFound) {
			cache.infos[relpath] = nil
		}
	}
	return info, err
}

func (database *Database) isSwitched(ctx context.Context, info *Info) bool {
	return database.isSwitchedCached(ctx, info, nil)
}

func (database *Database) isSwitchedCached(ctx context.Context, info *Info, cache *statusWalkCache) bool {
	if info.RelativePath == "" || info.FileExternal || info.Schedule != ScheduleNormal {
		return false
	}
	parentInfo, err := database.cachedInfo(ctx, svnpath.RelpathDirname(info.RelativePath), cache)
	if err != nil {
		return false
	}
	return info.RepositoryPath != path.Join(parentInfo.RepositoryPath, path.Base(info.RelativePath))
}

func (database *Database) readWCLocks(ctx context.Context, target string) ([]wcLockRow, error) {
	rows, err := database.sql.QueryContext(ctx, `SELECT local_dir_relpath, locked_levels FROM WC_LOCK WHERE wc_id = ?`, database.wcID)
	if err != nil {
		return nil, sqlTargetError("list working-copy locks for", target, err)
	}
	defer func() { _ = rows.Close() }()
	var locks []wcLockRow
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var lock wcLockRow
		if err := rows.Scan(&lock.relpath, &lock.levels); err != nil {
			return nil, sqlTargetError("scan working-copy lock for", target, err)
		}
		locks = append(locks, lock)
	}
	return locks, sqlTargetError("iterate working-copy locks for", target, rows.Err())
}

func (database *Database) hasWCLock(ctx context.Context, relpath string, cache *statusWalkCache) (bool, error) {
	var entries []wcLockRow
	if cache != nil {
		entries = cache.locks
	} else {
		var err error
		entries, err = database.readWCLocks(ctx, relpath)
		if err != nil {
			return false, err
		}
	}
	for _, lock := range entries {
		if lockCovers(lock.relpath, lock.levels, relpath) {
			return true, nil
		}
	}
	return false, nil
}

func withinDepth(target, candidate string, depth svn.Depth, file bool) bool {
	if candidate == target {
		return true
	}
	remainder := candidate
	if target != "" {
		if len(candidate) <= len(target) || candidate[len(target)] != '/' || !strings.HasPrefix(candidate, target) {
			return false
		}
		remainder = candidate[len(target)+1:]
	}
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
