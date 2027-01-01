package fsfs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/otuschhoff/go-svn/svn"
)

const (
	lockDirPerm     = 0o755
	lockFilePerm    = 0o666
	initialLockPoll = 1 * time.Millisecond
	maxLockPoll     = 25 * time.Millisecond
)

// POSIX record locks are process-wide. Count holders and waiters alike.
type lockGate struct {
	busy chan struct{}
	refs int
}

//nolint:gochecknoglobals // process-wide per-repository write-lock serialization gates
var (
	gatesMu   sync.Mutex
	lockGates = make(map[string]*lockGate)
)

func (filesystem *FS) withDBLock(ctx context.Context, base string, action func() error) error {
	return filesystem.withRepoLock(ctx, base, false, action)
}

func (filesystem *FS) withRepoLock(ctx context.Context, base string, try bool, action func() error) error {
	key, err := repoLockKey(filesystem.path, base)
	if err != nil {
		return err
	}
	return withKeyedDBLock(ctx, key, filepath.Join(filesystem.path, "db"), base, try, action)
}

// repoLockKey keys repository locks by the physical identity (device+inode on
// Unix, volume+file-index on Windows) of <repo>/db plus the normalized lock
// subpath. Because <repo>/db persists across legacy format 1/2 transaction
// directory deletion/recreation, paused callers never land on a superseded
// lock-file inode's gate, shared db/ symlinks and case-folded paths share one
// gate, and cloned repositories remain isolated without opening any lock fd.
func repoLockKey(repoPath, base string) (string, error) {
	dbID, err := physicalLockIdentity(filepath.Join(repoPath, "db"))
	if err != nil {
		return "", fmt.Errorf("resolve repository db lock key: %w", err)
	}
	return dbID + ":" + filepath.ToSlash(base), nil
}

const maxWriteLockGateRetries = 8

func withWriteLock(ctx context.Context, name string, action func() error) error {
	ctx = nonNilContext(ctx)
	for range maxWriteLockGateRetries {
		retry, err := tryWriteLockOnce(ctx, name, action)
		if !retry {
			return err
		}
	}
	return fmt.Errorf("resolve write lock %q: concurrent lock file replacement", name)
}

func tryWriteLockOnce(ctx context.Context, name string, action func() error) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	key, gate, regInfo, err := registerWriteLockGate(name)
	if err != nil {
		return false, err
	}
	defer releaseGateRef(key, gate)
	select {
	case gate.busy <- struct{}{}:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	defer func() { <-gate.busy }()
	file, retry, openErr := openRegisteredWriteLock(name, regInfo)
	if retry || openErr != nil {
		return retry, openErr
	}
	return false, lockOpenFile(ctx, file, nil, false, action)
}

func openRegisteredWriteLock(name string, regInfo os.FileInfo) (*os.File, bool, error) {
	dirRoot, rootErr := os.OpenRoot(filepath.Dir(name))
	if errors.Is(rootErr, os.ErrNotExist) {
		return nil, true, nil
	}
	if rootErr != nil {
		return nil, false, fmt.Errorf("open repository lock directory: %w", rootErr)
	}
	defer func() { _ = dirRoot.Close() }()
	base := filepath.Base(name)
	// Hold gatesMu across pre-open Lstat/SameFile verification and OpenFile so
	// a waiter waking on a superseded inode's gate never opens a replacement
	// inode whose POSIX F_SETLK record lock is held by another goroutine.
	gatesMu.Lock()
	curInfo, stErr := dirRoot.Lstat(base)
	if stErr != nil {
		gatesMu.Unlock()
		if errors.Is(stErr, os.ErrNotExist) {
			return nil, true, nil
		}
		return nil, false, fmt.Errorf("stat %s: %w", base, stErr)
	}
	if curInfo.Mode()&os.ModeSymlink != 0 || !curInfo.Mode().IsRegular() {
		gatesMu.Unlock()
		return nil, false, svn.NewError(svn.ErrFSCorrupt, "repository lock file "+base+" is not a regular file")
	}
	if !os.SameFile(regInfo, curInfo) {
		gatesMu.Unlock()
		return nil, true, nil
	}
	f, openErr := dirRoot.OpenFile(base, os.O_RDWR|openRevFileFlags, 0)
	gatesMu.Unlock()
	if errors.Is(openErr, os.ErrNotExist) {
		return nil, true, nil
	}
	if openErr != nil {
		return nil, false, fmt.Errorf("open %s: %w", base, openErr)
	}
	fInfo, fStatErr := statRegularMetadataHandle(f)
	if fStatErr != nil {
		if errors.Is(fStatErr, errNotRegularMetadataFile) {
			return nil, false, svn.NewError(svn.ErrFSCorrupt, "repository lock file "+base+" is not a regular file")
		}
		return nil, false, fmt.Errorf("stat %s: %w", base, fStatErr)
	}
	if !os.SameFile(regInfo, fInfo) {
		_ = f.Close()
		return nil, true, nil
	}
	return f, false, nil
}

// registerWriteLockGate holds gatesMu across O_CREATE|O_EXCL creation, close,
// Lstat regular-file validation, identity lookup, and gate ref registration so
// leaf symlinks/FIFOs are rejected immediately and no sibling goroutine can
// acquire the gate or place an F_SETLK lock before the creation fd is closed.
func registerWriteLockGate(name string) (string, *lockGate, os.FileInfo, error) {
	gatesMu.Lock()
	defer gatesMu.Unlock()
	for range 2 {
		lstatInfo, err := lstatRegularLockLeaf(name)
		if errors.Is(err, os.ErrNotExist) {
			if createErr := createLockFileIfMissing(name); createErr != nil {
				return "", nil, nil, createErr
			}
			lstatInfo, err = lstatRegularLockLeaf(name)
		}
		if err != nil {
			if errors.Is(err, svn.ErrFSCorrupt) {
				return "", nil, nil, err
			}
			return "", nil, nil, fmt.Errorf("resolve write lock key %q: %w", name, err)
		}
		key, keyErr := physicalLockIdentity(name)
		curInfo, curErr := lstatRegularLockLeaf(name)
		if keyErr == nil && curErr == nil && os.SameFile(lstatInfo, curInfo) {
			return key, acquireGateLocked(key), lstatInfo, nil
		}
		if errors.Is(curErr, svn.ErrFSCorrupt) {
			return "", nil, nil, curErr
		}
	}
	return "", nil, nil, svn.NewError(svn.ErrFSCorrupt, "concurrent replacement of "+filepath.Base(name))
}

func lstatRegularLockLeaf(name string) (os.FileInfo, error) {
	info, err := os.Lstat(name)
	if err != nil {
		return nil, err //nolint:wrapcheck // caller inspects os.ErrNotExist / wraps
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, svn.NewError(svn.ErrFSCorrupt, "repository lock file "+filepath.Base(name)+" is not a regular file")
	}
	return info, nil
}

func acquireGateLocked(key string) *lockGate {
	gate := lockGates[key]
	if gate == nil {
		gate = &lockGate{busy: make(chan struct{}, 1)}
		lockGates[key] = gate
	}
	gate.refs++
	return gate
}

func createLockFileIfMissing(name string) error {
	dir := filepath.Dir(name)
	if mkdirErr := os.MkdirAll(dir, lockDirPerm); mkdirErr != nil {
		return fmt.Errorf("create repository lock directory: %w", mkdirErr)
	}
	dirRoot, rootErr := os.OpenRoot(dir)
	if rootErr != nil {
		return fmt.Errorf("open repository lock directory: %w", rootErr)
	}
	f, _, createErr := createExclusiveDBLockInRoot(dirRoot, filepath.Base(name))
	_ = dirRoot.Close()
	if createErr != nil {
		return createErr
	}
	if f == nil {
		return nil
	}
	if closeErr := f.Close(); closeErr != nil {
		return fmt.Errorf("close newly created lock file: %w", closeErr)
	}
	return nil
}

func releaseGateRef(key string, gate *lockGate) {
	gatesMu.Lock()
	gate.refs--
	if gate.refs == 0 {
		delete(lockGates, key)
	}
	gatesMu.Unlock()
}

// withKeyedDBLock serializes in-process goroutines on key and confines all
// advisory lock directory/file operations under os.OpenRoot(dbDir) while still
// allowing <repo> and <repo>/db themselves to be symlinks.
func withKeyedDBLock(ctx context.Context, key, dbDir, relName string, try bool, action func() error) error {
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	gatesMu.Lock()
	gate := acquireGateLocked(key)
	gatesMu.Unlock()
	defer releaseGateRef(key, gate)
	if try {
		select {
		case gate.busy <- struct{}{}:
		default:
			return svn.ErrFSRepBeingWritten
		}
	} else {
		select {
		case gate.busy <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	defer func() { <-gate.busy }()
	return withDBFileLock(ctx, dbDir, relName, try, action)
}

func withDBFileLock(ctx context.Context, dbDir, relName string, try bool, action func() error) error {
	dbRoot, err := os.OpenRoot(dbDir)
	if try && errors.Is(err, os.ErrNotExist) {
		return svn.ErrFSNoSuchTransaction
	}
	if err != nil {
		return fmt.Errorf("open repository db root: %w", err)
	}
	file, openErr := openRegularDBLockFile(dbRoot, relName, try)
	_ = dbRoot.Close()
	return lockOpenFile(ctx, file, openErr, try, action)
}

func openRegularDBLockFile(dbRoot *os.Root, relName string, try bool) (*os.File, error) {
	if !try {
		if dir := filepath.Dir(relName); dir != "." && dir != "" {
			if mkdirErr := dbRoot.MkdirAll(dir, lockDirPerm); mkdirErr != nil {
				return nil, fmt.Errorf("create repository lock directory: %w", mkdirErr)
			}
		}
	}
	for range 2 {
		lstatInfo, stErr := dbRoot.Lstat(relName)
		if stErr == nil {
			f, retry, openErr := openExistingDBLockInRoot(dbRoot, relName, lstatInfo, try)
			if !retry {
				return f, openErr
			}
			continue
		}
		if !errors.Is(stErr, os.ErrNotExist) || try {
			return nil, fmt.Errorf("stat %s: %w", relName, stErr)
		}
		f, retry, createErr := createExclusiveDBLockInRoot(dbRoot, relName)
		if !retry {
			return f, createErr
		}
	}
	return nil, svn.NewError(svn.ErrFSCorrupt, "concurrent replacement of "+relName)
}

func createExclusiveDBLockInRoot(dbRoot *os.Root, relName string) (*os.File, bool, error) {
	f, createErr := dbRoot.OpenFile(relName, os.O_RDWR|os.O_CREATE|os.O_EXCL|openRevFileFlags, lockFilePerm)
	if errors.Is(createErr, os.ErrExist) {
		return nil, true, nil
	}
	if createErr != nil {
		return nil, false, fmt.Errorf("create %s: %w", relName, createErr)
	}
	if _, statErr := statRegularMetadataHandle(f); statErr != nil {
		if errors.Is(statErr, errNotRegularMetadataFile) {
			return nil, false, svn.NewError(svn.ErrFSCorrupt, "repository lock file "+relName+" is not a regular file")
		}
		return nil, false, fmt.Errorf("stat %s: %w", relName, statErr)
	}
	return f, false, nil
}

func openExistingDBLockInRoot(dbRoot *os.Root, relName string, lstatInfo os.FileInfo, try bool) (*os.File, bool, error) {
	if lstatInfo.Mode()&os.ModeSymlink != 0 || !lstatInfo.Mode().IsRegular() {
		return nil, false, svn.NewError(svn.ErrFSCorrupt, "repository lock file "+relName+" is not a regular file")
	}
	f, err := dbRoot.OpenFile(relName, os.O_RDWR|openRevFileFlags, 0)
	if errors.Is(err, os.ErrNotExist) {
		if try {
			return nil, false, fmt.Errorf("open %s: %w", relName, err)
		}
		return nil, true, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("open %s: %w", relName, err)
	}
	fInfo, statErr := statRegularMetadataHandle(f)
	if statErr != nil {
		if errors.Is(statErr, errNotRegularMetadataFile) {
			return nil, false, svn.NewError(svn.ErrFSCorrupt, "repository lock file "+relName+" is not a regular file")
		}
		return nil, false, fmt.Errorf("stat %s: %w", relName, statErr)
	}
	if !os.SameFile(lstatInfo, fInfo) {
		_ = f.Close()
		return nil, false, svn.NewError(svn.ErrFSCorrupt, "repository lock file "+relName+" is not a regular file")
	}
	return f, false, nil
}

func lockOpenFile(ctx context.Context, file *os.File, openErr error, try bool, action func() error) (err error) {
	if try && errors.Is(openErr, os.ErrNotExist) {
		return svn.ErrFSNoSuchTransaction
	}
	if errors.Is(openErr, svn.ErrFSCorrupt) {
		return openErr
	}
	if openErr != nil {
		return fmt.Errorf("open repository lock: %w", openErr)
	}
	if _, statErr := statRegularMetadataHandle(file); statErr != nil {
		if errors.Is(statErr, errNotRegularMetadataFile) {
			return svn.NewError(svn.ErrFSCorrupt, "repository lock file is not a regular file")
		}
		return fmt.Errorf("stat repository lock: %w", statErr)
	}
	defer func() {
		if closeErr := file.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("close repository lock: %w", closeErr)
		}
	}()
	if err = acquireFileLock(ctx, file, try); err != nil {
		return err
	}
	defer func() {
		if unlockErr := unlockFile(file); err == nil {
			err = unlockErr
		}
	}()
	if err = ctx.Err(); err != nil {
		return err
	}
	return action()
}

func acquireFileLock(ctx context.Context, file *os.File, try bool) error {
	if try {
		err := tryLockFile(file)
		if lockBusy(err) {
			return svn.ErrFSRepBeingWritten
		}
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// When the context cannot be canceled, block in the kernel without polling.
	if ctx.Done() == nil {
		return lockFile(file)
	}
	err := tryLockFile(file)
	if err == nil || !lockBusy(err) {
		return err
	}
	return pollFileLock(ctx, file)
}

func pollFileLock(ctx context.Context, file *os.File) error {
	delay := initialLockPoll
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
		err := tryLockFile(file)
		if err == nil || !lockBusy(err) {
			return err
		}
		delay = min(delay*2, maxLockPoll)
		timer.Reset(delay)
	}
}
