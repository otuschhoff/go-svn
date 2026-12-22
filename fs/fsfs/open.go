package fsfs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/internal/svnio"
	"github.com/otuschhoff/go-svn/svn"
)

// FS is a handle to an FSFS repository and its read and representation caches.
type FS struct {
	path           string
	format         Format
	config         Config
	minUnpackedRev atomic.Int64
	cacheMu        sync.Mutex
	cache          *sql.DB
	cacheCleanup   runtime.Cleanup
	uuidMu         sync.RWMutex
	uuid           string
	instanceID     string
	repCacheDriver string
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
	RepCacheDriver string
}

func init() {
	fsapi.RegisterOpener(func(ctx context.Context, path string) (fsapi.FS, error) {
		return Open(ctx, path)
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
	exists  bool
	modTime int64
	size    int64
}

type repoMetaStamps struct {
	repoFormat fileStamp
	fsType     fileStamp
	dbFormat   fileStamp
	fsfsConf   fileStamp
	uuid       fileStamp
}

type cachedRepoMeta struct {
	stamps      repoMetaStamps
	format      Format
	config      Config
	uuid        string
	instanceID  string
	cachePrefix string
}

func statFileStamp(filePath string) (fileStamp, error) {
	info, err := os.Stat(filePath) //nolint:gosec // repository-internal metadata path
	if errors.Is(err, os.ErrNotExist) {
		return fileStamp{}, nil
	}
	if err != nil {
		return fileStamp{}, fmt.Errorf("stat %s: %w", filePath, err)
	}
	return fileStamp{exists: true, modTime: info.ModTime().UnixNano(), size: info.Size()}, nil
}

func readRepoMetaStamps(absolute string) (repoMetaStamps, bool) {
	var s repoMetaStamps
	var err error
	if s.repoFormat, err = statFileStamp(filepath.Join(absolute, "format")); err != nil || !s.repoFormat.exists {
		return repoMetaStamps{}, false
	}
	if s.fsType, err = statFileStamp(filepath.Join(absolute, "db", "fs-type")); err != nil || !s.fsType.exists {
		return repoMetaStamps{}, false
	}
	if s.dbFormat, err = statFileStamp(filepath.Join(absolute, "db", "format")); err != nil {
		return repoMetaStamps{}, false
	}
	if s.fsfsConf, err = statFileStamp(filepath.Join(absolute, "db", "fsfs.conf")); err != nil {
		return repoMetaStamps{}, false
	}
	if s.uuid, err = statFileStamp(filepath.Join(absolute, "db", "uuid")); err != nil || !s.uuid.exists {
		return repoMetaStamps{}, false
	}
	return s, true
}

func loadRepoMeta(ctx context.Context, absolute string, cache *Cache) (cachedRepoMeta, error) {
	if cache == nil {
		return readRepoMetaFromDisk(absolute, repoMetaStamps{})
	}
	stamps, haveStamps := readRepoMetaStamps(absolute)
	if !haveStamps {
		return readRepoMetaFromDisk(absolute, repoMetaStamps{})
	}
	if meta, ok := cache.repos.get(absolute); ok {
		if meta.stamps == stamps {
			return meta, nil
		}
		cache.repos.remove(absolute)
	}
	return cache.repos.getOrLoad(ctx, absolute, func(context.Context) (cachedRepoMeta, int, error) {
		freshStamps, ok := readRepoMetaStamps(absolute)
		meta, err := readRepoMetaFromDisk(absolute, freshStamps)
		if err != nil {
			return cachedRepoMeta{}, 0, err
		}
		if !ok {
			return meta, 0, nil
		}
		return meta, 512 + len(absolute) + len(meta.cachePrefix), nil
	})
}

func readRepoMetaFromDisk(absolute string, stamps repoMetaStamps) (cachedRepoMeta, error) {
	format, err := readFSFSFormat(absolute)
	if err != nil {
		return cachedRepoMeta{}, err
	}
	configuration, err := readConfig(filepath.Join(absolute, "db", "fsfs.conf"), format.Number)
	if err != nil {
		return cachedRepoMeta{}, err
	}
	uuidData, uuidLines, err := readUUIDLines(absolute)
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
	if len(uuidLines) > 1 {
		meta.instanceID = uuidLines[1]
	}
	return meta, nil
}

// OpenWithOptions opens an FSFS repository with explicit cache and rep-cache
// driver settings.
func OpenWithOptions(ctx context.Context, path string, opts OpenOptions) (*FS, error) {
	if err := ctx.Err(); err != nil {
		return nil, errctx.Wrap("open FSFS repository", err)
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, errctx.Wrap("resolve repository path", err)
	}
	meta, err := loadRepoMeta(ctx, absolute, opts.Cache)
	if err != nil {
		return nil, err
	}
	minimum, err := readMinUnpackedRev(absolute, meta.format)
	if err != nil {
		return nil, err
	}
	cache := opts.Cache
	if cache == nil {
		cache = NewCache(DefaultCacheConfig())
	}
	filesystem := &FS{
		Cache:          cache,
		path:           absolute,
		format:         meta.format,
		config:         meta.config,
		uuid:           meta.uuid,
		instanceID:     meta.instanceID,
		cachePrefix:    meta.cachePrefix,
		repCacheDriver: opts.RepCacheDriver,
	}
	filesystem.minUnpackedRev.Store(minimum)
	return filesystem, nil
}

func readFSFSFormat(absolute string) (Format, error) {
	repositoryFormat, err := readNumber(filepath.Join(absolute, "format"))
	if err != nil {
		return Format{}, fmt.Errorf("%w: repository format: %w", svn.ErrFSNotFound, err)
	}
	if repositoryFormat != 5 && repositoryFormat != 3 {
		return Format{}, formatError("unsupported repository format %d", repositoryFormat)
	}
	fsType, err := os.ReadFile(filepath.Join(absolute, "db", "fs-type")) //nolint:gosec // Fixed metadata path under the caller-selected repository.
	if err != nil {
		return Format{}, fmt.Errorf("%w: read fs-type: %w", svn.ErrFSNotFound, err)
	}
	if strings.TrimSpace(string(fsType)) != "fsfs" {
		return Format{}, formatError("filesystem type is not fsfs")
	}
	data, err := os.ReadFile(filepath.Join(absolute, "db", "format")) //nolint:gosec // Fixed metadata path under the caller-selected repository.
	if errors.Is(err, os.ErrNotExist) {
		data, err = []byte("1\n"), nil
	}
	if err != nil {
		return Format{}, fmt.Errorf("%w: read FSFS format: %w", svn.ErrFSNotFound, err)
	}
	return parseFormat(data)
}

func readMinUnpackedRev(absolute string, format Format) (int64, error) {
	if format.Layout != LayoutSharded {
		return 0, nil
	}
	minimum, err := readNumber(filepath.Join(absolute, "db", "min-unpacked-rev"))
	if errors.Is(err, os.ErrNotExist) && format.Number < 4 {
		return 0, nil
	}
	if err != nil || minimum < 0 || minimum%format.ShardSize != 0 {
		return 0, fmt.Errorf("%w: invalid min-unpacked-rev", svn.ErrFSCorrupt)
	}
	return minimum, nil
}

func readUUIDLines(absolute string) ([]byte, []string, error) {
	uuidData, err := os.ReadFile(filepath.Join(absolute, "db", "uuid")) //nolint:gosec // Fixed metadata path under the caller-selected repository.
	if err != nil {
		return nil, nil, fmt.Errorf("%w: read UUID: %w", svn.ErrFSCorrupt, err)
	}
	uuidLines := strings.Fields(string(uuidData))
	if len(uuidLines) == 0 {
		return nil, nil, fmt.Errorf("%w: repository UUID is missing", svn.ErrFSCorrupt)
	}
	return uuidData, uuidLines, nil
}

// Path returns the absolute path of the repository directory.
func (filesystem *FS) Path() string { return filesystem.path }

// Format returns the on-disk format read when the repository was opened.
func (filesystem *FS) Format() Format { return filesystem.format }

// Config returns the effective FSFS settings, including format-specific defaults.
func (filesystem *FS) Config() Config { return filesystem.config }

// MinUnpackedRevision returns the last observed boundary between packed and loose revisions.
func (filesystem *FS) MinUnpackedRevision() svn.Revnum {
	return svn.Revnum(filesystem.minUnpackedRev.Load())
}

// InstanceID returns the identifier of this repository instance, or an empty string if absent.
func (filesystem *FS) InstanceID() string { return filesystem.instanceID }

// UUID returns the repository UUID known to this handle.
func (filesystem *FS) UUID(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", errctx.Wrap("read repository UUID", err)
	}
	return filesystem.currentUUID(), nil
}

func (filesystem *FS) currentUUID() string {
	filesystem.uuidMu.RLock()
	defer filesystem.uuidMu.RUnlock()
	return filesystem.uuid
}

// SetUUID replaces the repository UUID without changing its instance ID.
func (filesystem *FS) SetUUID(ctx context.Context, uuid string) error {
	if err := ctx.Err(); err != nil {
		return errctx.Wrap("set repository UUID", err)
	}
	if strings.TrimSpace(uuid) == "" || strings.ContainsAny(uuid, "\r\n") {
		return fmt.Errorf("%w: invalid repository UUID", svn.ErrIncorrectParams)
	}
	return filesystem.withDBLock(ctx, "write-lock", func() error {
		data := uuid + "\n"
		if filesystem.instanceID != "" {
			data += filesystem.instanceID + "\n"
		}
		if err := writeFileAtomic(filepath.Join(filesystem.path, "db", "uuid"), []byte(data), 0o666); err != nil {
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

// YoungestRevision reads the most recently published revision number.
func (filesystem *FS) YoungestRevision(ctx context.Context) (svn.Revnum, error) {
	rev, _, _, err := filesystem.readCurrent(ctx)
	return rev, err
}

// util.c:460-490: upgrades may leave old IDs after the revision number.
// Only formats 1 and 2 need those counters to allocate the next revision.
func (filesystem *FS) readCurrent(ctx context.Context) (svn.Revnum, uint64, uint64, error) {
	if err := ctx.Err(); err != nil {
		return svn.InvalidRevnum, 0, 0, errctx.Wrap("read current revision", err)
	}
	path := filepath.Join(filesystem.path, "db", "current")
	if filesystem.format.Number >= 3 {
		number, err := readNumber(path)
		if err != nil || number < 0 {
			return svn.InvalidRevnum, 0, 0, fmt.Errorf("%w: invalid current revision", svn.ErrFSCorrupt)
		}
		return svn.Revnum(number), 0, 0, nil
	}
	data, err := os.ReadFile(path) //nolint:gosec // Legacy db/current under the opened repository.
	if err != nil {
		return svn.InvalidRevnum, 0, 0, errctx.Wrap("read legacy current file", err)
	}
	line, ok := strings.CutSuffix(string(data), "\n")
	fields := strings.Split(line, " ")
	if !ok || len(fields) != 3 {
		return svn.InvalidRevnum, 0, 0, svn.ErrFSCorrupt
	}
	rev, revErr := strconv.ParseUint(fields[0], 10, 63)
	node, nodeErr := strconv.ParseUint(fields[1], 36, 64)
	copyID, copyErr := strconv.ParseUint(fields[2], 36, 64)
	if revErr != nil || nodeErr != nil || copyErr != nil || node == 0 || copyID == 0 {
		return svn.InvalidRevnum, 0, 0, svn.ErrFSCorrupt
	}
	return svn.Revnum(rev), node, copyID, nil
}

func readNumber(path string) (int64, error) {
	data, err := svnio.ReadFile(path)
	if err != nil {
		return 0, errctx.Wrap("read FSFS number", err)
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return 0, fmt.Errorf("empty file")
	}
	number, err := strconv.ParseInt(fields[0], 10, 64)
	return number, errctx.Wrap("parse FSFS number", err)
}
