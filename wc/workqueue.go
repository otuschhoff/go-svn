package wc

import (
	"bufio"
	"context"
	"crypto/sha1"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/otuschhoff/go-svn/internal/svnio"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
	"github.com/otuschhoff/go-svn/svn/skel"
)

const (
	workFileCommit     = "file-commit"
	workFileInstall    = "file-install"
	workFileRemove     = "file-remove"
	workDirRemove      = "dir-remove"
	workFileMove       = "file-move"
	workDirInstall     = "dir-install"
	workSyncFlags      = "sync-file-flags"
	workPrejInstall    = "prej-install"
	workRecordFileInfo = "record-fileinfo"
	workPostUpgrade    = "postupgrade"

	// Match working-copy creation modes; the user's umask applies on creation.
	workingDirectoryMode  os.FileMode = 0o755
	workingExecutableMode os.FileMode = 0o755
	workingFileMode       os.FileMode = 0o644
	writePermissionBits   os.FileMode = 0o222

	// maxSpecialFileBytes caps in-memory decoding of svn:special symlink payloads;
	// larger unknown-special payloads are streamed directly to disk.
	maxSpecialFileBytes = 64 << 10

	// maxWorkItemDepth caps nested skel work-item lists to prevent stack overflow
	// on malformed WORK_QUEUE rows.
	maxWorkItemDepth = 32

	workQueueBatchSize      = 256
	workQueueBatchInitCap   = 32
	workQueueBatchSavepoint = "SAVEPOINT workqueue_batch"
	// Always-false DELETE acquires SQLite's RESERVED write lock via
	// OP_Transaction(write=1) before reading WORK_QUEUE without touching or
	// deleting any row (even explicit negative IDs), honoring busy_timeout
	// and nesting cleanly inside outer transactions like updateEditor's
	// BEGIN IMMEDIATE.
	workQueueBatchWriteLock = "DELETE FROM WORK_QUEUE WHERE 0"
	workQueueBatchRollback  = "ROLLBACK TO SAVEPOINT workqueue_batch"
	workQueueBatchRelease   = "RELEASE SAVEPOINT workqueue_batch"
	workQueueEntrySavepoint = "SAVEPOINT workqueue_entry"
	workQueueEntryRollback  = "ROLLBACK TO SAVEPOINT workqueue_entry"
	workQueueEntryRelease   = "RELEASE SAVEPOINT workqueue_entry"

	adminTmpDirName          = "tmp"
	installTempPrefix        = "install-"
	postUpgradeFormatContent = "12\n"
	propertyRejectHeader     = "Property conflicts remain unresolved.\n"
)

// WorkItem encodes a working-copy queue operation and its arguments.
func WorkItem(operation string, arguments ...string) *skel.Node {
	children := make([]*skel.Node, 0, len(arguments)+1)
	children = append(children, skel.NewString(operation))
	for _, argument := range arguments {
		children = append(children, skel.NewString(argument))
	}
	return skel.NewList(children...)
}

// FileInstallWork builds a request to install from sourceRelpath, or the text base if the source is empty.
func FileInstallWork(relpath string, useCommitTimes, recordFileInfo bool, sourceRelpath string) *skel.Node {
	arguments := []string{relpath, boolString(useCommitTimes), boolString(recordFileInfo)}
	if sourceRelpath != "" {
		arguments = append(arguments, sourceRelpath)
	}
	return WorkItem(workFileInstall, arguments...)
}

// FileRemoveWork builds a request to remove a file if present.
func FileRemoveWork(relpath string) *skel.Node { return WorkItem(workFileRemove, relpath) }

// DirectoryRemoveWork requests removal of an empty directory or, if recursive, its entire tree.
func DirectoryRemoveWork(relpath string, recursive bool) *skel.Node {
	if recursive {
		return WorkItem(workDirRemove, relpath, "1")
	}
	return WorkItem(workDirRemove, relpath)
}

// FileMoveWork builds a request to move a working-copy path to destination.
func FileMoveWork(source, destination string) *skel.Node {
	return WorkItem(workFileMove, source, destination)
}

// DirectoryInstallWork builds a request to create a directory and any missing parents.
func DirectoryInstallWork(relpath string) *skel.Node { return WorkItem(workDirInstall, relpath) }

// SyncFileFlagsWork requests a permission update for a working file based on properties and lock state.
func SyncFileFlagsWork(relpath string) *skel.Node { return WorkItem(workSyncFlags, relpath) }

// PropertyRejectInstallWork builds a request to write a reject file for a property conflict.
func PropertyRejectInstallWork(relpath string) *skel.Node {
	return WorkItem(workPrejInstall, relpath)
}

// RecordFileInfoWork builds a request to cache a working file's size and modification time.
func RecordFileInfoWork(relpath string) *skel.Node { return WorkItem(workRecordFileInfo, relpath) }

// PostUpgradeWork builds a request to write the administrative format and entries files.
func PostUpgradeWork() *skel.Node { return WorkItem(workPostUpgrade) }

func nonNilContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func withoutCancel(ctx context.Context) context.Context {
	return context.WithoutCancel(nonNilContext(ctx))
}

// Enqueue stores a work item for replay and returns its queue ID.
// Standalone callers serialize with database's transaction gate so the insert
// cannot enter and be rolled back by a concurrent same-handle transaction.
func (database *Database) Enqueue(ctx context.Context, item *skel.Node) (int64, error) {
	return database.enqueueWithLock(ctx, item, true)
}

// enqueueInTx stores a work item inside an owning transaction that already
// holds database's transaction gate (e.g. updateEditor, repositoryCopy,
// applyMovedUpdate, or InstallFileExternal).
func (database *Database) enqueueInTx(ctx context.Context, item *skel.Node) (int64, error) {
	return database.enqueueWithLock(ctx, item, false)
}

func (database *Database) enqueueWithLock(ctx context.Context, item *skel.Node, lockTx bool) (int64, error) {
	if database == nil || database.sql == nil {
		return 0, svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	if !database.writable {
		return 0, svn.NewError(svn.ErrWCNotLocked, "database is read-only")
	}
	if item == nil {
		return 0, errInvalidWorkItem
	}
	data, err := item.MarshalBinary()
	if err != nil {
		return 0, fmt.Errorf("encode work item: %w", err)
	}
	prepared, err := database.prepare(ctx, stmtInsertWorkQueue) //nolint:sqlclosecheck // statement cached in Database.statements
	if err != nil {
		return 0, err
	}
	if lockTx {
		if err = database.acquireTxGate(ctx); err != nil {
			return 0, err
		}
		defer database.releaseTxGate()
	}
	database.workQueueMu.Lock()
	defer database.workQueueMu.Unlock()
	result, err := prepared.ExecContext(ctx, data)
	if err != nil {
		return 0, fmt.Errorf("enqueue work item: %w", err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("read enqueued work item ID: %w", err)
	}
	return id, nil
}

// RunWorkQueue replays pending work in order and synchronizes optional pristines.
func (database *Database) RunWorkQueue(ctx context.Context) error {
	if err := database.runWorkQueue(ctx); err != nil {
		return err
	}
	return database.syncPristines(ctx)
}

type workQueueEntry struct {
	id   int64
	data []byte
}

func (database *Database) nextWorkQueueBatch(ctx context.Context) ([]workQueueEntry, error) {
	prepared, err := database.prepare(ctx, stmtWorkQueueBatch) //nolint:sqlclosecheck // statement cached in Database.statements
	if err != nil {
		return nil, err
	}
	rows, err := prepared.QueryContext(ctx, workQueueBatchSize)
	if err != nil {
		return nil, fmt.Errorf("read next work items: %w", err)
	}
	defer func() { _ = rows.Close() }()
	batch := make([]workQueueEntry, 0, workQueueBatchInitCap)
	for rows.Next() {
		var entry workQueueEntry
		if scanErr := rows.Scan(&entry.id, &entry.data); scanErr != nil {
			return nil, fmt.Errorf("scan work item: %w", scanErr)
		}
		batch = append(batch, entry)
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return nil, fmt.Errorf("iterate work items: %w", rowsErr)
	}
	if closeErr := rows.Close(); closeErr != nil {
		return nil, fmt.Errorf("close work items: %w", closeErr)
	}
	return batch, nil
}

// runWorkQueue replays WORK_QUEUE items in batches inside write-locked SQLite
// savepoints so large checkouts/commits avoid two autocommitted journal fsyncs
// per file and concurrent handles/processes cannot prefetch or execute the same
// items twice. Completed items in a batch are committed even if a later item
// fails so the failing item stays at the head of WORK_QUEUE for crash-safe replay.
func (database *Database) runWorkQueue(ctx context.Context) error {
	if database == nil || database.sql == nil {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	if !database.writable {
		return svn.NewError(svn.ErrWCNotLocked, "database is read-only")
	}
	deleteStmt, err := database.prepare(ctx, stmtWorkQueueDelete)
	if err != nil {
		return err
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		more, err := database.runNextWorkQueueBatch(ctx, deleteStmt)
		if err != nil || !more {
			return err
		}
	}
}

func (database *Database) beginWorkQueueBatch(ctx context.Context) error {
	// SAVEPOINT starts a transaction when called standalone and nests safely
	// when a caller already holds an outer transaction on the single connection.
	if _, err := database.sql.ExecContext(ctx, workQueueBatchSavepoint); err != nil {
		return fmt.Errorf("begin work queue batch: %w", err)
	}
	if _, err := database.sql.ExecContext(ctx, workQueueBatchWriteLock); err != nil {
		noCancel := withoutCancel(ctx)
		_, _ = database.sql.ExecContext(noCancel, workQueueBatchRollback)
		_, _ = database.sql.ExecContext(noCancel, workQueueBatchRelease)
		return fmt.Errorf("lock work queue batch: %w", err)
	}
	return nil
}

func (database *Database) runNextWorkQueueBatch(ctx context.Context, deleteStmt *sql.Stmt) (bool, error) {
	if err := database.acquireTxGate(ctx); err != nil {
		return false, err
	}
	defer database.releaseTxGate()
	database.workQueueMu.Lock()
	defer database.workQueueMu.Unlock()
	if err := database.beginWorkQueueBatch(ctx); err != nil {
		return false, err
	}
	batch, err := database.nextWorkQueueBatch(ctx)
	if err != nil || len(batch) == 0 {
		return false, database.finishWorkQueueBatch(ctx, err)
	}
	_, runErr := database.executeWorkQueueBatch(ctx, deleteStmt, batch)
	return true, database.finishWorkQueueBatch(ctx, runErr)
}

// runWorkEntries replays only the caller-owned WORK_QUEUE row IDs inside a
// write-locked savepoint, avoiding draining or racing with WORK_QUEUE items
// belonging to disjoint subtree locks in the same working copy.
func (database *Database) runWorkEntries(ctx context.Context, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	if database == nil || database.sql == nil {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	if !database.writable {
		return svn.NewError(svn.ErrWCNotLocked, "database is read-only")
	}
	deleteStmt, err := database.prepare(ctx, stmtWorkQueueDelete)
	if err != nil {
		return err
	}
	if err = database.acquireTxGate(ctx); err != nil {
		return err
	}
	defer database.releaseTxGate()
	database.workQueueMu.Lock()
	defer database.workQueueMu.Unlock()
	_, err = database.runWorkEntriesLocked(ctx, deleteStmt, ids)
	return err
}

// runWorkEntriesInTx replays only the caller-owned WORK_QUEUE row IDs inside
// an owning BEGIN IMMEDIATE transaction that already holds database's txGate
// (e.g. updateEditor.commitUpdate), avoiding draining sibling subtree items.
func (database *Database) runWorkEntriesInTx(ctx context.Context, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	if database == nil || database.sql == nil {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	if !database.writable {
		return svn.NewError(svn.ErrWCNotLocked, "database is read-only")
	}
	deleteStmt, err := database.prepare(ctx, stmtWorkQueueDelete)
	if err != nil {
		return err
	}
	database.workQueueMu.Lock()
	defer database.workQueueMu.Unlock()
	_, err = database.runWorkEntriesLocked(ctx, deleteStmt, ids)
	return err
}

func (database *Database) runWorkEntriesLocked(ctx context.Context, deleteStmt *sql.Stmt, ids []int64) (int, error) {
	if err := database.beginWorkQueueBatch(ctx); err != nil {
		return 0, err
	}
	completed := 0
	var runErr error
	for chunk := range slices.Chunk(ids, workQueueBatchSize) {
		batch, err := database.loadWorkQueueEntries(ctx, chunk)
		if err != nil {
			runErr = err
			break
		}
		if len(batch) == 0 {
			continue
		}
		n, err := database.executeWorkQueueBatch(ctx, deleteStmt, batch)
		completed += n
		if err != nil {
			runErr = err
			break
		}
	}
	return completed, database.finishWorkQueueBatch(ctx, runErr)
}

func (database *Database) loadWorkQueueEntries(ctx context.Context, ids []int64) ([]workQueueEntry, error) {
	batch := make([]workQueueEntry, 0, len(ids))
	for _, id := range ids {
		var data []byte
		err := database.sql.QueryRowContext(ctx, `SELECT work FROM WORK_QUEUE WHERE id = ?`, id).Scan(&data)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read work item %d: %w", id, err)
		}
		batch = append(batch, workQueueEntry{id: id, data: data})
	}
	return batch, nil
}

func (database *Database) finishWorkQueueBatch(ctx context.Context, runErr error) error {
	noCancel := withoutCancel(ctx)
	// Release rather than roll back when completed == 0: no work item has
	// committed SQLite writes before failing, so releasing avoids rolling back
	// any unrelated write on the same connection while keeping the failing item
	// at the head of WORK_QUEUE.
	if _, releaseErr := database.sql.ExecContext(noCancel, workQueueBatchRelease); releaseErr != nil {
		_, _ = database.sql.ExecContext(noCancel, workQueueBatchRollback)
		_, _ = database.sql.ExecContext(noCancel, workQueueBatchRelease)
		if runErr != nil {
			return runErr
		}
		return fmt.Errorf("commit work queue batch: %w", releaseErr)
	}
	return runErr
}

type workQueueBatchState struct {
	completed      int
	pending        []pendingFileInstall
	pendingCommits []pendingFileCommit
	seenPaths      map[string]bool
	seenDirs       map[string]bool
}

func (s *workQueueBatchState) enqueue(entryID int64, item *skel.Node) bool {
	if len(s.pendingCommits) == 0 {
		if install, ok := parsePendingFileInstall(entryID, item); ok && !s.seenPaths[install.relpath] {
			s.seenPaths[install.relpath] = true
			s.pending = append(s.pending, install)
			return true
		}
	}
	if len(s.pending) == 0 {
		if commit, ok := parsePendingFileCommit(entryID, item); ok && !s.seenPaths[commit.relpath] {
			s.seenPaths[commit.relpath] = true
			s.pendingCommits = append(s.pendingCommits, commit)
			return true
		}
	}
	return false
}

func (s *workQueueBatchState) flush(ctx context.Context, database *Database, deleteStmt *sql.Stmt) error {
	if len(s.pending) != 0 {
		n, err := database.runPendingFileInstalls(ctx, deleteStmt, s.pending, s.seenDirs)
		s.completed += n
		clear(s.seenPaths)
		s.pending = s.pending[:0]
		if err != nil {
			return err
		}
	}
	if len(s.pendingCommits) != 0 {
		n, err := database.runPendingFileCommits(ctx, deleteStmt, s.pendingCommits)
		s.completed += n
		clear(s.seenPaths)
		s.pendingCommits = s.pendingCommits[:0]
		return err
	}
	return nil
}

func (database *Database) executeWorkQueueBatch(ctx context.Context, deleteStmt *sql.Stmt, batch []workQueueEntry) (int, error) {
	state := workQueueBatchState{
		seenPaths: make(map[string]bool),
		seenDirs:  make(map[string]bool),
	}
	allowParallel := database.StorePristine()
	for _, entry := range batch {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return state.completed, ctxErr
		}
		item, err := skel.Parse(entry.data)
		// Pristines-on-demand (format 32, !StorePristine) may hydrate missing
		// bases via SQLite/RA during OpenPristine, so keep those sequential.
		if err == nil && allowParallel && state.enqueue(entry.id, item) {
			continue
		}
		if flushErr := state.flush(ctx, database, deleteStmt); flushErr != nil {
			return state.completed, flushErr
		}
		if err = database.runSingleWorkEntry(ctx, deleteStmt, entry.id, item, err); err != nil {
			return state.completed, err
		}
		state.completed++
	}
	if flushErr := state.flush(ctx, database, deleteStmt); flushErr != nil {
		return state.completed, flushErr
	}
	return state.completed, nil
}

type pendingFileCommit struct {
	entryID int64
	relpath string
}

type preparedFileCommit struct {
	pending      pendingFileCommit
	name         string
	info         *Info
	stat         os.FileInfo
	needsInstall bool
	recordStat   bool
	err          error
}

func parsePendingFileCommit(entryID int64, item *skel.Node) (pendingFileCommit, bool) {
	if !item.IsList() || len(item.Children) != 2 || !item.Children[0].IsAtom() || !item.Children[1].IsAtom() {
		return pendingFileCommit{}, false
	}
	if string(item.Children[0].Atom) != workFileCommit {
		return pendingFileCommit{}, false
	}
	return pendingFileCommit{entryID: entryID, relpath: string(item.Children[1].Atom)}, true
}

// runPendingFileCommits verifies working files and syncs flags in parallel
// across a bounded worker pool, then records timestamps and deletes completed
// work-queue entries sequentially inside the active SAVEPOINT.
func (database *Database) runPendingFileCommits(ctx context.Context, deleteStmt *sql.Stmt, pending []pendingFileCommit) (int, error) {
	items := make([]preparedFileCommit, len(pending))
	for i, p := range pending {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, ctxErr
		}
		name, err := database.resolveWorkPath(p.relpath)
		var info *Info
		if err == nil {
			info, err = database.Info(ctx, name)
		}
		items[i] = preparedFileCommit{pending: p, name: name, info: info, err: err}
	}
	runParallel(ctx, len(items), func(idx int) {
		if items[idx].err == nil {
			database.verifyCommittedFile(&items[idx])
		}
	})
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return database.finishPreparedCommits(ctx, deleteStmt, items)
}

func (database *Database) verifyCommittedFile(item *preparedFileCommit) {
	stat, err := os.Lstat(item.name)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		item.err = fmt.Errorf("check working file after commit: %w", err)
		return
	}
	if !stat.Mode().IsRegular() {
		return
	}
	file, err := os.OpenInRoot(database.wcRoot, filepath.FromSlash(item.info.RelativePath))
	if err != nil {
		item.err = fmt.Errorf("open working file after commit: %w", err)
		return
	}
	sum, err := streamingWorkingSHA1(item.info, file)
	if closeErr := file.Close(); err == nil && closeErr != nil {
		item.err = fmt.Errorf("close working file after commit: %w", closeErr)
		return
	}
	if err != nil {
		item.err = err
		return
	}
	if item.info.Checksum == nil || !item.info.Checksum.Equal(sum) {
		return
	}
	if len(item.info.WorkingProperties[props.Keywords]) != 0 || len(item.info.WorkingProperties[props.EOLStyle]) != 0 {
		item.needsInstall = true
		return
	}
	if err := syncFileFlagsForInfo(item.info); err != nil {
		item.err = err
		return
	}
	item.stat = stat
	item.recordStat = true
}

// streamingWorkingSHA1 computes the canonical SHA-1 digest of a regular
// working file in O(1) memory without buffering large binaries on the heap.
func streamingWorkingSHA1(info *Info, file io.Reader) (svn.Checksum, error) {
	h := sha1.New()
	if len(info.WorkingProperties[props.Special]) != 0 ||
		(len(info.WorkingProperties[props.Keywords]) == 0 && len(info.WorkingProperties[props.EOLStyle]) == 0) {
		bufPtr := acquireCopyBuf()
		_, err := io.CopyBuffer(h, file, *bufPtr)
		releaseCopyBuf(bufPtr)
		if err != nil {
			return svn.Checksum{}, fmt.Errorf("hash working file: %w", err)
		}
		return svn.Checksum{Kind: svn.ChecksumSHA1, Digest: h.Sum(nil)}, nil
	}
	keywords := props.ParseKeywords(string(info.WorkingProperties[props.Keywords]), props.KeywordContext{
		Author: info.ChangedAuthor, Basename: filepath.Base(info.Path), Date: info.ChangedDate,
		Path: info.RepositoryPath, Revision: info.ChangedRevision, RootURL: info.RepositoryRoot, URL: info.URL,
	})
	if err := props.DetranslateFile(file, h, string(info.WorkingProperties[props.EOLStyle]), keywords, true); err != nil {
		return svn.Checksum{}, fmt.Errorf("detranslate working file: %w", err)
	}
	return svn.Checksum{Kind: svn.ChecksumSHA1, Digest: h.Sum(nil)}, nil
}

func (database *Database) finishPreparedCommits(ctx context.Context, deleteStmt *sql.Stmt, items []preparedFileCommit) (int, error) {
	completed := 0
	for i := range items {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return completed, ctxErr
		}
		item := &items[i]
		if item.err != nil {
			return completed, fmt.Errorf("%w: work item %d: %w", svn.NewError(svn.ErrWCBadAdmLog, ""), item.pending.entryID, item.err)
		}
		if err := database.runWorkEntrySavepoint(ctx, deleteStmt, item.pending.entryID, func() error {
			if item.needsInstall {
				return database.installFile(ctx, item.pending.relpath, "", false, true)
			}
			if item.recordStat {
				return database.saveFileInfo(ctx, item.pending.relpath, item.stat)
			}
			return nil
		}); err != nil {
			return completed, err
		}
		completed++
	}
	return completed, nil
}

func (database *Database) runSingleWorkEntry(ctx context.Context, deleteStmt *sql.Stmt, entryID int64, item *skel.Node, parseErr error) error {
	if parseErr != nil {
		return fmt.Errorf("%w: work item %d: %w", svn.NewError(svn.ErrWCBadAdmLog, ""), entryID, parseErr)
	}
	return database.runWorkEntrySavepoint(ctx, deleteStmt, entryID, func() error {
		return database.runWorkItem(ctx, item)
	})
}

// runWorkEntrySavepoint wraps one work item's SQLite writes and WORK_QUEUE
// deletion in a nested savepoint so a failing operation or WORK_QUEUE delete
// rolls back that entry's partial metadata changes without undoing previously
// completed rows in workqueue_batch.
func (database *Database) runWorkEntrySavepoint(ctx context.Context, deleteStmt *sql.Stmt, entryID int64, fn func() error) error {
	if _, err := database.sql.ExecContext(ctx, workQueueEntrySavepoint); err != nil {
		return fmt.Errorf("begin work item %d: %w", entryID, err)
	}
	rollbackEntry := func() {
		noCancel := withoutCancel(ctx)
		_, _ = database.sql.ExecContext(noCancel, workQueueEntryRollback)
		_, _ = database.sql.ExecContext(noCancel, workQueueEntryRelease)
	}
	if err := fn(); err != nil {
		rollbackEntry()
		// Keep the work queue code primary even when the cause is an *svn.Error.
		return fmt.Errorf("%w: work item %d: %w", svn.NewError(svn.ErrWCBadAdmLog, ""), entryID, err)
	}
	if _, err := deleteStmt.ExecContext(ctx, entryID); err != nil {
		rollbackEntry()
		return fmt.Errorf("delete completed work item %d: %w", entryID, err)
	}
	if _, err := database.sql.ExecContext(withoutCancel(ctx), workQueueEntryRelease); err != nil {
		rollbackEntry()
		return fmt.Errorf("commit work item %d: %w", entryID, err)
	}
	return nil
}

type pendingFileInstall struct {
	entryID        int64
	relpath        string
	sourceRelpath  string
	useCommitTimes bool
	record         bool
}

type preparedFileInstall struct {
	pending    pendingFileInstall
	info       *Info
	sourcePath string
	stat       os.FileInfo
	err        error
}

func workAtom(node *skel.Node) (string, bool) {
	if node == nil || !node.IsAtom() {
		return "", false
	}
	return string(node.Atom), true
}

func parsePendingFileInstall(entryID int64, item *skel.Node) (pendingFileInstall, bool) {
	if item == nil || !item.IsList() || len(item.Children) < 4 || len(item.Children) > 5 {
		return pendingFileInstall{}, false
	}
	op, ok := workAtom(item.Children[0])
	if !ok || op != workFileInstall {
		return pendingFileInstall{}, false
	}
	relpath, ok := workAtom(item.Children[1])
	if !ok {
		return pendingFileInstall{}, false
	}
	useCommitTimes, err := workBool(item.Children[2])
	if err != nil {
		return pendingFileInstall{}, false
	}
	record, err := workBool(item.Children[3])
	if err != nil {
		return pendingFileInstall{}, false
	}
	source := ""
	if len(item.Children) == 5 {
		if source, ok = workAtom(item.Children[4]); !ok {
			return pendingFileInstall{}, false
		}
	}
	return pendingFileInstall{
		entryID:        entryID,
		relpath:        relpath,
		sourceRelpath:  source,
		useCommitTimes: useCommitTimes,
		record:         record,
	}, true
}

// runPendingFileInstalls resolves SQLite metadata sequentially, materializes
// distinct working files in parallel across a bounded worker pool, and records
// stat metadata + deletes completed queue rows in original queue order.
func (database *Database) runPendingFileInstalls(ctx context.Context, deleteStmt *sql.Stmt, pending []pendingFileInstall, seenDirs map[string]bool) (int, error) {
	items := make([]preparedFileInstall, len(pending))
	for i, p := range pending {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, ctxErr
		}
		info, sourcePath, err := database.prepareInstallMeta(ctx, p, seenDirs)
		items[i] = preparedFileInstall{pending: p, info: info, sourcePath: sourcePath, err: err}
	}
	runParallel(ctx, len(items), func(idx int) {
		if items[idx].err == nil {
			items[idx].stat, items[idx].err = database.materializeWorkingFile(&items[idx])
		}
	})
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return database.commitPreparedInstalls(ctx, deleteStmt, items)
}

func (database *Database) commitPreparedInstalls(ctx context.Context, deleteStmt *sql.Stmt, items []preparedFileInstall) (int, error) {
	completed := 0
	for i := range items {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return completed, ctxErr
		}
		item := &items[i]
		if item.err != nil {
			return completed, fmt.Errorf("%w: work item %d: %w", svn.NewError(svn.ErrWCBadAdmLog, ""), item.pending.entryID, item.err)
		}
		if err := database.runWorkEntrySavepoint(ctx, deleteStmt, item.pending.entryID, func() error {
			if item.pending.record {
				return database.saveFileInfo(ctx, item.pending.relpath, item.stat)
			}
			return nil
		}); err != nil {
			return completed, err
		}
		completed++
	}
	return completed, nil
}

func (database *Database) prepareInstallMeta(ctx context.Context, p pendingFileInstall, seenDirs map[string]bool) (*Info, string, error) {
	targetPath, err := database.resolveWorkPath(p.relpath)
	if err != nil {
		return nil, "", err
	}
	info, err := database.Info(ctx, targetPath)
	if err != nil {
		return nil, "", err
	}
	var sourcePath string
	switch {
	case p.sourceRelpath != "":
		sourcePath, err = database.resolveWorkPath(p.sourceRelpath)
		if err != nil {
			return nil, "", err
		}
	case info.Checksum != nil:
		sourcePath = database.pristinePath(*info.Checksum)
	default:
		baseInfo, baseErr := database.BaseInfo(ctx, info.Path)
		if baseErr != nil {
			return nil, "", baseErr
		}
		if baseInfo.Checksum == nil {
			return nil, "", svn.ErrWCCorruptTextBase
		}
		sourcePath = database.pristinePath(*baseInfo.Checksum)
	}
	parent := filepath.Dir(info.Path)
	if !seenDirs[parent] {
		if err = os.MkdirAll(parent, workingDirectoryMode); err != nil {
			return nil, "", fmt.Errorf("create parent directory for %q: %w", p.relpath, err)
		}
		seenDirs[parent] = true
	}
	return info, sourcePath, nil
}

func (database *Database) materializeWorkingFile(item *preparedFileInstall) (os.FileInfo, error) {
	info := item.info
	p := item.pending
	special := len(info.WorkingProperties[props.Special]) != 0
	untranslated := len(info.WorkingProperties[props.Keywords]) == 0 && len(info.WorkingProperties[props.EOLStyle]) == 0
	if !special && p.sourceRelpath == "" && untranslated {
		if stat, done, err := tryDirectCloneInstall(item.sourcePath, info, p); done || err != nil {
			return stat, err
		}
	}
	source, err := os.Open(item.sourcePath)
	if err != nil {
		if p.sourceRelpath != "" {
			return nil, fmt.Errorf("open installation source for %q: %w", p.relpath, err)
		}
		return nil, svn.Wrap(svn.ErrWCCorruptTextBase, err.Error(), err)
	}
	// Fast path for brand-new regular files (checkout): create directly with
	// O_CREATE|O_EXCL to skip .svn/tmp CreateTemp + Rename + failing unlink.
	// In-place retranslation (sourceRelpath != "") and existing files fall back
	// to atomic CreateTemp + Rename.
	if !special && p.sourceRelpath == "" {
		mode := targetWorkingFileMode(info)
		if dst, openErr := os.OpenFile(info.Path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode); openErr == nil {
			return finishDirectInstall(info, p, source, dst, mode)
		} else if !errors.Is(openErr, os.ErrExist) {
			_ = source.Close()
			return nil, fmt.Errorf("create working file %q: %w", p.relpath, openErr)
		}
	}
	return database.materializeWorkingFileAtomic(info, p, source, special)
}

func tryDirectCloneInstall(sourcePath string, info *Info, p pendingFileInstall) (os.FileInfo, bool, error) {
	mode := targetWorkingFileMode(info)
	cloned, err := tryCloneWorkingFile(sourcePath, info.Path, mode)
	if errors.Is(err, os.ErrExist) || !cloned && err == nil {
		return nil, false, nil
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, true, svn.Wrap(svn.ErrWCCorruptTextBase, err.Error(), err)
		}
		return nil, true, fmt.Errorf("clone working file %q: %w", p.relpath, err)
	}
	if p.useCommitTimes && !info.ChangedDate.IsZero() {
		_ = os.Chtimes(info.Path, info.ChangedDate, info.ChangedDate)
	}
	if !p.record {
		return nil, true, nil
	}
	stat, statErr := os.Lstat(info.Path)
	if statErr != nil {
		return nil, true, fmt.Errorf("record working file info: %w", statErr)
	}
	return stat, true, nil
}

func (database *Database) materializeWorkingFileAtomic(info *Info, p pendingFileInstall, source *os.File, special bool) (os.FileInfo, error) {
	temporary, err := os.CreateTemp(filepath.Join(database.wcRoot, adminDirName, adminTmpDirName), installTempPrefix)
	if err != nil {
		_ = source.Close()
		return nil, fmt.Errorf("create temporary file for %q: %w", p.relpath, err)
	}
	if err = prepareWorkingFile(info, p.relpath, source, temporary, special); err != nil {
		return nil, err
	}
	if p.useCommitTimes && !info.ChangedDate.IsZero() && !special {
		_ = os.Chtimes(info.Path, info.ChangedDate, info.ChangedDate)
	}
	if err = syncFileFlagsForInfo(info); err != nil {
		return nil, err
	}
	if !p.record {
		return nil, nil
	}
	stat, err := os.Lstat(info.Path)
	if err != nil {
		return nil, fmt.Errorf("record working file info: %w", err)
	}
	return stat, nil
}

func targetWorkingFileMode(info *Info) os.FileMode {
	mode := workingFileMode
	if _, ok := info.WorkingProperties[props.Executable]; ok {
		mode = workingExecutableMode
	}
	if info.Schedule == ScheduleNormal && len(info.BaseProperties[props.NeedsLock]) != 0 && len(info.WorkingProperties[props.NeedsLock]) != 0 && info.Lock == nil {
		mode &^= writePermissionBits
	}
	return mode
}

func finishDirectInstall(info *Info, p pendingFileInstall, source, dst *os.File, mode os.FileMode) (os.FileInfo, error) {
	err := writeWorkingFileContents(info, source, dst)
	if closeErr := source.Close(); err == nil {
		err = closeErr
	}
	var stat os.FileInfo
	needCommitTime := p.useCommitTimes && !info.ChangedDate.IsZero()
	if err == nil && p.record && !needCommitTime {
		stat, err = dst.Stat()
	}
	if closeErr := dst.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(info.Path)
		return nil, fmt.Errorf("install working file %q: %w", p.relpath, err)
	}
	if mode != workingFileMode {
		if chmodErr := os.Chmod(info.Path, mode); chmodErr != nil {
			return nil, fmt.Errorf("sync working file flags: %w", chmodErr)
		}
	}
	if !needCommitTime {
		return stat, nil
	}
	_ = os.Chtimes(info.Path, info.ChangedDate, info.ChangedDate)
	if !p.record {
		return nil, nil
	}
	stat, err = os.Lstat(info.Path)
	if err != nil {
		return nil, fmt.Errorf("record working file info: %w", err)
	}
	return stat, nil
}

func writeWorkingFileContents(info *Info, source io.Reader, dst *os.File) error {
	if len(info.WorkingProperties[props.Keywords]) == 0 && len(info.WorkingProperties[props.EOLStyle]) == 0 {
		if srcFile, ok := source.(*os.File); ok && tryCloneOpenFiles(srcFile, dst) {
			return nil
		}
		bufPtr := acquireCopyBuf()
		_, err := io.CopyBuffer(dst, source, *bufPtr)
		releaseCopyBuf(bufPtr)
		return err
	}
	keywords := props.ParseKeywords(string(info.WorkingProperties[props.Keywords]), props.KeywordContext{
		Author: info.ChangedAuthor, Basename: filepath.Base(info.Path), Date: info.ChangedDate,
		Path: info.RepositoryPath, Revision: info.ChangedRevision, RootURL: info.RepositoryRoot, URL: info.URL,
	})
	bw := bufio.NewWriter(dst)
	err := props.Translate(bufio.NewReader(source), bw, string(info.WorkingProperties[props.EOLStyle]), keywords, true, true)
	if flushErr := bw.Flush(); err == nil {
		err = flushErr
	}
	return err
}

var (
	errInvalidWorkItem          = errors.New("invalid work item")
	errInvalidWorkItemOperation = errors.New("invalid work item operation")
	errTraversesSymlink         = errors.New("traverses symlink")
	errInvalidFileCommit        = errors.New("invalid file-commit")
	errInvalidFileInstall       = errors.New("invalid file-install")
	errInvalidDirRemove         = errors.New("invalid dir-remove")
	errInvalidFileMove          = errors.New("invalid file-move")
	errInvalidSyncFlags         = errors.New("invalid sync-file-flags")
	errInvalidPrejInstall       = errors.New("invalid prej-install")
	errInvalidRecordFileInfo    = errors.New("invalid record-fileinfo")
)

func (database *Database) runWorkItem(ctx context.Context, item *skel.Node) error {
	return database.runWorkItemDepth(ctx, item, 0)
}

func (database *Database) runWorkItemDepth(ctx context.Context, item *skel.Node, depth int) error {
	if depth > maxWorkItemDepth || item == nil || !item.IsList() || len(item.Children) == 0 {
		return errInvalidWorkItem
	}
	if item.Children[0] != nil && item.Children[0].IsList() {
		for _, child := range item.Children {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := database.runWorkItemDepth(ctx, child, depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	op, ok := workAtom(item.Children[0])
	if !ok {
		return errInvalidWorkItemOperation
	}
	return database.runWorkOperation(ctx, op, item.Children[1:])
}

func (database *Database) runWorkOperation(ctx context.Context, operation string, arguments []*skel.Node) error {
	switch operation {
	case workFileCommit:
		relpath, ok := singleWorkAtom(arguments)
		if !ok {
			return errInvalidFileCommit
		}
		return database.commitFile(ctx, relpath)
	case workFileInstall:
		return database.runFileInstall(ctx, arguments)
	case workFileRemove:
		return database.runFileRemove(ctx, arguments)
	case workDirRemove:
		return database.runDirectoryRemove(ctx, arguments)
	case workFileMove:
		return database.runFileMove(arguments)
	case workDirInstall:
		target, err := database.workPath(arguments, 1, 0)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(target, workingDirectoryMode); err != nil {
			return fmt.Errorf("install working directory: %w", err)
		}
		return nil
	case workSyncFlags:
		relpath, ok := singleWorkAtom(arguments)
		if !ok {
			return errInvalidSyncFlags
		}
		return database.syncFileFlags(ctx, relpath)
	case workPrejInstall:
		relpath, ok := singleWorkAtom(arguments)
		if !ok {
			return errInvalidPrejInstall
		}
		return database.installPropertyReject(ctx, relpath)
	case workRecordFileInfo:
		return database.runRecordFileInfo(ctx, arguments)
	case workPostUpgrade:
		return database.runPostUpgrade()
	default:
		return fmt.Errorf("unrecognized operation %q", operation)
	}
}

func (database *Database) runFileMove(arguments []*skel.Node) error {
	if len(arguments) != 2 {
		return errInvalidFileMove
	}
	source, err := database.workPath(arguments, 2, 0)
	if err != nil {
		return err
	}
	destination, err := database.workPath(arguments, 2, 1)
	if err != nil {
		return err
	}
	return movePath(source, destination)
}

func (database *Database) runPostUpgrade() error {
	for _, name := range []string{"format", "entries"} {
		if err := os.WriteFile(filepath.Join(database.wcRoot, adminDirName, name), []byte(postUpgradeFormatContent), workingFileMode); err != nil {
			return fmt.Errorf("write post-upgrade .svn/%s: %w", name, err)
		}
	}
	return nil
}

func singleWorkAtom(arguments []*skel.Node) (string, bool) {
	if len(arguments) != 1 {
		return "", false
	}
	return workAtom(arguments[0])
}

func (database *Database) runFileInstall(ctx context.Context, arguments []*skel.Node) error {
	if len(arguments) < 3 || len(arguments) > 4 {
		return errInvalidFileInstall
	}
	relpath, ok := workAtom(arguments[0])
	if !ok {
		return errInvalidFileInstall
	}
	useCommitTimes, err := workBool(arguments[1])
	if err != nil {
		return err
	}
	record, err := workBool(arguments[2])
	if err != nil {
		return err
	}
	source := ""
	if len(arguments) == 4 {
		if source, ok = workAtom(arguments[3]); !ok {
			return errInvalidFileInstall
		}
	}
	return database.installFile(ctx, relpath, source, useCommitTimes, record)
}

func (database *Database) runFileRemove(ctx context.Context, arguments []*skel.Node) error {
	relpath, ok := singleWorkAtom(arguments)
	if !ok {
		return fmt.Errorf("%w: expected 1 path argument", errInvalidWorkItem)
	}
	target, absent, err := database.resolveWorkRemovePath(relpath)
	if err != nil || absent {
		return err
	}
	canonicalRel, relErr := database.localRelpath(target)
	if relErr != nil {
		return relErr
	}
	// Never remove a file inside an independent or nested working copy
	// (including replacement WCs rooted above an old external's defining dir),
	// while still allowing .svn/tmp temp-file removals in this WC.
	if canonicalRel != adminDirName && !strings.HasPrefix(canonicalRel, adminDirName+"/") {
		inNested, nestedErr := database.hasNestedWCBoundary(svnpath.RelpathDirname(canonicalRel))
		if nestedErr != nil || inNested {
			return nestedErr
		}
	}
	// Revalidate at replay time using the normalized WC-relative path so a
	// stale queued file-remove cannot delete a normal or incomplete
	// working-layer node (op_depth>0), while still allowing base-layer
	// (op_depth=0) remove/install sequences and .svn/tmp temp-file removals.
	node, nodeErr := database.readNode(ctx, "NODES_CURRENT", canonicalRel)
	if nodeErr != nil && !errors.Is(nodeErr, svn.ErrWCPathNotFound) {
		return nodeErr
	}
	if nodeErr == nil && node.opDepth > 0 && (node.presence == string(PresenceNormal) || node.presence == string(PresenceIncomplete)) {
		return nil
	}
	// Match Apache svn_io_remove_file2: never let Go's os.Remove fall back to
	// rmdir and silently delete an empty directory that replaced the file.
	stat, statErr := os.Lstat(target)
	if errors.Is(statErr, os.ErrNotExist) || errors.Is(statErr, syscall.ENOTDIR) {
		return nil
	}
	if statErr != nil {
		return fmt.Errorf("inspect file before removal: %w", statErr)
	}
	if stat.IsDir() {
		return nil
	}
	return removeFile(target)
}

func (database *Database) hasNestedWCBoundary(relpath string) (bool, error) {
	for dir := relpath; dir != ""; dir = svnpath.RelpathDirname(dir) {
		_, err := os.Lstat(filepath.Join(database.wcRoot, filepath.FromSlash(dir), adminDirName))
		if err == nil {
			return true, nil
		}
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			continue
		}
		return false, fmt.Errorf("inspect ancestor working-copy boundary %q: %w", dir, err)
	}
	return false, nil
}

// VerifyNoWork rejects mutating operations such as Add, Mkdir, and Commit when
// WORK_QUEUE still has pending items from an interrupted operation, matching
// Apache Subversion's libsvn_wc/wc_db.c:verify_no_work (E155037). Standalone
// callers serialize with txGate so uncommitted work rows from another
// goroutine's active transaction on the same handle are not mistaken for
// interrupted work.
func (database *Database) VerifyNoWork(ctx context.Context) error {
	if database == nil || database.sql == nil {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	if err := database.acquireTxGate(ctx); err != nil {
		return err
	}
	defer database.releaseTxGate()
	return database.verifyNoWorkLocked(ctx)
}

func (database *Database) verifyNoWorkLocked(ctx context.Context) error {
	var pending bool
	if err := database.sql.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM WORK_QUEUE)`).Scan(&pending); err != nil {
		return sqlError("check pending work queue", err)
	}
	if pending {
		return svn.NewError(svn.ErrWCCleanupRequired, "Previous operation has not finished; run 'cleanup' if it was interrupted")
	}
	return nil
}

// verifyNoWorkForPath rejects a subtree mutation when WORK_QUEUE already has
// pending work overlapping targetRel (same path, ancestor, descendant, global,
// or malformed), while leaving strictly disjoint sibling subtrees untouched.
func (database *Database) verifyNoWorkForPath(ctx context.Context, targetRel string) error {
	if database == nil || database.sql == nil {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	if err := database.acquireTxGate(ctx); err != nil {
		return err
	}
	defer database.releaseTxGate()
	return database.verifyNoWorkForPathLocked(ctx, targetRel)
}

func (database *Database) verifyNoWorkForPathLocked(ctx context.Context, targetRel string) error {
	return verifyNoWorkForPathQuery(ctx, database.sql, targetRel)
}

type workQueueQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func verifyNoWorkForPathQuery(ctx context.Context, q workQueueQuerier, targetRel string) error {
	targetRel = svnpath.RelpathCanonicalize(targetRel)
	if targetRel == "" {
		var pending bool
		if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM WORK_QUEUE)`).Scan(&pending); err != nil {
			return sqlError("check pending work queue", err)
		}
		if pending {
			return svn.NewError(svn.ErrWCCleanupRequired, "Previous operation has not finished; run 'cleanup' if it was interrupted")
		}
		return nil
	}
	rows, err := q.QueryContext(ctx, `SELECT work FROM WORK_QUEUE ORDER BY id`)
	if err != nil {
		return sqlError("check pending work queue", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var data []byte
		if err = rows.Scan(&data); err != nil {
			return sqlError("scan pending work queue", err)
		}
		if workItemOverlapsPath(data, targetRel) {
			return svn.NewError(svn.ErrWCCleanupRequired, "Previous operation has not finished; run 'cleanup' if it was interrupted")
		}
	}
	if err = rows.Err(); err != nil {
		return sqlError("iterate pending work queue", err)
	}
	return nil
}

func workItemOverlapsPath(data []byte, target string) bool {
	node, err := skel.Parse(data)
	if err != nil || node == nil {
		return true
	}
	return workItemOverlapsNode(node, target, 0)
}

func workItemOverlapsNode(node *skel.Node, target string, depth int) bool {
	if depth > maxWorkItemDepth || node.IsAtom() || len(node.Children) == 0 {
		return true
	}
	if !node.Children[0].IsAtom() {
		for _, child := range node.Children {
			if workItemOverlapsNode(child, target, depth+1) {
				return true
			}
		}
		return false
	}
	op, ok := workAtom(node.Children[0])
	if !ok {
		return true
	}
	return workOpOverlapsPath(op, node.Children[1:], target)
}

func workOpOverlapsPath(op string, args []*skel.Node, target string) bool {
	switch op {
	case workFileCommit, workFileRemove, workDirRemove, workDirInstall, workSyncFlags, workRecordFileInfo:
		return len(args) < 1 || workArgOverlapsPath(args[0], target)
	case workFileMove:
		return len(args) < 2 || workArgOverlapsPath(args[0], target) || workArgOverlapsPath(args[1], target)
	case workFileInstall:
		if len(args) < 1 || workArgOverlapsPath(args[0], target) {
			return true
		}
		if len(args) == 4 {
			return workOptionalSourceOverlaps(args, 3, target)
		}
		return workOptionalSourceOverlaps(args, 5, target)
	case workPrejInstall:
		return len(args) < 1 || workArgOverlapsPath(args[0], target) || workOptionalSourceOverlaps(args, 1, target)
	default:
		// Global operations (e.g. postupgrade) and unknown opcodes conservatively
		// overlap every target so cleanup must run first.
		return true
	}
}

func workOptionalSourceOverlaps(args []*skel.Node, idx int, target string) bool {
	if len(args) <= idx {
		return false
	}
	src, ok := workAtom(args[idx])
	if !ok {
		return true
	}
	return src != "" && !isAdminTempWorkPath(src) && workRawPathOverlaps(src, target)
}

func workArgOverlapsPath(node *skel.Node, target string) bool {
	raw, ok := workAtom(node)
	if !ok {
		return true
	}
	return workRawPathOverlaps(raw, target)
}

func hasUnsafeWorkPath(raw string) bool {
	if raw == "" || strings.HasPrefix(raw, "/") || strings.ContainsRune(raw, '\\') || !filepath.IsLocal(filepath.FromSlash(raw)) {
		return true
	}
	rel := svnpath.RelpathCanonicalize(raw)
	if rel == "" || !filepath.IsLocal(filepath.FromSlash(rel)) {
		return true
	}
	for part := range strings.SplitSeq(rel, "/") {
		if part == ".." {
			return true
		}
	}
	return false
}

func workRawPathOverlaps(raw, target string) bool {
	if hasUnsafeWorkPath(raw) {
		return true
	}
	rel := svnpath.RelpathCanonicalize(raw)
	return svnpath.RelpathIsAncestor(target, rel) || svnpath.RelpathIsAncestor(rel, target)
}

func isAdminTempWorkPath(raw string) bool {
	if hasUnsafeWorkPath(raw) {
		return false
	}
	rel := svnpath.RelpathCanonicalize(raw)
	return rel == adminDirName || strings.HasPrefix(rel, adminDirName+"/")
}

func (database *Database) runDirectoryRemove(ctx context.Context, arguments []*skel.Node) error {
	if len(arguments) < 1 || len(arguments) > 2 {
		return errInvalidDirRemove
	}
	relpath, ok := workAtom(arguments[0])
	if !ok {
		return errInvalidDirRemove
	}
	var recursive bool
	if len(arguments) == 2 {
		var err error
		if recursive, err = workBool(arguments[1]); err != nil {
			return err
		}
	}
	name, absent, err := database.resolveWorkRemovePath(relpath)
	if err != nil || absent {
		return err
	}
	if !recursive {
		protected, checkErr := database.shouldPreserveDirectoryOnRemove(ctx, name)
		if checkErr != nil || protected {
			return checkErr
		}
	}
	return removeDirectory(name, recursive)
}

// shouldPreserveDirectoryOnRemove revalidates a non-recursive dir-remove at
// replay time using the normalized WC-relative path so equivalent spellings
// like "./readded" cannot bypass protection of:
//   - any directory owned by a nested/replacement WC (including ancestors),
//   - any normal or incomplete versioned directory (base or working layer), or
//   - any normal or incomplete working-layer node regardless of kind (e.g. a
//     locally re-added file obstructed by an empty directory).
//
// Incoming base-layer directory-to-file replacements (op_depth=0, kind='file')
// remain allowed so a subsequent file-install can place the incoming file.
func (database *Database) shouldPreserveDirectoryOnRemove(ctx context.Context, name string) (bool, error) {
	canonicalRel, err := database.localRelpath(name)
	if err != nil {
		return false, err
	}
	if inNested, nestedErr := database.hasNestedWCBoundary(canonicalRel); nestedErr != nil || inNested {
		return inNested, nestedErr
	}
	node, err := database.readNode(ctx, "NODES_CURRENT", canonicalRel)
	if errors.Is(err, svn.ErrWCPathNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if node.presence != string(PresenceNormal) && node.presence != string(PresenceIncomplete) {
		return false, nil
	}
	return node.kind == svn.NodeDir.String() || node.opDepth > 0, nil
}

func (database *Database) runRecordFileInfo(ctx context.Context, arguments []*skel.Node) error {
	if len(arguments) < 1 || len(arguments) > 2 {
		return errInvalidRecordFileInfo
	}
	relpath, ok := workAtom(arguments[0])
	if !ok {
		return errInvalidRecordFileInfo
	}
	if len(arguments) == 1 {
		return database.recordFileInfo(ctx, relpath)
	}
	rawStamp, stampOK := workAtom(arguments[1])
	if !stampOK {
		return errInvalidRecordFileInfo
	}
	microseconds, err := strconv.ParseInt(rawStamp, 10, 64)
	if err != nil {
		return fmt.Errorf("parse record-fileinfo timestamp: %w", err)
	}
	name, err := database.resolveWorkPath(relpath)
	if err != nil {
		return err
	}
	stamp := time.UnixMicro(microseconds)
	if err := os.Chtimes(name, stamp, stamp); err != nil {
		return fmt.Errorf("set working file timestamp: %w", err)
	}
	return database.recordFileInfo(ctx, relpath)
}

func (database *Database) workPath(arguments []*skel.Node, count, index int) (string, error) {
	if len(arguments) != count || index < 0 || index >= count {
		return "", errInvalidWorkItem
	}
	raw, ok := workAtom(arguments[index])
	if !ok {
		return "", errInvalidWorkItem
	}
	return database.resolveWorkPath(raw)
}

func (database *Database) resolveWorkPath(relpath string) (string, error) {
	clean := filepath.Clean(filepath.FromSlash(relpath))
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("work path %q escapes working copy", relpath)
	}
	resolved := filepath.Join(database.wcRoot, clean)
	current := database.wcRoot
	parent, err := filepath.Rel(database.wcRoot, filepath.Dir(resolved))
	if err != nil {
		return "", fmt.Errorf("resolve parent of work path %q: %w", relpath, err)
	}
	if parent != "." {
		for component := range strings.SplitSeq(parent, string(filepath.Separator)) {
			current = filepath.Join(current, component)
			info, err := os.Lstat(current)
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
				break
			}
			if err != nil {
				return "", fmt.Errorf("check parent of work path %q: %w", relpath, err)
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return "", fmt.Errorf("work path %q %w %s", relpath, errTraversesSymlink, current)
			}
		}
	}
	return resolved, nil
}

func workBool(node *skel.Node) (bool, error) {
	raw, ok := workAtom(node)
	if !ok {
		return false, errInvalidWorkItem
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return false, fmt.Errorf("parse work item boolean: %w", err)
	}
	return value != 0, nil
}

// resolveWorkRemovePath resolves relpath for file-remove and dir-remove work
// items. Like resolveWorkPath it rejects escapes and symlink traversal, but
// treats a missing or regular-file-blocked ancestor as an already-absent target
// (matching libsvn_wc/workqueue.c) so replay does not get stuck on ENOTDIR.
func (database *Database) resolveWorkRemovePath(relpath string) (string, bool, error) {
	clean := filepath.Clean(filepath.FromSlash(relpath))
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", false, fmt.Errorf("work path %q escapes working copy", relpath)
	}
	resolved := filepath.Join(database.wcRoot, clean)
	current := database.wcRoot
	parent, err := filepath.Rel(database.wcRoot, filepath.Dir(resolved))
	if err != nil {
		return "", false, fmt.Errorf("resolve parent of work path %q: %w", relpath, err)
	}
	if parent == "." {
		return resolved, false, nil
	}
	for component := range strings.SplitSeq(parent, string(filepath.Separator)) {
		current = filepath.Join(current, component)
		info, statErr := os.Lstat(current)
		if errors.Is(statErr, os.ErrNotExist) {
			return "", true, nil
		}
		if statErr != nil {
			return "", false, fmt.Errorf("check parent of work path %q: %w", relpath, statErr)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", false, fmt.Errorf("work path %q traverses symlink %s", relpath, current)
		}
		if !info.IsDir() {
			return "", true, nil
		}
	}
	return resolved, false, nil
}

func removeFile(name string) error {
	if err := os.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove working file: %w", err)
	}
	return nil
}

func removeDirectory(name string, recursive bool) error {
	if !recursive {
		stat, err := os.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("inspect working directory: %w", err)
		}
		if !stat.IsDir() {
			return nil
		}
	}
	remove := os.Remove
	if recursive {
		remove = os.RemoveAll
	}
	err := remove(name)
	// Leave nonempty working directories and local obstructions in place
	// (matching libsvn_wc/workqueue.c: run_dir_remove).
	if !recursive && (errors.Is(err, os.ErrExist) || errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.ENOTDIR)) {
		return nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove working directory: %w", err)
	}
	return nil
}

func movePath(source, destination string) error {
	if _, err := os.Lstat(source); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(destination), workingDirectoryMode); err != nil {
		return fmt.Errorf("create destination directory for %q: %w", destination, err)
	}
	if err := svnio.Rename(source, destination); err != nil {
		return fmt.Errorf("move working path: %w", err)
	}
	return nil
}

// Like libsvn_wc/workqueue.c, don't overwrite or cache edits made during commit.
func (database *Database) commitFile(ctx context.Context, relpath string) error {
	name, err := database.resolveWorkPath(relpath)
	if err != nil {
		return err
	}
	info, err := database.Info(ctx, name)
	if err != nil {
		return err
	}
	item := preparedFileCommit{pending: pendingFileCommit{relpath: relpath}, name: name, info: info}
	database.verifyCommittedFile(&item)
	if item.err != nil {
		return item.err
	}
	if item.needsInstall {
		return database.installFile(ctx, relpath, "", false, true)
	}
	if item.recordStat {
		return database.saveFileInfo(ctx, relpath, item.stat)
	}
	return nil
}

func (database *Database) installFile(ctx context.Context, relpath, sourceRelpath string, useCommitTimes, record bool) error {
	targetPath, err := database.resolveWorkPath(relpath)
	if err != nil {
		return err
	}
	info, err := database.Info(ctx, targetPath)
	if err != nil {
		return err
	}
	var source io.ReadCloser
	switch {
	case sourceRelpath != "":
		sourcePath, pathErr := database.resolveWorkPath(sourceRelpath)
		if pathErr != nil {
			return pathErr
		}
		source, err = os.Open(sourcePath) //nolint:gosec // sourcePath validated inside wcRoot by resolveWorkPath
		if err != nil {
			return fmt.Errorf("open installation source for %q: %w", relpath, err)
		}
	case info.Checksum != nil:
		source, err = database.OpenPristine(ctx, *info.Checksum)
		if err != nil {
			return err
		}
	default:
		source, err = database.OpenTextBase(ctx, info.Path)
		if err != nil {
			return err
		}
	}
	if err = os.MkdirAll(filepath.Dir(info.Path), workingDirectoryMode); err != nil {
		_ = source.Close()
		return fmt.Errorf("create parent directory for %q: %w", relpath, err)
	}
	temporary, err := os.CreateTemp(filepath.Join(database.wcRoot, adminDirName, adminTmpDirName), installTempPrefix)
	if err != nil {
		_ = source.Close()
		return fmt.Errorf("create temporary file for %q: %w", relpath, err)
	}
	special := len(info.WorkingProperties[props.Special]) != 0
	if err := prepareWorkingFile(info, relpath, source, temporary, special); err != nil {
		return err
	}
	if useCommitTimes && !info.ChangedDate.IsZero() && !special {
		_ = os.Chtimes(info.Path, info.ChangedDate, info.ChangedDate)
	}
	if err := syncFileFlagsForInfo(info); err != nil {
		return err
	}
	if record {
		return database.recordFileInfo(ctx, relpath)
	}
	return nil
}

func prepareWorkingFile(info *Info, relpath string, source io.ReadCloser, temporary *os.File, special bool) error {
	temporaryName := temporary.Name()
	defer func() { _ = os.Remove(temporaryName) }()
	var target string
	var symlink bool
	var err error
	if special {
		target, symlink, err = writeSpecialFile(source, temporary)
	} else {
		err = writeWorkingFileContents(info, source, temporary)
	}
	// EOL retranslation reads the working file we are about to replace.
	if closeErr := source.Close(); err == nil {
		err = closeErr
	}
	if closeErr := temporary.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("prepare working file %q: %w", relpath, err)
	}
	if symlink {
		if err := os.Remove(temporaryName); err != nil {
			return fmt.Errorf("remove temporary special file: %w", err)
		}
		if err := os.Symlink(target, temporaryName); err != nil {
			return fmt.Errorf("create special symlink: %w", err)
		}
	}
	if err := svnio.Rename(temporaryName, info.Path); err != nil {
		if symlink {
			return fmt.Errorf("install special symlink: %w", err)
		}
		return fmt.Errorf("install working file %q: %w", relpath, err)
	}
	return nil
}

// Unknown special types retain their repository bytes, streaming any oversized tail.
func writeSpecialFile(source io.Reader, temporary *os.File) (string, bool, error) {
	data, err := io.ReadAll(io.LimitReader(source, maxSpecialFileBytes+1))
	if err != nil {
		return "", false, err
	}
	if len(data) <= maxSpecialFileBytes {
		if target, decodeErr := props.DecodeSpecial(data); decodeErr == nil {
			return target, true, nil
		}
	}
	if _, err = temporary.Write(data); err == nil && len(data) > maxSpecialFileBytes {
		_, err = io.Copy(temporary, source)
	}
	return "", false, err
}

func (database *Database) syncFileFlags(ctx context.Context, relpath string) error {
	targetPath, err := database.resolveWorkPath(relpath)
	if err != nil {
		return err
	}
	info, err := database.Info(ctx, targetPath)
	if err != nil {
		return err
	}
	return syncFileFlagsForInfo(info)
}

func syncFileFlagsForInfo(info *Info) error {
	if len(info.WorkingProperties[props.Special]) != 0 {
		return nil
	}
	stat, err := os.Lstat(info.Path)
	if err != nil {
		return fmt.Errorf("check working file before syncing flags: %w", err)
	}
	if !stat.Mode().IsRegular() {
		return svn.ErrNodeUnexpectedKind
	}
	mode := targetWorkingFileMode(info)
	if err := os.Chmod(info.Path, mode); err != nil {
		return fmt.Errorf("sync working file flags: %w", err)
	}
	return nil
}

func (database *Database) recordFileInfo(ctx context.Context, relpath string) error {
	targetPath, err := database.resolveWorkPath(relpath)
	if err != nil {
		return err
	}
	stat, err := os.Lstat(targetPath)
	if err != nil {
		return fmt.Errorf("record working file info: %w", err)
	}
	return database.saveFileInfo(ctx, relpath, stat)
}

// Cache only verified clean text. Use the stat from before comparison so
// a concurrent edit cannot supply a newer timestamp for the old contents.
func (database *Database) repairTimestamps(ctx context.Context, target string) error {
	return database.WalkInfo(ctx, target, svn.DepthInfinity, func(info *Info) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if info.Kind != svn.NodeFile || info.Checksum == nil || info.Presence != PresenceNormal || info.Schedule == ScheduleDelete || len(info.WorkingProperties[props.Special]) != 0 {
			return nil
		}
		st, err := os.Lstat(info.Path)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("check working file timestamp: %w", err)
		}
		if !st.Mode().IsRegular() || st.Size() == info.TranslatedSize && st.ModTime().UnixMicro() == info.LastModified.UnixMicro() {
			return nil
		}
		return database.cachePristineTimestamp(ctx, info, st)
	})
}

func (database *Database) cachePristineTimestamp(ctx context.Context, info *Info, st os.FileInfo) error {
	if _, err := database.resolveWorkPath(info.RelativePath); err != nil {
		return err
	}
	clean, err := database.matchesPristine(ctx, info, false)
	if err != nil || !clean {
		return err
	}
	return database.saveFileInfo(ctx, info.RelativePath, st)
}

func (database *Database) saveFileInfo(ctx context.Context, relpath string, stat os.FileInfo) error {
	prepared, err := database.prepare(ctx, stmtSaveFileInfo) //nolint:sqlclosecheck // statement cached in Database.statements
	if err != nil {
		return err
	}
	_, err = prepared.ExecContext(ctx, stat.Size(), stat.ModTime().UnixMicro(), database.wcID, relpath, database.wcID, relpath)
	if err != nil {
		return fmt.Errorf("save file info for %q: %w", relpath, err)
	}
	modTime := stat.ModTime()
	database.mu.Lock()
	if modTime.After(database.newestFile) {
		database.newestFile = modTime
	}
	database.mu.Unlock()
	return nil
}

func (database *Database) installPropertyReject(ctx context.Context, relpath string) error {
	if _, err := database.resolveWorkPath(relpath); err != nil {
		return err
	}
	actual, err := database.readActual(ctx, relpath)
	if err != nil || actual == nil || actual.conflict == nil || actual.conflict.PropertyPath == "" {
		return err
	}
	rejectRel := actual.conflict.PropertyPath
	if filepath.IsAbs(rejectRel) {
		rel, relErr := filepath.Rel(database.wcRoot, rejectRel)
		if relErr != nil {
			return fmt.Errorf("resolve property reject path for %q: %w", relpath, relErr)
		}
		rejectRel = filepath.ToSlash(rel)
	} else {
		parent := filepath.Dir(filepath.FromSlash(relpath))
		if parent != "." {
			rejectRel = filepath.ToSlash(filepath.Join(parent, rejectRel))
		}
	}
	name, err := database.resolveWorkPath(rejectRel)
	if err != nil {
		return err
	}
	if err := os.WriteFile(name, []byte(propertyRejectHeader), workingFileMode); err != nil {
		return fmt.Errorf("write property reject file for %q: %w", relpath, err)
	}
	return nil
}

func propertyBytes(properties svn.Props) []byte {
	data, _ := skel.PropsToProplist(properties).MarshalBinary()
	return data
}
