//go:build !gosvn_no_modernc && !js && !wasip1

package fsfs

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	_ "modernc.org/sqlite" // Register default pure-Go SQLite driver unless built with gosvn_no_modernc.
	"modernc.org/sqlite/vfs"

	"github.com/otuschhoff/go-svn/svn"
)

const (
	sqlitePendingByte     = 0x40000000
	sqliteReservedByte    = sqlitePendingByte + 1
	sqliteSharedFirstByte = sqlitePendingByte + 2
	sqliteSharedSize      = 510
)

//nolint:gochecknoglobals // process-wide VFS registration and test race-window hook for db/rep-cache.db
var (
	repCacheVFSOnce     sync.Once
	repCacheVFSName     string
	repCacheVFSInitErr  error
	repCacheVFSInstance = &repCacheRootVFS{
		dbs:         make(map[string]*repCacheHostDB),
		allowedDirs: make(map[string]int),
	}
	repCacheVFSTestHook func(cleanName string, isMainDB bool) func()
)

func registerRepCacheTarget(u *url.URL, driverName, canonDir string) (string, func(), error) {
	if driverName != defaultSQLiteDriverName {
		return "driver:" + driverName, func() {}, nil
	}
	repCacheVFSOnce.Do(func() {
		repCacheVFSName, _, repCacheVFSInitErr = vfs.Register(repCacheVFSInstance)
	})
	if repCacheVFSInitErr != nil {
		return "", func() {}, fmt.Errorf("register confined rep-cache SQLite VFS: %w", repCacheVFSInitErr)
	}
	releaseDir := repCacheVFSInstance.allowDir(canonDir)
	u.RawQuery = "vfs=" + repCacheVFSName
	return "vfs:" + repCacheVFSName, releaseDir, nil
}

func validRepCacheFileBase(base string) bool {
	return base == "rep-cache.db" || strings.HasPrefix(base, "rep-cache.db-")
}

func normalizeSQLiteURIPath(name string) string {
	// SQLite's sqlite3ParseUri leaves the third slash of "file:///D:/..." on zFile
	// for xFullPathname to strip (matching os_win.c:winFullPathname).
	if len(name) >= 3 && (name[0] == '/' || name[0] == '\\') &&
		((name[1] >= 'A' && name[1] <= 'Z') || (name[1] >= 'a' && name[1] <= 'z')) &&
		name[2] == ':' {
		return name[1:]
	}
	return name
}

func splitConfinedRepCachePath(name string) (string, string, error) {
	cleanName := filepath.Clean(normalizeSQLiteURIPath(name))
	base := filepath.Base(cleanName)
	if !validRepCacheFileBase(base) {
		return "", "", svn.NewError(svn.ErrFSCorrupt, "invalid rep-cache VFS target "+base)
	}
	return filepath.Dir(cleanName), base, nil
}

type repCacheHostDB struct {
	name   string
	f      *os.File
	refs   int
	locker bool
}

type repCacheRootVFS struct {
	mu          sync.Mutex
	dbs         map[string]*repCacheHostDB
	allowedDirs map[string]int
}

func (v *repCacheRootVFS) allowDir(canonDir string) func() {
	v.mu.Lock()
	v.allowedDirs[canonDir]++
	v.mu.Unlock()
	return sync.OnceFunc(func() {
		v.mu.Lock()
		v.allowedDirs[canonDir]--
		if v.allowedDirs[canonDir] <= 0 {
			delete(v.allowedDirs, canonDir)
		}
		v.mu.Unlock()
	})
}

func (v *repCacheRootVFS) resolveAllowedTarget(name string) (string, string, error) {
	rawDir, base, err := splitConfinedRepCachePath(name)
	if err != nil {
		return "", "", err
	}
	canonDir, err := canonicalizeRepCacheDir(rawDir)
	if err != nil {
		return "", "", err
	}
	v.mu.Lock()
	allowed := v.allowedDirs[canonDir] > 0
	v.mu.Unlock()
	if !allowed {
		return "", "", svn.NewError(svn.ErrFSCorrupt, "rep-cache VFS path escapes allowed repository db directory")
	}
	return canonDir, base, nil
}

func openInRepCacheRoot(dir, base string, flag int) (*os.File, error) {
	dbRoot, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open rep-cache db root: %w", err)
	}
	if st, stErr := dbRoot.Lstat(base); stErr == nil {
		if st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
			_ = dbRoot.Close()
			return nil, svn.NewError(svn.ErrFSCorrupt, "rep-cache.db is not a regular file")
		}
	} else if !errors.Is(stErr, os.ErrNotExist) {
		_ = dbRoot.Close()
		return nil, fmt.Errorf("stat %s: %w", base, stErr)
	}
	perm := os.FileMode(txnHashFileMode)
	if cur, curErr := dbRoot.Stat("current"); curErr == nil {
		perm = cur.Mode().Perm()
	}
	f, openErr := dbRoot.OpenFile(base, flag, perm)
	_ = dbRoot.Close()
	if openErr != nil {
		return nil, fmt.Errorf("open %s: %w", base, openErr)
	}
	info, statErr := f.Stat()
	if statErr != nil {
		_ = f.Close()
		return nil, fmt.Errorf("stat open %s: %w", base, statErr)
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, svn.NewError(svn.ErrFSCorrupt, "rep-cache.db is not a regular file")
	}
	return f, nil
}

func (v *repCacheRootVFS) acquireMainDB(cleanName, dir, base string, create bool) (*repCacheHostDB, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	d := v.dbs[cleanName]
	if d == nil {
		flag := os.O_RDWR
		if create {
			flag |= os.O_CREATE
		}
		f, err := openInRepCacheRoot(dir, base, flag)
		if err != nil {
			return nil, err
		}
		d = &repCacheHostDB{name: cleanName, f: f}
		v.dbs[cleanName] = d
	}
	d.refs++
	return d, nil
}

func (v *repCacheRootVFS) releaseMainDB(d *repCacheHostDB) error {
	v.mu.Lock()
	d.refs--
	if d.refs > 0 {
		v.mu.Unlock()
		return nil
	}
	delete(v.dbs, d.name)
	v.mu.Unlock()
	if err := d.f.Close(); err != nil {
		return fmt.Errorf("close rep-cache handle: %w", err)
	}
	return nil
}

//nolint:ireturn // required by modernc.org/sqlite/vfs.VFS
func (v *repCacheRootVFS) Open(name string, flags vfs.OpenFlag) (vfs.File, vfs.OpenFlag, error) {
	dir, base, err := v.resolveAllowedTarget(name)
	if err != nil {
		return nil, 0, err
	}
	cleanName := filepath.Join(dir, base)
	if hook := repCacheVFSTestHook; hook != nil {
		if restore := hook(cleanName, flags&vfs.OpenMainDB != 0); restore != nil {
			defer restore()
		}
	}
	if flags&vfs.OpenMainDB != 0 {
		d, dbErr := v.acquireMainDB(cleanName, dir, base, flags&vfs.OpenCreate != 0)
		if dbErr != nil {
			return nil, 0, dbErr
		}
		return &repCacheVFSFile{v: v, d: d, f: d.f}, flags, nil
	}
	flag := os.O_RDWR
	if flags&vfs.OpenReadOnly != 0 {
		flag = os.O_RDONLY
	}
	if flags&vfs.OpenCreate != 0 {
		flag |= os.O_CREATE
	}
	if flags&vfs.OpenExclusive != 0 {
		flag |= os.O_EXCL
	}
	f, openErr := openInRepCacheRoot(dir, base, flag)
	if openErr != nil {
		return nil, 0, openErr
	}
	var deleteDir, deleteBase string
	if flags&vfs.OpenDeleteOnClose != 0 {
		deleteDir, deleteBase = dir, base
	}
	return &repCacheVFSFile{v: v, f: f, deleteDir: deleteDir, deleteBase: deleteBase}, flags, nil
}

func (v *repCacheRootVFS) Delete(name string, syncDir bool) error {
	dir, base, err := v.resolveAllowedTarget(name)
	if err != nil {
		return err
	}
	dbRoot, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("open rep-cache db root: %w", err)
	}
	remErr := dbRoot.Remove(base)
	_ = dbRoot.Close()
	if remErr != nil {
		return fmt.Errorf("remove %s: %w", base, remErr)
	}
	if syncDir {
		return syncDirectory(dir)
	}
	return nil
}

func (v *repCacheRootVFS) Access(name string, _ vfs.AccessFlag) (bool, error) {
	dir, base, err := v.resolveAllowedTarget(name)
	if err != nil {
		return false, err
	}
	dbRoot, err := os.OpenRoot(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("open rep-cache db root: %w", err)
	}
	info, statErr := dbRoot.Lstat(base)
	_ = dbRoot.Close()
	if errors.Is(statErr, fs.ErrNotExist) {
		return false, nil
	}
	if statErr != nil {
		return false, fmt.Errorf("stat %s: %w", base, statErr)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return false, svn.NewError(svn.ErrFSCorrupt, "rep-cache.db is not a regular file")
	}
	return true, nil
}

func (v *repCacheRootVFS) FullPathname(name string) (string, error) {
	dir, base, err := v.resolveAllowedTarget(name)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, base), nil
}

//nolint:ireturn // required by modernc.org/sqlite/vfs.LockOpener
func (v *repCacheRootVFS) OpenLock(name string) (vfs.Locker, error) {
	dir, base, err := v.resolveAllowedTarget(name)
	if err != nil {
		return nil, err
	}
	cleanName := filepath.Join(dir, base)
	d, err := v.acquireMainDB(cleanName, dir, base, false)
	if err != nil {
		return nil, err
	}
	v.mu.Lock()
	if d.locker {
		d.refs--
		v.mu.Unlock()
		return nil, errors.New("rep-cache database lock already open in this VFS")
	}
	d.locker = true
	v.mu.Unlock()
	return newPlatformRepCacheLocker(v, d), nil
}

type repCacheVFSFile struct {
	v          *repCacheRootVFS
	d          *repCacheHostDB
	f          *os.File
	deleteDir  string
	deleteBase string
}

func (f *repCacheVFSFile) ReadAt(p []byte, off int64) (int, error) {
	return f.f.ReadAt(p, off) //nolint:wrapcheck // vfs.File contract inspects io.EOF directly
}

func (f *repCacheVFSFile) WriteAt(p []byte, off int64) (int, error) {
	return f.f.WriteAt(p, off) //nolint:wrapcheck // vfs.File contract maps WriteAt errors
}

func (f *repCacheVFSFile) Truncate(size int64) error {
	return f.f.Truncate(size) //nolint:wrapcheck // vfs.File contract
}

func (f *repCacheVFSFile) Sync(vfs.SyncFlag) error {
	return syncFile(f.f)
}

func (f *repCacheVFSFile) Size() (int64, error) {
	info, err := f.f.Stat()
	if err != nil {
		return 0, fmt.Errorf("stat rep-cache file: %w", err)
	}
	return info.Size(), nil
}

func (f *repCacheVFSFile) Close() error {
	if f.d != nil {
		return f.v.releaseMainDB(f.d)
	}
	closeErr := f.f.Close()
	if f.deleteBase != "" {
		if dbRoot, rErr := os.OpenRoot(f.deleteDir); rErr == nil {
			_ = dbRoot.Remove(f.deleteBase)
			_ = dbRoot.Close()
		}
	}
	if closeErr != nil {
		return fmt.Errorf("close rep-cache sidecar: %w", closeErr)
	}
	return nil
}
