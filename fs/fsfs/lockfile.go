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
	target := filepath.Join(filesystem.path, "db", base)
	key, err := lockTargetKey(target, try)
	if err != nil {
		return err
	}
	return withKeyedLock(ctx, key, target, try, action)
}

func withWriteLock(ctx context.Context, name string, action func() error) error {
	key, err := lockTargetKey(name, false)
	if err != nil {
		return err
	}
	return withKeyedLock(ctx, key, name, false, action)
}

// lockTargetKey resolves the physical identity (device+inode on Unix,
// volume+file-index on Windows) of the lock file without opening/closing an
// existing descriptor on POSIX (which would drop process-owned F_SETLK locks).
// When !try and the lock file does not yet exist, O_CREATE|O_EXCL materializes
// the brand-new inode safely because no lock can exist on a file prior to its
// creation, and EEXIST fails in the kernel without opening a descriptor.
func lockTargetKey(name string, try bool) (string, error) {
	if key, err := physicalLockIdentity(name); err == nil {
		return key, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("resolve repository lock key %q: %w", name, err)
	}
	if try {
		return "", svn.ErrFSNoSuchTransaction
	}
	if mkdirErr := os.MkdirAll(filepath.Dir(name), lockDirPerm); mkdirErr != nil {
		return "", fmt.Errorf("create repository lock directory: %w", mkdirErr)
	}
	f, createErr := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, lockFilePerm) //nolint:gosec // repository-internal advisory lock file
	if createErr == nil {
		if closeErr := f.Close(); closeErr != nil {
			return "", fmt.Errorf("close newly created lock file: %w", closeErr)
		}
	} else if !errors.Is(createErr, os.ErrExist) {
		return "", fmt.Errorf("create repository lock: %w", createErr)
	}
	key, err := physicalLockIdentity(name)
	if err != nil {
		return "", fmt.Errorf("resolve repository lock key %q: %w", name, err)
	}
	return key, nil
}

func withKeyedLock(ctx context.Context, key, name string, try bool, action func() error) error {
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	gatesMu.Lock()
	gate := lockGates[key]
	if gate == nil {
		gate = &lockGate{busy: make(chan struct{}, 1)}
		lockGates[key] = gate
	}
	gate.refs++
	gatesMu.Unlock()
	defer func() {
		gatesMu.Lock()
		gate.refs--
		if gate.refs == 0 {
			delete(lockGates, key)
		}
		gatesMu.Unlock()
	}()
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
	return withFileLock(ctx, name, try, action)
}

func withFileLock(ctx context.Context, name string, try bool, action func() error) (err error) {
	flags := os.O_RDWR
	if !try {
		flags |= os.O_CREATE
		if mkdirErr := os.MkdirAll(filepath.Dir(name), lockDirPerm); mkdirErr != nil {
			return fmt.Errorf("create repository lock directory: %w", mkdirErr)
		}
	}
	file, err := os.OpenFile(name, flags, lockFilePerm) //nolint:gosec // Repository-internal lock shared with native SVN writers.
	if try && errors.Is(err, os.ErrNotExist) {
		return svn.ErrFSNoSuchTransaction
	}
	if err != nil {
		return fmt.Errorf("open repository lock: %w", err)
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
