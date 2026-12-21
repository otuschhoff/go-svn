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
	"github.com/otuschhoff/go-svn/internal/svnio"
	"github.com/otuschhoff/go-svn/svn"
)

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

func Open(ctx context.Context, path string) (*FS, error) {
	return OpenWithOptions(ctx, path, OpenOptions{})
}

// OpenWithCache opens an FSFS repository sharing cache across handles.
// If cache is nil, a fresh default cache is allocated for this FS.
func OpenWithCache(ctx context.Context, path string, cache *Cache) (*FS, error) {
	return OpenWithOptions(ctx, path, OpenOptions{Cache: cache})
}

// OpenWithOptions opens an FSFS repository with explicit cache and rep-cache
// driver settings.
func OpenWithOptions(ctx context.Context, path string, opts OpenOptions) (*FS, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	format, err := readFSFSFormat(absolute)
	if err != nil {
		return nil, err
	}
	configuration, err := readConfig(filepath.Join(absolute, "db", "fsfs.conf"), format.Number)
	if err != nil {
		return nil, err
	}
	minimum, err := readMinUnpackedRev(absolute, format)
	if err != nil {
		return nil, err
	}
	uuidData, uuidLines, err := readUUIDLines(absolute)
	if err != nil {
		return nil, err
	}
	filesystem := &FS{path: absolute, format: format, config: configuration, uuid: uuidLines[0], repCacheDriver: opts.RepCacheDriver}
	cache := opts.Cache
	if cache == nil {
		cache = NewCache(DefaultCacheConfig())
	}
	filesystem.Cache = cache
	filesystem.cachePrefix = absolute + "\x00" + string(uuidData)
	filesystem.minUnpackedRev.Store(minimum)
	if len(uuidLines) > 1 {
		filesystem.instanceID = uuidLines[1]
	}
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
	fsType, err := os.ReadFile(filepath.Join(absolute, "db", "fs-type"))
	if err != nil {
		return Format{}, fmt.Errorf("%w: read fs-type: %w", svn.ErrFSNotFound, err)
	}
	if strings.TrimSpace(string(fsType)) != "fsfs" {
		return Format{}, formatError("filesystem type is not fsfs")
	}
	data, err := os.ReadFile(filepath.Join(absolute, "db", "format"))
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
	uuidData, err := os.ReadFile(filepath.Join(absolute, "db", "uuid"))
	if err != nil {
		return nil, nil, fmt.Errorf("%w: read UUID: %w", svn.ErrFSCorrupt, err)
	}
	uuidLines := strings.Fields(string(uuidData))
	if len(uuidLines) == 0 {
		return nil, nil, fmt.Errorf("%w: repository UUID is missing", svn.ErrFSCorrupt)
	}
	return uuidData, uuidLines, nil
}

func (filesystem *FS) Path() string   { return filesystem.path }
func (filesystem *FS) Format() Format { return filesystem.format }
func (filesystem *FS) Config() Config { return filesystem.config }
func (filesystem *FS) MinUnpackedRevision() svn.Revnum {
	return svn.Revnum(filesystem.minUnpackedRev.Load())
}
func (filesystem *FS) InstanceID() string { return filesystem.instanceID }

func (filesystem *FS) UUID(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return filesystem.currentUUID(), nil
}

func (filesystem *FS) currentUUID() string {
	filesystem.uuidMu.RLock()
	defer filesystem.uuidMu.RUnlock()
	return filesystem.uuid
}

func (filesystem *FS) SetUUID(ctx context.Context, uuid string) error {
	if err := ctx.Err(); err != nil {
		return err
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
		return nil
	})
}

func (filesystem *FS) YoungestRevision(ctx context.Context) (svn.Revnum, error) {
	rev, _, _, err := filesystem.readCurrent(ctx)
	return rev, err
}

// util.c:460-490: upgrades may leave old IDs after the revision number.
// Only formats 1 and 2 need those counters to allocate the next revision.
func (filesystem *FS) readCurrent(ctx context.Context) (svn.Revnum, uint64, uint64, error) {
	if err := ctx.Err(); err != nil {
		return svn.InvalidRevnum, 0, 0, err
	}
	path := filepath.Join(filesystem.path, "db", "current")
	if filesystem.format.Number >= 3 {
		number, err := readNumber(path)
		if err != nil || number < 0 {
			return svn.InvalidRevnum, 0, 0, fmt.Errorf("%w: invalid current revision", svn.ErrFSCorrupt)
		}
		return svn.Revnum(number), 0, 0, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return svn.InvalidRevnum, 0, 0, err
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
		return 0, err
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return 0, fmt.Errorf("empty file")
	}
	return strconv.ParseInt(fields[0], 10, 64)
}
