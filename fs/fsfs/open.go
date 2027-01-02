package fsfs

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/svnio"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	// Repository-level format versions supported by Apache Subversion (repos.h).
	repoFormatV3 = 3
	repoFormatV5 = 5
	// FSFS format thresholds (libsvn_fs_fs/fs.h).
	fsfsFormatCurrentSimple       = 3
	fsfsFormatMinUnpackedRequired = 4
	fsTypeFSFS                    = "fsfs"
)

// FS is a handle to an FSFS repository and its read and representation caches.
type FS struct {
	path             string
	format           Format
	config           Config
	minUnpackedRev   atomic.Int64
	cacheMu          sync.Mutex
	cache            *sql.DB
	cacheInfo        os.FileInfo
	cacheLookup      *sql.Stmt
	cacheInsert      *sql.Stmt
	cacheCleanup     runtime.Cleanup
	keepRepCacheOpen bool
	uuidMu           sync.RWMutex
	uuid             string
	instanceID       string
	repCacheDriver   string
	revFiles         *revFileCache
	revFileCleanup   runtime.Cleanup
	*Cache
	cachePrefix string
}

// OpenOptions configures OpenWithOptions.
type OpenOptions struct {
	// Cache is an optional shared FSFS read cache. When nil, a fresh default
	// cache is allocated for the opened *FS.
	Cache *Cache

	// RepCacheDriver selects the database/sql driver name used to open
	// db/rep-cache.db. Empty defaults to "sqlite".
	//
	// Open (and so every caller that opens a repository without options)
	// uses the driver registered under "sqlite". By default, fs/fsfs
	// registers modernc.org/sqlite under that name. With -tags gosvn_no_modernc,
	// register a driver with sql.Register("sqlite", d) or pass a name here.
	//
	// BeginTxn and Commit return svn.ErrSQLiteError before writing when
	// representation sharing is enabled and the driver is not registered.
	// Reads still work.
	//
	// Driver contract: the driver must accept a file: URI DSN without
	// driver-specific query parameters, support standard SQLite PRAGMAs
	// (busy_timeout, case_sensitive_like, synchronous, recursive_triggers,
	// foreign_keys, locking_mode, journal_mode, temp_store, user_version),
	// multi-statement ExecContext calls without arguments, WITHOUT ROWID
	// tables (format 8), and SetMaxOpenConns(1).
	//
	// Security note: default builds using the built-in "sqlite" driver enforce
	// os.OpenRoot confinement at the SQLite VFS open/delete/access boundary.
	// Because database/sql's driver.Driver interface accepts only a DSN string,
	// custom RepCacheDriver implementations and -tags gosvn_no_modernc builds
	// receive pre/post os.OpenRoot.Lstat + os.SameFile validation around Connect
	// and before BeginTx while delegating actual VFS file opens to the caller's driver.
	RepCacheDriver string

	// KeepRepCacheOpen retains the open db/rep-cache.db SQLite handle and its
	// prepared statements across transactions until Close is called. Callers
	// that manage deterministic FS.Close lifecycles (such as long-lived server
	// pools) avoid per-commit SQLite open, PRAGMA, and statement-prepare work.
	KeepRepCacheOpen bool
}

func init() {
	fsapi.RegisterOpener(func(ctx context.Context, path string) (fsapi.FS, error) {
		f, err := Open(ctx, path)
		if err != nil || f == nil {
			return nil, err
		}
		return f, nil
	})
}

// Open opens an FSFS repository with a private read cache and the default SQLite driver.
func Open(ctx context.Context, path string) (*FS, error) {
	return OpenWithOptions(ctx, path, OpenOptions{})
}

// OpenWithCache opens an FSFS repository sharing cache across handles.
// If cache is nil, a fresh default cache is allocated for this FS.
func OpenWithCache(ctx context.Context, path string, cache *Cache) (*FS, error) {
	return OpenWithOptions(ctx, path, OpenOptions{Cache: cache})
}

type fileStamp struct {
	info    os.FileInfo
	exists  bool
	modTime int64
	size    int64
}

func (a fileStamp) matches(b fileStamp) bool {
	if a.exists != b.exists {
		return false
	}
	if !a.exists {
		return true
	}
	return a.modTime == b.modTime && a.size == b.size && os.SameFile(a.info, b.info)
}

type repoMetaStamps struct {
	repoFormat fileStamp
	fsType     fileStamp
	dbFormat   fileStamp
	fsfsConf   fileStamp
	uuid       fileStamp
}

func (a repoMetaStamps) matches(b repoMetaStamps) bool {
	return a.repoFormat.matches(b.repoFormat) &&
		a.fsType.matches(b.fsType) &&
		a.dbFormat.matches(b.dbFormat) &&
		a.fsfsConf.matches(b.fsfsConf) &&
		a.uuid.matches(b.uuid)
}

type cachedRepoMeta struct {
	stamps      repoMetaStamps
	format      Format
	config      Config
	uuid        string
	instanceID  string
	cachePrefix string
}

func statFileStamp(root *os.Root, rel string) (fileStamp, error) {
	info, err := root.Stat(rel)
	if errors.Is(err, os.ErrNotExist) {
		return fileStamp{}, nil
	}
	if err != nil {
		return fileStamp{}, fmt.Errorf("stat %s: %w", rel, err)
	}
	if !info.Mode().IsRegular() {
		return fileStamp{}, fmt.Errorf("stat %s: not a regular file", rel)
	}
	return fileStamp{info: info, exists: true, modTime: info.ModTime().UnixNano(), size: info.Size()}, nil
}

func readRepoMetaStamps(absolute string) (repoMetaStamps, bool) {
	repoRoot, err := os.OpenRoot(absolute)
	if err != nil {
		return repoMetaStamps{}, false
	}
	defer func() { _ = repoRoot.Close() }()
	var s repoMetaStamps
	if s.repoFormat, err = statFileStamp(repoRoot, "format"); err != nil || !s.repoFormat.exists {
		return repoMetaStamps{}, false
	}
	// Open <repo>/db as its own root so administrator-provisioned <repo>/db
	// symlinks cache cleanly in Cache.repos while confining entries beneath db/.
	dbRoot, err := os.OpenRoot(filepath.Join(absolute, "db"))
	if err != nil {
		return repoMetaStamps{}, false
	}
	defer func() { _ = dbRoot.Close() }()
	if aliasesDBLockFile(dbRoot, s.repoFormat.info) {
		return repoMetaStamps{}, false
	}
	if s.fsType, err = statFileStamp(dbRoot, "fs-type"); err != nil || !s.fsType.exists || aliasesDBLockFile(dbRoot, s.fsType.info) {
		return repoMetaStamps{}, false
	}
	if s.dbFormat, err = statFileStamp(dbRoot, "format"); err != nil || aliasesDBLockFile(dbRoot, s.dbFormat.info) {
		return repoMetaStamps{}, false
	}
	if s.fsfsConf, err = statFileStamp(dbRoot, "fsfs.conf"); err != nil || aliasesDBLockFile(dbRoot, s.fsfsConf.info) {
		return repoMetaStamps{}, false
	}
	if s.uuid, err = statFileStamp(dbRoot, "uuid"); err != nil || !s.uuid.exists || aliasesDBLockFile(dbRoot, s.uuid.info) {
		return repoMetaStamps{}, false
	}
	return s, true
}

//nolint:gochecknoglobals // test hook injecting a deterministic metadata mutation during loadRepoMeta
var repoMetaAfterReadHook func()

func loadRepoMeta(ctx context.Context, absolute string, cache *Cache) (cachedRepoMeta, error) {
	if cache == nil {
		return readRepoMetaFromDisk(ctx, absolute, repoMetaStamps{})
	}
	stamps, haveStamps := readRepoMetaStamps(absolute)
	if !haveStamps {
		return readRepoMetaFromDisk(ctx, absolute, repoMetaStamps{})
	}
	if meta, ok := cache.repos.get(absolute); ok {
		if meta.stamps.matches(stamps) {
			return meta, nil
		}
		cache.repos.remove(absolute)
	}
	return cache.repos.getOrLoad(ctx, absolute, func(loadCtx context.Context) (cachedRepoMeta, int, error) {
		before, beforeOK := readRepoMetaStamps(absolute)
		meta, err := readRepoMetaFromDisk(loadCtx, absolute, before)
		if err != nil {
			return cachedRepoMeta{}, 0, err
		}
		if hook := repoMetaAfterReadHook; hook != nil {
			hook()
		}
		after, afterOK := readRepoMetaStamps(absolute)
		if !beforeOK || !afterOK || !before.matches(after) {
			// Concurrent metadata update raced with readRepoMetaFromDisk; return
			// the loaded metadata without caching a potentially torn stamp pair.
			return meta, 0, nil
		}
		return meta, cachedEntryBaseCost + len(absolute) + len(meta.cachePrefix), nil
	})
}

func readRepoMetaFromDisk(ctx context.Context, absolute string, stamps repoMetaStamps) (cachedRepoMeta, error) {
	done, ctxErr := ctx.Done(), ctx.Err
	format, err := readFSFSFormatWithCtx(done, ctxErr, absolute)
	if err != nil {
		return cachedRepoMeta{}, err
	}
	dbDir := filepath.Join(absolute, "db")
	configuration, err := readConfigInDBWithCtx(done, ctxErr, dbDir, filepath.Join(dbDir, "fsfs.conf"), format.Number)
	if err != nil {
		return cachedRepoMeta{}, err
	}
	uuidData, uuidLines, err := readUUIDLinesWithCtx(done, ctxErr, absolute)
	if err != nil {
		return cachedRepoMeta{}, err
	}
	meta := cachedRepoMeta{
		stamps:      stamps,
		format:      format,
		config:      configuration,
		uuid:        uuidLines[0],
		cachePrefix: absolute + "\x00" + string(uuidData),
	}
	if format.Number >= minLogAddressingFormat && len(uuidLines) > 1 {
		meta.instanceID = uuidLines[1]
	}
	return meta, nil
}

// maxSmallMetadataBytes caps small FSFS metadata files (format, db/fs-type,
// db/format, db/uuid, db/current, db/min-unpacked-rev) so corrupt files cannot
// trigger unbounded allocations during Open or YoungestRevision.
const maxSmallMetadataBytes int64 = 64 << 10

func validVisibleASCIIToken[S ~string | ~[]byte](value S) bool {
	if len(value) == 0 {
		return false
	}
	for i := range len(value) {
		if b := value[i]; b <= asciiSpace || b >= asciiDEL {
			return false
		}
	}
	return true
}

// OpenWithOptions opens an FSFS repository with explicit cache and rep-cache
// driver settings.
func OpenWithOptions(ctx context.Context, path string, opts OpenOptions) (*FS, error) {
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.IndexByte(path, 0) >= 0 {
		return nil, svn.NewError(svn.ErrFSPathSyntax, "invalid repository path")
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve repository path %q: %w", path, err)
	}
	meta, err := loadRepoMeta(ctx, absolute, opts.Cache)
	if err != nil {
		return nil, err
	}
	minimum, err := readMinUnpackedRevWithCtx(ctx.Done(), ctx.Err, absolute, meta.format)
	if err != nil {
		return nil, err
	}
	cache := opts.Cache
	if cache == nil {
		cache = NewCache(DefaultCacheConfig())
	}
	filesystem := &FS{
		Cache:            cache,
		path:             absolute,
		format:           meta.format,
		config:           meta.config,
		uuid:             meta.uuid,
		instanceID:       meta.instanceID,
		cachePrefix:      meta.cachePrefix,
		repCacheDriver:   opts.RepCacheDriver,
		keepRepCacheOpen: opts.KeepRepCacheOpen,
	}
	filesystem.minUnpackedRev.Store(minimum)
	return filesystem, nil
}

// readVersionNumber parses an Apache Subversion version file
// (libsvn_subr/io.c:svn_io_read_version_file): the first CR- or LF-delimited
// line must consist solely of unsigned ASCII digits; malformed version files
// return svn.ErrBadVersionFileFormat (E125006).
func readVersionNumberWithCtx(done <-chan struct{}, ctxErr func() error, dbDir, path string) (int64, error) {
	data, err := readRegularFileBoundedInDB(done, ctxErr, dbDir, path, maxSmallMetadataBytes)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return 0, err
		}
		if errors.Is(err, errNotRegularMetadataFile) {
			return 0, svn.NewError(svn.ErrBadVersionFileFormat, fmt.Sprintf("version file '%s' is not a regular file", path))
		}
		if errors.Is(err, svnio.ErrFileTooLarge) {
			return 0, svn.Wrap(svn.ErrBadVersionFileFormat, fmt.Sprintf("version file '%s' exceeds maximum size", path), err)
		}
		return 0, err
	}
	if len(data) == 0 {
		return 0, svn.Wrap(svn.ErrBadVersionFileFormat, fmt.Sprintf("empty version file '%s'", path), errEmptyFile)
	}
	firstLine := data
	if idx := bytes.IndexAny(data, "\r\n"); idx >= 0 {
		firstLine = data[:idx]
	}
	n, ok := parseNonNegInt64(firstLine)
	if !ok {
		numErr := &strconv.NumError{Func: "ParseInt", Num: string(firstLine), Err: strconv.ErrSyntax}
		return 0, svn.Wrap(svn.ErrBadVersionFileFormat, fmt.Sprintf("First line of '%s' contains non-digit", path), numErr)
	}
	return n, nil
}

func verifyFSTypeFileWithCtx(done <-chan struct{}, ctxErr func() error, absolute string) error {
	dbDir := filepath.Join(absolute, "db")
	fsType, err := readRegularFileBoundedInDB(done, ctxErr, dbDir, filepath.Join(dbDir, "fs-type"), maxSmallMetadataBytes)
	switch {
	case err == nil:
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	case errors.Is(err, os.ErrPermission):
		return fmt.Errorf("read fs-type: %w", err)
	case errors.Is(err, errNotRegularMetadataFile):
		return svn.NewError(svn.ErrFSCorrupt, "fs-type is not a regular file")
	case errors.Is(err, svnio.ErrFileTooLarge):
		return svn.NewError(svn.ErrFSCorrupt, "fs-type exceeds maximum size")
	default:
		return svn.Wrap(svn.ErrFSNotFound, "read fs-type: "+err.Error(), err)
	}
	if bytes.IndexByte(fsType, 0) >= 0 {
		return svn.NewError(svn.ErrFSCorrupt, "fs-type contains NUL byte")
	}
	if strings.TrimSpace(string(fsType)) != fsTypeFSFS {
		return formatError("filesystem type is not fsfs")
	}
	return nil
}

func readFSFSFormatWithCtx(done <-chan struct{}, ctxErr func() error, absolute string) (Format, error) {
	dbDir := filepath.Join(absolute, "db")
	repositoryFormat, err := readVersionNumberWithCtx(done, ctxErr, dbDir, filepath.Join(absolute, "format"))
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, svn.ErrBadVersionFileFormat) {
			return Format{}, err
		}
		if errors.Is(err, os.ErrPermission) {
			return Format{}, fmt.Errorf("repository format: %w", err)
		}
		return Format{}, svn.Wrap(svn.ErrFSNotFound, "repository format: "+err.Error(), err)
	}
	if repositoryFormat != repoFormatV5 && repositoryFormat != repoFormatV3 {
		return Format{}, formatError("unsupported repository format %d", repositoryFormat)
	}
	if err = verifyFSTypeFileWithCtx(done, ctxErr, absolute); err != nil {
		return Format{}, err
	}
	data, err := readRegularFileBoundedInDB(done, ctxErr, dbDir, filepath.Join(dbDir, "format"), maxSmallMetadataBytes)
	if errors.Is(err, os.ErrNotExist) {
		data, err = []byte("1\n"), nil
	}
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return Format{}, err
		}
		if errors.Is(err, errNotRegularMetadataFile) {
			return Format{}, svn.NewError(svn.ErrFSCorrupt, "db/format is not a regular file")
		}
		if errors.Is(err, svnio.ErrFileTooLarge) {
			return Format{}, svn.NewError(svn.ErrFSCorrupt, "db/format exceeds maximum size")
		}
		return Format{}, fmt.Errorf("read FSFS format: %w", err)
	}
	return parseFormat(data)
}

func readMinUnpackedRev(absolute string, format Format) (int64, error) {
	return readMinUnpackedRevWithCtx(nil, nil, absolute, format)
}

func readMinUnpackedRevWithCtx(done <-chan struct{}, ctxErr func() error, absolute string, format Format) (int64, error) {
	if format.Layout != LayoutSharded {
		return 0, nil
	}
	if format.ShardSize <= 0 {
		return 0, svn.NewError(svn.ErrFSCorrupt, "invalid min-unpacked-rev")
	}
	dbDir := filepath.Join(absolute, "db")
	minimum, err := readNumberInDBWithCtx(done, ctxErr, dbDir, filepath.Join(dbDir, "min-unpacked-rev"))
	if errors.Is(err, os.ErrNotExist) && format.Number < fsfsFormatMinUnpackedRequired {
		return 0, nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return 0, err
	}
	if err != nil || minimum < 0 || minimum%format.ShardSize != 0 {
		return 0, svn.NewError(svn.ErrFSCorrupt, "invalid min-unpacked-rev")
	}
	return minimum, nil
}

// readUUIDLines parses db/uuid line-by-line (matching libsvn_fs_fs/fs_fs.c:open_fs
// via svn_io_read_length_line): line 1 is the repository UUID and optional
// line 2 is the format >= 7 instance ID. Trailing newlines are permitted, while
// space-separated tokens on one line, blank leading/intervening lines, or extra
// non-empty lines are rejected with svn.ErrFSCorrupt.
func readUUIDLinesWithCtx(done <-chan struct{}, ctxErr func() error, absolute string) ([]byte, []string, error) {
	dbDir := filepath.Join(absolute, "db")
	uuidData, err := readBoundedDBFileWithCtx(done, ctxErr, dbDir, filepath.Join(dbDir, "uuid"), maxSmallMetadataBytes)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, svn.ErrFSCorrupt) {
			return nil, nil, err
		}
		return nil, nil, svn.Wrap(svn.ErrFSCorrupt, "read UUID: "+err.Error(), err)
	}
	if bytes.IndexByte(uuidData, 0) >= 0 {
		return nil, nil, svn.NewError(svn.ErrFSCorrupt, "repository UUID contains NUL")
	}
	trimmed := bytes.TrimRight(uuidData, "\r\n")
	if len(trimmed) == 0 {
		return nil, nil, svn.NewError(svn.ErrFSCorrupt, "invalid repository UUID file")
	}
	var uuidLines []string
	for rawLine := range bytes.SplitSeq(trimmed, []byte{'\n'}) {
		line := string(bytes.TrimSuffix(rawLine, []byte{'\r'}))
		if !validVisibleASCIIToken(line) || len(uuidLines) >= 2 {
			return nil, nil, svn.NewError(svn.ErrFSCorrupt, "invalid repository UUID file")
		}
		uuidLines = append(uuidLines, line)
	}
	return uuidData, uuidLines, nil
}

// Path returns the absolute path of the repository directory.
func (filesystem *FS) Path() string {
	if filesystem == nil {
		return ""
	}
	return filesystem.path
}

// Format returns the on-disk format read when the repository was opened.
func (filesystem *FS) Format() Format {
	if filesystem == nil {
		return Format{}
	}
	return filesystem.format
}

// Config returns the effective FSFS settings, including format-specific defaults.
func (filesystem *FS) Config() Config {
	if filesystem == nil {
		return Config{}
	}
	return filesystem.config
}

// MinUnpackedRevision returns the last observed boundary between packed and loose revisions.
func (filesystem *FS) MinUnpackedRevision() svn.Revnum {
	if filesystem == nil {
		return svn.InvalidRevnum
	}
	return svn.Revnum(filesystem.minUnpackedRev.Load())
}

// InstanceID returns the identifier of this repository instance, or an empty string if absent.
func (filesystem *FS) InstanceID() string {
	if filesystem == nil {
		return ""
	}
	return filesystem.instanceID
}

// UUID returns the repository UUID known to this handle.
func (filesystem *FS) UUID(ctx context.Context) (string, error) {
	if filesystem == nil {
		return "", svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return filesystem.currentUUID(), nil
}

func (filesystem *FS) currentUUID() string {
	if filesystem == nil {
		return ""
	}
	filesystem.uuidMu.RLock()
	defer filesystem.uuidMu.RUnlock()
	return filesystem.uuid
}

const uuidFilePerm = 0o666

// SetUUID replaces the repository UUID without changing its instance ID.
func (filesystem *FS) SetUUID(ctx context.Context, uuid string) error {
	if filesystem == nil {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	// readUUIDLines parses db/uuid line-by-line (line 1 = UUID, line 2 =
	// instanceID) and separates cachePrefix with NUL, so reject empty, whitespace,
	// NUL, and ASCII control bytes.
	if !validVisibleASCIIToken(uuid) {
		return svn.NewError(svn.ErrIncorrectParams, "invalid repository UUID")
	}
	return filesystem.withDBLock(ctx, "write-lock", func() error {
		data := uuid + "\n"
		if filesystem.instanceID != "" {
			data += filesystem.instanceID + "\n"
		}
		if err := writeUUIDInDBRoot(ctx, filepath.Join(filesystem.path, "db"), []byte(data)); err != nil {
			return err
		}
		filesystem.uuidMu.Lock()
		filesystem.uuid = uuid
		filesystem.uuidMu.Unlock()
		if filesystem.Cache != nil {
			filesystem.repos.remove(filesystem.path)
		}
		return nil
	})
}

func openDBRootTempFile(dbRoot *os.Root, prefix string, mode os.FileMode) (*os.File, string, error) {
	var suffix [16]byte
	for range maxTxnTempRetries {
		tmpRel := prefix + string(strconv.AppendUint(suffix[:0], txnHashTmpSeq.Add(1), txnSequenceBase))
		f, err := dbRoot.OpenFile(tmpRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
		if err == nil {
			return f, tmpRel, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, tmpRel, fmt.Errorf("create temp file %s: %w", tmpRel, err)
		}
	}
	fallbackID, err := generateUUID()
	if err != nil {
		return nil, "", err
	}
	tmpRel := prefix + fallbackID
	f, err := dbRoot.OpenFile(tmpRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return nil, tmpRel, fmt.Errorf("create temp file %s: %w", tmpRel, err)
	}
	return f, tmpRel, nil
}

func aliasesProtorevLockFile(dbRoot *os.Root, info os.FileInfo) bool {
	protoDir, err := dbRoot.Open("txn-protorevs")
	if err != nil {
		return false
	}
	names, _ := protoDir.Readdirnames(-1)
	_ = protoDir.Close()
	for _, name := range names {
		if !strings.HasSuffix(name, ".rev-lock") {
			continue
		}
		if lockInfo, lErr := dbRoot.Lstat("txn-protorevs/" + name); lErr == nil && os.SameFile(info, lockInfo) {
			return true
		}
	}
	return false
}

func aliasesLegacyTxnLockFile(dbRoot *os.Root, info os.FileInfo) bool {
	txnsDir, err := dbRoot.Open("transactions")
	if err != nil {
		return false
	}
	names, _ := txnsDir.Readdirnames(-1)
	_ = txnsDir.Close()
	for _, name := range names {
		if !strings.HasSuffix(name, ".txn") {
			continue
		}
		dInfo, dErr := dbRoot.Lstat("transactions/" + name)
		if dErr != nil || dInfo.Mode()&os.ModeSymlink != 0 || !dInfo.IsDir() {
			continue
		}
		if lockInfo, lErr := dbRoot.Lstat("transactions/" + name + "/rev-lock"); lErr == nil && os.SameFile(info, lockInfo) {
			return true
		}
	}
	return false
}

func aliasesDBLockFile(dbRoot *os.Root, info os.FileInfo) bool {
	if info == nil {
		return false
	}
	for _, lockName := range [...]string{
		"write-lock",
		"txn-current-lock",
		"pack-lock",
		"rev-prop-atomicsMutex",
		"locks/write-lock",
		"rep-cache.db",
		"rep-cache.db-journal",
		"rep-cache.db-wal",
		"rep-cache.db-shm",
	} {
		if lockInfo, err := dbRoot.Lstat(lockName); err == nil && os.SameFile(info, lockInfo) {
			return true
		}
	}
	return aliasesProtorevLockFile(dbRoot, info) || aliasesLegacyTxnLockFile(dbRoot, info)
}

type uuidBackup struct {
	linkRel  string
	fallback destBackup
}

func writeUUIDInDBRoot(ctx context.Context, dbDir string, data []byte) error {
	dbRoot, err := os.OpenRoot(dbDir)
	if err != nil {
		return fmt.Errorf("open repository db root: %w", err)
	}
	defer func() { _ = dbRoot.Close() }()
	dstInfo, targetPerm, hasExplicitPerm, err := resolveUUIDTargetPerm(dbRoot)
	if err != nil {
		return err
	}
	stageMode := os.FileMode(uuidFilePerm)
	if hasExplicitPerm {
		stageMode = txnTempFileMode
	}
	tmp, tmpRel, err := openDBRootTempFile(dbRoot, ".uuid-tmp-", stageMode)
	if err != nil {
		return err
	}
	tmpInfo, err := stageUUIDTemp(tmp, data, targetPerm, hasExplicitPerm)
	if err != nil {
		cleanupStagedTempInRoot(dbRoot, tmpRel, tmpInfo)
		return err
	}
	if err = publishPinnedUUIDInRoot(ctx, dbRoot, tmpRel, tmp, tmpInfo, dstInfo, nil); err != nil {
		return err
	}
	return syncDirInDBRoot(dbRoot, ".")
}

func resolveUUIDTargetPerm(dbRoot *os.Root) (os.FileInfo, os.FileMode, bool, error) {
	var perm os.FileMode
	hasExplicit := false
	if curInfo, curErr := dbRoot.Lstat("current"); curErr == nil && curInfo.Mode()&os.ModeSymlink == 0 && curInfo.Mode().IsRegular() {
		perm, hasExplicit = curInfo.Mode().Perm(), true
	}
	dstInfo, statErr := dbRoot.Lstat("uuid")
	if statErr == nil {
		if dstInfo.Mode()&os.ModeSymlink != 0 || !dstInfo.Mode().IsRegular() || aliasesDBLockFile(dbRoot, dstInfo) {
			return nil, 0, false, svn.NewError(svn.ErrFSCorrupt, "db/uuid is not a regular file")
		}
		return dstInfo, dstInfo.Mode().Perm(), true, nil
	}
	if !errors.Is(statErr, os.ErrNotExist) {
		return nil, 0, false, fmt.Errorf("stat db/uuid: %w", statErr)
	}
	return nil, perm, hasExplicit, nil
}

func stageUUIDTemp(tmp *os.File, data []byte, targetPerm os.FileMode, hasExplicitPerm bool) (os.FileInfo, error) {
	tmpInfo, err := tmp.Stat()
	if err == nil {
		_, err = tmp.Write(data)
	}
	if err == nil && hasExplicitPerm {
		err = tmp.Chmod(targetPerm)
	}
	if err == nil {
		err = syncFile(tmp)
	}
	if err != nil {
		_ = tmp.Close()
		return tmpInfo, fmt.Errorf("write db/uuid temp file: %w", err)
	}
	return tmpInfo, nil
}

// linkNamedBackupInRoot creates a temporary hard-link entry inside dbRoot
// pointing to srcRel's inode via linkat(..., 0) without opening or closing any
// file descriptor, so POSIX process-owned F_SETLK locks on any aliased inode
// (in-repo or cross-repo) can never be released.
func linkNamedBackupInRoot(dbRoot *os.Root, srcRel, prefix string, dstInfo os.FileInfo, corruptMsg string) (string, error) {
	var suffix [16]byte
	for range maxTxnTempRetries {
		bakRel := prefix + string(strconv.AppendUint(suffix[:0], txnHashTmpSeq.Add(1), txnSequenceBase))
		done, err := tryLinkBackupOnce(dbRoot, srcRel, bakRel, dstInfo, corruptMsg)
		if done {
			return bakRel, err
		}
	}
	fallbackID, err := generateUUID()
	if err != nil {
		return "", err
	}
	bakRel := prefix + fallbackID
	if _, err = tryLinkBackupOnce(dbRoot, srcRel, bakRel, dstInfo, corruptMsg); err != nil {
		return "", err
	}
	return bakRel, nil
}

func tryLinkBackupOnce(dbRoot *os.Root, srcRel, bakRel string, dstInfo os.FileInfo, corruptMsg string) (bool, error) {
	err := dbRoot.Link(srcRel, bakRel)
	if errors.Is(err, os.ErrExist) {
		return false, fmt.Errorf("link db/uuid backup: %w", err)
	}
	if err != nil {
		return true, fmt.Errorf("link db/uuid backup: %w", err)
	}
	bakInfo, bErr := dbRoot.Lstat(bakRel)
	if bErr != nil || bakInfo.Mode()&os.ModeSymlink != 0 || !bakInfo.Mode().IsRegular() || !os.SameFile(dstInfo, bakInfo) || aliasesDBLockFile(dbRoot, bakInfo) {
		if bErr == nil {
			_ = dbRoot.Remove(bakRel)
		}
		return true, svn.NewError(svn.ErrFSCorrupt, corruptMsg)
	}
	return true, nil
}

func prepareUUIDWindowsBackup(dbRoot *os.Root, dstInfo os.FileInfo, corruptMsg string) (destBackup, error) {
	src, err := openNoFollowInRoot(dbRoot, "uuid", os.O_RDONLY)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, svn.ErrFSCorrupt) {
			return destBackup{}, svn.NewError(svn.ErrFSCorrupt, corruptMsg)
		}
		return destBackup{}, fmt.Errorf("open db/uuid backup: %w", err)
	}
	srcInfo, sErr := src.Stat()
	if sErr != nil || !srcInfo.Mode().IsRegular() || !os.SameFile(dstInfo, srcInfo) || aliasesDBLockFile(dbRoot, srcInfo) {
		_ = src.Close()
		return destBackup{}, svn.NewError(svn.ErrFSCorrupt, corruptMsg)
	}
	data, readErr := io.ReadAll(io.LimitReader(src, maxSmallMetadataBytes+1))
	closeErr := src.Close()
	if readErr != nil {
		return destBackup{}, fmt.Errorf("read db/uuid backup: %w", readErr)
	}
	if closeErr != nil {
		return destBackup{}, fmt.Errorf("close db/uuid backup: %w", closeErr)
	}
	if int64(len(data)) > maxSmallMetadataBytes {
		return destBackup{}, svn.NewError(svn.ErrFSCorrupt, "db/uuid exceeds maximum size")
	}
	return destBackup{hasPrev: true, perm: dstInfo.Mode().Perm(), prevBytes: data}, nil
}

func prepareUUIDBackupInRoot(dbRoot *os.Root, dstInfo os.FileInfo, corruptMsg string) (uuidBackup, error) {
	if dstInfo == nil {
		return uuidBackup{}, nil
	}
	curInfo, lErr := dbRoot.Lstat("uuid")
	if lErr != nil || curInfo.Mode()&os.ModeSymlink != 0 || !curInfo.Mode().IsRegular() || !os.SameFile(dstInfo, curInfo) || aliasesDBLockFile(dbRoot, curInfo) {
		return uuidBackup{}, svn.NewError(svn.ErrFSCorrupt, corruptMsg)
	}
	if runtime.GOOS == "windows" {
		fb, err := prepareUUIDWindowsBackup(dbRoot, dstInfo, corruptMsg)
		return uuidBackup{fallback: fb}, err
	}
	linkRel, err := linkNamedBackupInRoot(dbRoot, "uuid", ".uuid-bak-", dstInfo, corruptMsg)
	if err == nil {
		return uuidBackup{linkRel: linkRel}, nil
	}
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, svn.ErrFSCorrupt) {
		return uuidBackup{}, svn.NewError(svn.ErrFSCorrupt, corruptMsg)
	}
	return uuidBackup{}, err
}

func removeVerifiedLinkInRoot(dbRoot *os.Root, rel string, dstInfo os.FileInfo) {
	if rel == "" || dstInfo == nil {
		return
	}
	if info, err := dbRoot.Lstat(rel); err == nil && info.Mode()&os.ModeSymlink == 0 && os.SameFile(info, dstInfo) {
		_ = dbRoot.Remove(rel)
	}
}

func cleanupUUIDBackupInRoot(dbRoot *os.Root, bak *uuidBackup, dstInfo os.FileInfo) {
	removeVerifiedLinkInRoot(dbRoot, bak.linkRel, dstInfo)
	bak.linkRel = ""
	bak.fallback.close()
}

func preserveUUIDBackupErr(dbRoot *os.Root, bak *uuidBackup, cause error) error {
	preservedPath := filepath.Join(dbRoot.Name(), bak.linkRel)
	bak.linkRel = ""
	return fmt.Errorf("restore db/uuid (backup preserved at %s): %w", preservedPath, cause)
}

func restoreUUIDLinkBackupInRoot(
	ctx context.Context,
	dbRoot *os.Root,
	bak *uuidBackup,
	dstInfo os.FileInfo,
	corruptMsg string,
	afterRestoreRename func(),
) error {
	if curInfo, err := dbRoot.Lstat("uuid"); err == nil && curInfo.Mode()&os.ModeSymlink == 0 && curInfo.Mode().IsRegular() && dstInfo != nil && os.SameFile(dstInfo, curInfo) {
		return nil
	}
	bakInfo, err := dbRoot.Lstat(bak.linkRel)
	if err != nil || bakInfo.Mode()&os.ModeSymlink != 0 || !bakInfo.Mode().IsRegular() || dstInfo == nil || !os.SameFile(dstInfo, bakInfo) {
		return svn.NewError(svn.ErrFSCorrupt, corruptMsg)
	}
	// Stage rollback through a separate hard-link entry so bak.linkRel remains
	// intact on disk unless both the rename and post-restore verification succeed.
	restoreRel, err := linkNamedBackupInRoot(dbRoot, bak.linkRel, ".uuid-restore-", dstInfo, corruptMsg)
	if err != nil {
		return preserveUUIDBackupErr(dbRoot, bak, err)
	}
	if cur, cErr := dbRoot.Lstat("uuid"); cErr == nil && (cur.Mode()&os.ModeSymlink != 0 || cur.IsDir()) {
		_ = dbRoot.Remove("uuid")
	}
	if err = renameInRootWithRetry(context.WithoutCancel(ctx), dbRoot, restoreRel, "uuid"); err != nil {
		removeVerifiedLinkInRoot(dbRoot, restoreRel, dstInfo)
		return preserveUUIDBackupErr(dbRoot, bak, err)
	}
	if afterRestoreRename != nil {
		afterRestoreRename()
	}
	if err = verifyStagedEntryInRoot(dbRoot, "uuid", dstInfo, corruptMsg); err != nil {
		return preserveUUIDBackupErr(dbRoot, bak, err)
	}
	return nil
}

func restoreUUIDBackupInRoot(ctx context.Context, dbRoot *os.Root, bak *uuidBackup, dstInfo os.FileInfo, corruptMsg string) error {
	defer cleanupUUIDBackupInRoot(dbRoot, bak, dstInfo)
	if bak.linkRel != "" {
		return restoreUUIDLinkBackupInRoot(ctx, dbRoot, bak, dstInfo, corruptMsg, nil)
	}
	return restorePinnedBackupInRoot(dbRoot, "uuid", &bak.fallback, dstInfo, corruptMsg)
}

func publishPinnedUUIDInRoot(
	ctx context.Context,
	dbRoot *os.Root,
	tmpRel string,
	tmp *os.File,
	tmpInfo, dstInfo os.FileInfo,
	afterRename func(),
) error {
	const corruptMsg = "staged db/uuid changed during publication"
	pin, err := preparePinnedForRename(dbRoot, tmpRel, tmp, tmpInfo, corruptMsg)
	if err != nil {
		cleanupStagedTempInRoot(dbRoot, tmpRel, tmpInfo)
		return err
	}
	if err = verifyStagedEntryInRoot(dbRoot, tmpRel, tmpInfo, corruptMsg); err != nil {
		_ = pin.Close()
		cleanupStagedTempInRoot(dbRoot, tmpRel, tmpInfo)
		return err
	}
	bak, err := prepareUUIDBackupInRoot(dbRoot, dstInfo, corruptMsg)
	if err != nil {
		_ = pin.Close()
		cleanupStagedTempInRoot(dbRoot, tmpRel, tmpInfo)
		return err
	}
	defer cleanupUUIDBackupInRoot(dbRoot, &bak, dstInfo)
	if err = renameInRootWithRetry(ctx, dbRoot, tmpRel, "uuid"); err != nil {
		_ = pin.Close()
		return errors.Join(err, restoreUUIDBackupInRoot(ctx, dbRoot, &bak, dstInfo, corruptMsg), cleanupVerifiedTempInRoot(dbRoot, tmpRel, tmpInfo))
	}
	if afterRename != nil {
		afterRename()
	}
	if err = verifyStagedEntryInRoot(dbRoot, "uuid", tmpInfo, corruptMsg); err != nil {
		_ = pin.Close()
		return errors.Join(err, restoreUUIDBackupInRoot(ctx, dbRoot, &bak, dstInfo, corruptMsg), cleanupVerifiedTempInRoot(dbRoot, tmpRel, tmpInfo))
	}
	if closeErr := pin.Close(); closeErr != nil {
		return errors.Join(fmt.Errorf("finalize db/uuid: %w", closeErr), restoreUUIDBackupInRoot(ctx, dbRoot, &bak, dstInfo, corruptMsg))
	}
	return nil
}

func tryRenameOnceInRoot(dbRoot *os.Root, srcRel, dstRel string, dstInfo os.FileInfo, clearedRO *bool) (error, error) {
	err := dbRoot.Rename(srcRel, dstRel)
	if err == nil {
		return nil, nil
	}
	if dstInfo == nil || dstInfo.Mode().Perm()&0o200 != 0 || *clearedRO {
		return fmt.Errorf("replace %s: %w", dstRel, err), nil
	}
	changed, attrErr := setWindowsReadOnlyInRoot(dbRoot, dstRel, dstInfo, false)
	if attrErr != nil {
		return nil, attrErr
	}
	if !changed {
		return fmt.Errorf("replace %s: %w", dstRel, err), nil
	}
	*clearedRO = true
	if err = dbRoot.Rename(srcRel, dstRel); err != nil {
		return fmt.Errorf("replace %s: %w", dstRel, err), nil
	}
	return nil, nil
}

func renameInRootWithRetry(ctx context.Context, dbRoot *os.Root, srcRel, dstRel string) (retErr error) {
	dstInfo, prepErr := inspectWindowsRenameDstInRoot(dbRoot, dstRel)
	if prepErr != nil {
		return prepErr
	}
	clearedRO := false
	defer func() {
		if clearedRO && retErr != nil {
			_, _ = setWindowsReadOnlyInRoot(dbRoot, dstRel, dstInfo, true)
		}
	}()
	delay := time.Millisecond
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for retries := 0; ; retries++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err, attrErr := tryRenameOnceInRoot(dbRoot, srcRel, dstRel, dstInfo, &clearedRO)
		if attrErr != nil {
			return attrErr
		}
		if err == nil || !shouldRetryConfinedOpen(err, retries) {
			return err
		}
		if sleepErr := sleepMetadataRetry(ctx.Done(), ctx.Err, &timer, &delay); sleepErr != nil {
			return sleepErr
		}
	}
}

// YoungestRevision reads the most recently published revision number.
func (filesystem *FS) YoungestRevision(ctx context.Context) (svn.Revnum, error) {
	if filesystem == nil {
		return svn.InvalidRevnum, svn.ErrIncorrectParams
	}
	rev, _, _, err := filesystem.readCurrent(ctx)
	return rev, err
}

func readSimpleCurrentWithCtx(done <-chan struct{}, ctxErr func() error, dbDir, path string) (svn.Revnum, error) {
	number, err := readNumberInDBWithCtx(done, ctxErr, dbDir, path)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, svn.ErrFSCorrupt) {
			return svn.InvalidRevnum, err
		}
		return svn.InvalidRevnum, svn.Wrap(svn.ErrFSCorrupt, "invalid current revision: "+err.Error(), err)
	}
	if number < 0 {
		return svn.InvalidRevnum, svn.NewError(svn.ErrFSCorrupt, "invalid current revision")
	}
	return svn.Revnum(number), nil
}

// util.c:460-490: upgrades may leave old IDs after the revision number.
// Only formats 1 and 2 need those counters to allocate the next revision.
func (filesystem *FS) readCurrent(ctx context.Context) (svn.Revnum, uint64, uint64, error) {
	if filesystem == nil {
		return svn.InvalidRevnum, 0, 0, svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return svn.InvalidRevnum, 0, 0, err
	}
	dbDir := filepath.Join(filesystem.path, "db")
	path := filepath.Join(dbDir, "current")
	if filesystem.format.Number >= fsfsFormatCurrentSimple {
		rev, err := readSimpleCurrentWithCtx(ctx.Done(), ctx.Err, dbDir, path)
		return rev, 0, 0, err
	}
	data, err := readBoundedDBFileWithCtx(ctx.Done(), ctx.Err, dbDir, path, maxSmallMetadataBytes)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, svn.ErrFSCorrupt) {
			return svn.InvalidRevnum, 0, 0, err
		}
		return svn.InvalidRevnum, 0, 0, fmt.Errorf("read legacy current file: %w", err)
	}
	line, ok := bytes.CutSuffix(data, []byte{'\n'})
	if !ok {
		return svn.InvalidRevnum, 0, 0, svn.ErrFSCorrupt
	}
	line = bytes.TrimSuffix(line, []byte{'\r'})
	revBytes, rest, ok1 := bytes.Cut(line, []byte{' '})
	nodeBytes, copyBytes, ok2 := bytes.Cut(rest, []byte{' '})
	if !ok1 || !ok2 || bytes.IndexByte(copyBytes, ' ') >= 0 {
		return svn.InvalidRevnum, 0, 0, svn.ErrFSCorrupt
	}
	rev, revOK := parseNonNegInt64(revBytes)
	node, nodeOK := parseUintBytes(nodeBytes, 36)
	copyID, copyOK := parseUintBytes(copyBytes, 36)
	if !revOK || !nodeOK || !copyOK || node == 0 || copyID == 0 {
		return svn.InvalidRevnum, 0, 0, svn.ErrFSCorrupt
	}
	return svn.Revnum(rev), node, copyID, nil
}

func parseUintBytes(field []byte, base int) (uint64, bool) {
	if len(field) == 0 {
		return 0, false
	}
	const maxVal = ^uint64(0)
	ubase := uint64(base) //nolint:gosec // base is a small positive constant (36)
	var n uint64
	for _, b := range field {
		var digit uint64
		switch {
		case b >= '0' && b <= '9':
			digit = uint64(b - '0')
		case b >= 'a' && b <= 'z':
			digit = uint64(b-'a') + 10
		case b >= 'A' && b <= 'Z':
			digit = uint64(b-'A') + 10
		default:
			return 0, false
		}
		if digit >= ubase || n > (maxVal-digit)/ubase {
			return 0, false
		}
		n = n*ubase + digit
	}
	return n, true
}

var errEmptyFile = errors.New("empty file")

func parseLeadingInt64(data []byte) (int64, error) {
	if bytes.IndexByte(data, 0) >= 0 {
		return 0, strconv.ErrSyntax
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return 0, errEmptyFile
	}
	end := bytes.IndexAny(trimmed, " \t\r\n\v\f")
	if end >= 0 {
		trimmed = trimmed[:end]
	}
	if trimmed[0] == '+' {
		return 0, strconv.ErrSyntax
	}
	if n, ok := parseNonNegInt64(trimmed); ok {
		return n, nil
	}
	return strconv.ParseInt(string(trimmed), 10, 64) //nolint:wrapcheck // caller readNumber wraps with file path context
}

func readNumberInDBWithCtx(done <-chan struct{}, ctxErr func() error, dbDir, path string) (int64, error) {
	data, err := readBoundedDBFileWithCtx(done, ctxErr, dbDir, path, maxSmallMetadataBytes)
	if err != nil {
		return 0, err
	}
	number, err := parseLeadingInt64(data)
	if err != nil {
		if errors.Is(err, errEmptyFile) {
			return 0, err
		}
		return number, fmt.Errorf("parse number in %s: %w", path, err)
	}
	return number, nil
}
