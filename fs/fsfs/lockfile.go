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
	key, gate, err := registerWriteLockGate(name)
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
	// Re-verify under gate.busy that name still resolves to key before opening
	// a descriptor so an unlinked/recreated lock file retries on the
	// replacement inode's gate without touching an active F_SETLK fd.
	curKey, statErr := physicalLockIdentity(name)
	if statErr != nil || curKey != key {
		return true, nil
	}
	return false, withFileLock(ctx, name, false, action)
}

// registerWriteLockGate holds gatesMu across O_CREATE|O_EXCL creation, close,
// identity lookup, and gate ref registration so no sibling goroutine can
// acquire the gate or place an F_SETLK lock before the creation fd is closed.
func registerWriteLockGate(name string) (string, *lockGate, error) {
	gatesMu.Lock()
	defer gatesMu.Unlock()
	key, err := physicalLockIdentity(name)
	if errors.Is(err, os.ErrNotExist) {
		if createErr := createLockFileIfMissing(name); createErr != nil {
			return "", nil, createErr
		}
		key, err = physicalLockIdentity(name)
	}
	if err != nil {
		return "", nil, fmt.Errorf("resolve write lock key %q: %w", name, err)
	}
	return key, acquireGateLocked(key), nil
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
	if mkdirErr := os.MkdirAll(filepath.Dir(name), lockDirPerm); mkdirErr != nil {
		return fmt.Errorf("create repository lock directory: %w", mkdirErr)
	}
	f, createErr := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, lockFilePerm) //nolint:gosec // repository-internal advisory lock file
	if errors.Is(createErr, os.ErrExist) {
		return nil
	}
	if createErr != nil {
		return fmt.Errorf("create repository lock: %w", createErr)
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
	flags := os.O_RDWR
	if !try {
		flags |= os.O_CREATE
		if dir := filepath.Dir(relName); dir != "." && dir != "" {
			if mkdirErr := dbRoot.MkdirAll(dir, lockDirPerm); mkdirErr != nil {
				_ = dbRoot.Close()
				return fmt.Errorf("create repository lock directory: %w", mkdirErr)
			}
		}
	}
	file, openErr := dbRoot.OpenFile(relName, flags, lockFilePerm)
	_ = dbRoot.Close()
	return lockOpenFile(ctx, file, openErr, try, action)
}

func withFileLock(ctx context.Context, name string, try bool, action func() error) error {
	flags := os.O_RDWR
	if !try {
		flags |= os.O_CREATE
		if mkdirErr := os.MkdirAll(filepath.Dir(name), lockDirPerm); mkdirErr != nil {
			return fmt.Errorf("create repository lock directory: %w", mkdirErr)
		}
	}
	file, openErr := os.OpenFile(name, flags, lockFilePerm) //nolint:gosec // Repository-internal lock shared with native SVN writers.
	return lockOpenFile(ctx, file, openErr, try, action)
}

func lockOpenFile(ctx context.Context, file *os.File, openErr error, try bool, action func() error) (err error) {
	if try && errors.Is(openErr, os.ErrNotExist) {
		return svn.ErrFSNoSuchTransaction
	}
	if openErr != nil {
		return fmt.Errorf("open repository lock: %w", openErr)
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
