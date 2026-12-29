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
	// Key by the canonical physical repository directory rather than bare
	// instanceID: cloned repositories (cp -a) share db/uuid's instanceID and
	// must not block one another, while symlink aliases to the same directory
	// must share one gate so POSIX F_SETLK never drops a sibling goroutine's lock.
	repoDir, err := canonicalLockPath(filesystem.path)
	if err != nil {
		return fmt.Errorf("resolve repository lock key: %w", err)
	}
	key := repoDir + ":" + base
	return withKeyedLock(ctx, key, filepath.Join(filesystem.path, "db", base), try, action)
}

func withWriteLock(ctx context.Context, name string, action func() error) error {
	key, err := canonicalLockPath(name)
	if err != nil {
		return fmt.Errorf("resolve write lock path: %w", err)
	}
	return withKeyedLock(ctx, key, name, false, action)
}

func canonicalLockPath(name string) (string, error) {
	abs, err := filepath.Abs(name)
	if err != nil {
		return "", fmt.Errorf("abs %q: %w", name, err)
	}
	if resolved, evalErr := filepath.EvalSymlinks(abs); evalErr == nil {
		return resolved, nil
	}
	if resolvedDir, evalErr := filepath.EvalSymlinks(filepath.Dir(abs)); evalErr == nil {
		return filepath.Join(resolvedDir, filepath.Base(abs)), nil
	}
	return abs, nil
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
