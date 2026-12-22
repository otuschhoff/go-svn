package wc

import (
	"bufio"
	"cmp"
	"context"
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
	workingDirectoryMode os.FileMode = 0o755
	workingFileMode      os.FileMode = 0o644

	// maxSpecialFileBytes caps in-memory decoding of svn:special symlink payloads;
	// larger unknown-special payloads are streamed directly to disk.
	maxSpecialFileBytes = 64 << 10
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

// Enqueue stores a work item for replay and returns its queue ID.
func (database *Database) Enqueue(ctx context.Context, item *skel.Node) (int64, error) {
	if !database.writable {
		return 0, svn.NewError(svn.ErrWCNotLocked, "database is read-only")
	}
	data, err := item.MarshalBinary()
	if err != nil {
		return 0, fmt.Errorf("encode work item: %w", err)
	}
	result, err := database.sql.ExecContext(ctx, `INSERT INTO WORK_QUEUE (work) VALUES (?)`, data)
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

func (database *Database) runWorkQueue(ctx context.Context) error {
	if !database.writable {
		return svn.NewError(svn.ErrWCNotLocked, "database is read-only")
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var id int64
		var data []byte
		err := database.sql.QueryRowContext(ctx, `SELECT id, work FROM WORK_QUEUE ORDER BY id LIMIT 1`).Scan(&id, &data)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read next work item: %w", err)
		}
		item, err := skel.Parse(data)
		if err == nil {
			err = database.runWorkItem(ctx, item)
		}
		if err != nil {
			// Keep the work queue code primary even when the cause is an *svn.Error.
			return fmt.Errorf("%w: work item %d: %w", svn.NewError(svn.ErrWCBadAdmLog, ""), id, err)
		}
		if _, err := database.sql.ExecContext(ctx, `DELETE FROM WORK_QUEUE WHERE id = ?`, id); err != nil {
			return fmt.Errorf("delete completed work item %d: %w", id, err)
		}
	}
}

var (
	errInvalidWorkItem          = errors.New("invalid work item")
	errInvalidWorkItemOperation = errors.New("invalid work item operation")
	errInvalidFileCommit        = errors.New("invalid file-commit")
	errInvalidFileInstall       = errors.New("invalid file-install")
	errInvalidDirRemove         = errors.New("invalid dir-remove")
	errInvalidFileMove          = errors.New("invalid file-move")
	errInvalidRecordFileInfo    = errors.New("invalid record-fileinfo")
)

func (database *Database) runWorkItem(ctx context.Context, item *skel.Node) error {
	if !item.IsList() || len(item.Children) == 0 {
		return errInvalidWorkItem
	}
	if item.Children[0].IsList() {
		for _, child := range item.Children {
			if err := database.runWorkItem(ctx, child); err != nil {
				return err
			}
		}
		return nil
	}
	if !item.Children[0].IsAtom() {
		return errInvalidWorkItemOperation
	}
	return database.runWorkOperation(ctx, string(item.Children[0].Atom), item.Children[1:])
}

func (database *Database) runWorkOperation(ctx context.Context, operation string, arguments []*skel.Node) error {
	switch operation {
	case workFileCommit:
		if len(arguments) != 1 {
			return errInvalidFileCommit
		}
		return database.commitFile(ctx, string(arguments[0].Atom))
	case workFileInstall:
		return database.runFileInstall(ctx, arguments)
	case workFileRemove:
		return removeFile(database.workPath(arguments, 1, 0))
	case workDirRemove:
		return database.runDirectoryRemove(arguments)
	case workFileMove:
		if len(arguments) != 2 {
			return errInvalidFileMove
		}
		return movePath(database.workPath(arguments, 2, 0), database.workPath(arguments, 2, 1))
	case workDirInstall:
		if err := os.MkdirAll(database.workPath(arguments, 1, 0), workingDirectoryMode); err != nil {
			return fmt.Errorf("install working directory: %w", err)
		}
		return nil
	case workSyncFlags:
		return database.syncFileFlags(ctx, string(arguments[0].Atom))
	case workPrejInstall:
		return database.installPropertyReject(ctx, string(arguments[0].Atom))
	case workRecordFileInfo:
		return database.runRecordFileInfo(ctx, arguments)
	case workPostUpgrade:
		for _, name := range []string{"format", "entries"} {
			if err := os.WriteFile(filepath.Join(database.wcRoot, ".svn", name), []byte("12\n"), workingFileMode); err != nil {
				return fmt.Errorf("write post-upgrade .svn/%s: %w", name, err)
			}
		}
		return nil
	default:
		return fmt.Errorf("unrecognized operation %q", operation)
	}
}

func (database *Database) runFileInstall(ctx context.Context, arguments []*skel.Node) error {
	if len(arguments) < 3 || len(arguments) > 4 {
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
		source = string(arguments[3].Atom)
	}
	return database.installFile(ctx, string(arguments[0].Atom), source, useCommitTimes, record)
}

func (database *Database) runDirectoryRemove(arguments []*skel.Node) error {
	if len(arguments) < 1 || len(arguments) > 2 {
		return errInvalidDirRemove
	}
	var recursive bool
	if len(arguments) == 2 {
		var err error
		if recursive, err = workBool(arguments[1]); err != nil {
			return err
		}
	}
	name, err := database.resolveWorkPath(string(arguments[0].Atom))
	if err != nil {
		return err
	}
	return removeDirectory(name, recursive)
}

func (database *Database) runRecordFileInfo(ctx context.Context, arguments []*skel.Node) error {
	if len(arguments) < 1 || len(arguments) > 2 {
		return errInvalidRecordFileInfo
	}
	if len(arguments) == 2 {
		microseconds, err := strconv.ParseInt(string(arguments[1].Atom), 10, 64)
		if err != nil {
			return fmt.Errorf("parse record-fileinfo timestamp: %w", err)
		}
		name, err := database.resolveWorkPath(string(arguments[0].Atom))
		if err != nil {
			return err
		}
		stamp := time.UnixMicro(microseconds)
		if err := os.Chtimes(name, stamp, stamp); err != nil {
			return fmt.Errorf("set working file timestamp: %w", err)
		}
	}
	return database.recordFileInfo(ctx, string(arguments[0].Atom))
}

func (database *Database) workPath(arguments []*skel.Node, count, index int) string {
	if len(arguments) != count || !arguments[index].IsAtom() {
		return filepath.Join(database.wcRoot, ".invalid-work-item")
	}
	resolved, err := database.resolveWorkPath(string(arguments[index].Atom))
	if err != nil {
		return filepath.Join(database.wcRoot, ".invalid-work-item")
	}
	return resolved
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
		for _, component := range strings.Split(parent, string(filepath.Separator)) {
			current = filepath.Join(current, component)
			info, err := os.Lstat(current)
			if errors.Is(err, os.ErrNotExist) {
				break
			}
			if err != nil {
				return "", fmt.Errorf("check parent of work path %q: %w", relpath, err)
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return "", fmt.Errorf("work path %q traverses symlink %s", relpath, current)
			}
		}
	}
	return resolved, nil
}

func workBool(node *skel.Node) (bool, error) {
	value, err := strconv.ParseInt(string(node.Atom), 10, 64)
	if err != nil {
		return false, fmt.Errorf("parse work item boolean: %w", err)
	}
	return value != 0, nil
}

func removeFile(name string) error {
	if err := os.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove working file: %w", err)
	}
	return nil
}

func removeDirectory(name string, recursive bool) error {
	remove := os.Remove
	if recursive {
		remove = os.RemoveAll
	}
	err := remove(name)
	// Leave nonempty working directories and local obstructions in place.
	if !recursive && (errors.Is(err, os.ErrExist) || errors.Is(err, syscall.ENOTDIR)) {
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
	stat, err := os.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check working file after commit: %w", err)
	}
	if !stat.Mode().IsRegular() {
		return nil
	}
	file, err := os.OpenInRoot(database.wcRoot, filepath.FromSlash(info.RelativePath))
	if err != nil {
		return fmt.Errorf("open working file after commit: %w", err)
	}
	contents, err := canonicalWorking(info, file)
	if closeErr := file.Close(); err == nil && closeErr != nil {
		return fmt.Errorf("close working file after commit: %w", closeErr)
	}
	if err != nil {
		return err
	}
	if info.Checksum == nil || !info.Checksum.Equal(svn.Sum(svn.ChecksumSHA1, contents)) {
		return nil
	}
	if len(info.WorkingProperties[props.Keywords]) != 0 || len(info.WorkingProperties[props.EOLStyle]) != 0 {
		return database.installFile(ctx, relpath, "", false, true)
	}
	if err := database.syncFileFlags(ctx, relpath); err != nil {
		return err
	}
	return database.recordFileInfo(ctx, relpath)
}

func (database *Database) installFile(ctx context.Context, relpath, sourceRelpath string, useCommitTimes, record bool) error {
	info, err := database.Info(ctx, filepath.Join(database.wcRoot, filepath.FromSlash(relpath)))
	if err != nil {
		return err
	}
	var source io.ReadCloser
	if sourceRelpath != "" {
		source, err = os.Open(filepath.Join(database.wcRoot, filepath.FromSlash(sourceRelpath)))
		if err != nil {
			return fmt.Errorf("open installation source for %q: %w", relpath, err)
		}
	} else {
		source, err = database.OpenTextBase(ctx, info.Path)
		if err != nil {
			return err
		}
	}
	if err = os.MkdirAll(filepath.Dir(info.Path), workingDirectoryMode); err != nil {
		_ = source.Close()
		return fmt.Errorf("create parent directory for %q: %w", relpath, err)
	}
	temporary, err := os.CreateTemp(filepath.Join(database.wcRoot, ".svn", "tmp"), "install-")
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
	if err := database.syncFileFlags(ctx, relpath); err != nil {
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
		keywords := props.ParseKeywords(string(info.WorkingProperties[props.Keywords]), props.KeywordContext{
			Author: info.ChangedAuthor, Basename: filepath.Base(info.Path), Date: info.ChangedDate,
			Path: info.RepositoryPath, Revision: info.ChangedRevision, RootURL: info.RepositoryRoot, URL: info.URL,
		})
		bw := bufio.NewWriter(temporary)
		err = props.Translate(bufio.NewReader(source), bw, string(info.WorkingProperties[props.EOLStyle]), keywords, true, true)
		if flushErr := bw.Flush(); err == nil {
			err = flushErr
		}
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
	info, err := database.Info(ctx, filepath.Join(database.wcRoot, filepath.FromSlash(relpath)))
	if err != nil {
		return err
	}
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
	mode := workingFileMode
	if _, ok := info.WorkingProperties[props.Executable]; ok {
		mode = 0o755
	}
	if info.Schedule == ScheduleNormal && len(info.BaseProperties[props.NeedsLock]) != 0 && len(info.WorkingProperties[props.NeedsLock]) != 0 && info.Lock == nil {
		mode &^= 0o222
	}
	if err := os.Chmod(info.Path, mode); err != nil {
		return fmt.Errorf("sync working file flags: %w", err)
	}
	return nil
}

func (database *Database) recordFileInfo(ctx context.Context, relpath string) error {
	stat, err := os.Lstat(filepath.Join(database.wcRoot, filepath.FromSlash(relpath)))
	if err != nil {
		return fmt.Errorf("record working file info: %w", err)
	}
	return database.saveFileInfo(ctx, relpath, stat)
}

// Cache only verified clean text. Use the stat from before comparison so
// a concurrent edit cannot supply a newer timestamp for the old contents.
func (database *Database) repairTimestamps(ctx context.Context, target string) error {
	return database.WalkInfo(ctx, target, svn.DepthInfinity, func(info *Info) error {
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
	_, err := database.sql.ExecContext(ctx, `UPDATE NODES SET translated_size = ?, last_mod_time = ? WHERE wc_id = ? AND local_relpath = ? AND op_depth = (SELECT MAX(op_depth) FROM NODES WHERE wc_id = ? AND local_relpath = ?)`, stat.Size(), stat.ModTime().UnixMicro(), database.wcID, relpath, database.wcID, relpath)
	if err != nil {
		return fmt.Errorf("save file info for %q: %w", relpath, err)
	}
	return nil
}

func (database *Database) installPropertyReject(ctx context.Context, relpath string) error {
	actual, err := database.readActual(ctx, relpath)
	if err != nil || actual == nil || actual.conflict == nil || actual.conflict.PropertyPath == "" {
		return err
	}
	name := actual.conflict.PropertyPath
	if !filepath.IsAbs(name) {
		name = filepath.Join(filepath.Dir(filepath.Join(database.wcRoot, filepath.FromSlash(relpath))), name)
	}
	if err := os.WriteFile(name, []byte("Property conflicts remain unresolved.\n"), workingFileMode); err != nil {
		return fmt.Errorf("write property reject file for %q: %w", relpath, err)
	}
	return nil
}

// CleanupOptions selects the cleanup target, removal policy and notifications.
type CleanupOptions struct {
	RemoveUnversioned bool
	RemoveIgnored     bool
	VacuumPristines   bool
	IncludeExternals  bool
	Target            string
	Notify            func(path string, external bool)
}

// Cleanup recovers interrupted operations and removes unreferenced pristines.
func (database *Database) Cleanup(ctx context.Context) error {
	return database.CleanupWithOptions(ctx, CleanupOptions{VacuumPristines: true})
}

func (database *Database) cleanupTarget(ctx context.Context, target string) (string, error) {
	if !database.writable {
		return "", svn.NewError(svn.ErrWCNotLocked, "database is read-only")
	}
	if target == "" {
		target = database.wcRoot
	}
	info, err := database.Info(ctx, target)
	if errors.Is(err, svn.ErrWCPathNotFound) || err == nil && info.Kind != svn.NodeDir {
		return "", svn.NewError(svn.ErrWCNotWorkingCopy, fmt.Sprintf("'%s' is not a working copy directory", target))
	}
	return target, err
}

// CleanupWithOptions recovers the working copy or removes selected paths under a write lock.
func (database *Database) CleanupWithOptions(ctx context.Context, options CleanupOptions) (result error) {
	target, err := database.cleanupTarget(ctx, options.Target)
	if err != nil {
		return err
	}
	removing := options.RemoveUnversioned || options.RemoveIgnored
	if removing {
		lock, err := database.AcquireLock(ctx, target, -1)
		if err != nil {
			return err
		}
		defer func() {
			if err := lock.Release(context.WithoutCancel(ctx)); err != nil {
				result = errors.Join(result, err)
			}
		}()
	} else if err := database.recoverWorkingCopy(ctx, target); err != nil {
		return err
	}
	if removing || options.IncludeExternals {
		if err := database.cleanupPaths(ctx, target, options); err != nil {
			return err
		}
	}
	if options.VacuumPristines {
		return database.vacuumPristines(ctx)
	}
	return nil
}

func (database *Database) recoverWorkingCopy(ctx context.Context, target string) error {
	if err := os.MkdirAll(filepath.Join(database.wcRoot, ".svn", "tmp"), workingDirectoryMode); err != nil {
		return fmt.Errorf("create admin tmp dir: %w", err)
	}
	if err := database.RunWorkQueue(ctx); err != nil {
		return err
	}
	if err := database.repairTimestamps(ctx, target); err != nil {
		return err
	}
	if _, err := database.sql.ExecContext(ctx, `DELETE FROM WC_LOCK WHERE wc_id = ?`, database.wcID); err != nil {
		return fmt.Errorf("clear working copy locks: %w", err)
	}
	return nil
}

func (database *Database) cleanupPaths(ctx context.Context, target string, options CleanupOptions) error {
	var removals, externals []string
	statusOptions := StatusOptions{Depth: svn.DepthInfinity, NoIgnore: true}
	if database.callbacks != nil {
		statusOptions.Config = database.callbacks.Config
	}
	err := database.Status(ctx, target, statusOptions, func(status *Status) error {
		switch {
		case status.NodeStatus == StatusUnversioned && options.RemoveUnversioned,
			status.NodeStatus == StatusIgnored && options.RemoveIgnored:
			removals = append(removals, status.Path)
		case status.NodeStatus == StatusExternal && options.IncludeExternals:
			externals = append(externals, status.Path)
		}
		return nil
	})
	if err != nil {
		return err
	}
	slices.SortFunc(removals, func(left, right string) int { return cmp.Compare(len(right), len(left)) })
	for _, name := range removals {
		if err := os.RemoveAll(name); err != nil {
			return fmt.Errorf("remove unversioned or ignored path: %w", err)
		}
		if options.Notify != nil {
			options.Notify(name, false)
		}
	}
	return database.cleanupExternals(ctx, externals, options)
}

func (database *Database) cleanupExternals(ctx context.Context, externals []string, options CleanupOptions) error {
	for _, name := range externals {
		external, err := Open(ctx, name, Options{Writable: true, Callbacks: database.callbacks})
		if err != nil {
			return err
		}
		if options.Notify != nil {
			options.Notify(name, true)
		}
		options.Target = name
		err = external.CleanupWithOptions(ctx, options)
		if closeErr := external.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (database *Database) vacuumPristines(ctx context.Context) error {
	rows, err := database.sql.QueryContext(ctx, `SELECT checksum FROM PRISTINE WHERE refcount <= 0`)
	if err != nil {
		return fmt.Errorf("query unreferenced pristines: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var checksums []string
	for rows.Next() {
		var checksum string
		if err := rows.Scan(&checksum); err != nil {
			return fmt.Errorf("scan unreferenced pristine checksum: %w", err)
		}
		checksums = append(checksums, checksum)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate unreferenced pristines: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close unreferenced pristine rows: %w", err)
	}
	for _, serialized := range checksums {
		checksum, err := svn.ParseChecksum(serialized)
		if err == nil {
			hexValue := checksum.Hex()
			_ = os.Remove(filepath.Join(database.wcRoot, ".svn", "pristine", hexValue[:2], hexValue+".svn-base"))
		}
		_, _ = database.sql.ExecContext(ctx, `DELETE FROM PRISTINE WHERE checksum = ? AND refcount <= 0`, serialized)
	}
	return nil
}

func propertyBytes(properties svn.Props) []byte {
	data, _ := skel.PropsToProplist(properties).MarshalBinary()
	return data
}
