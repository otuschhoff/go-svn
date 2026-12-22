package fsfs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"

	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/svn"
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
	// UUID changes must not split the gate for an open repository.
	key := filesystem.instanceID
	if key == "" {
		var err error
		key, err = filepath.Abs(filesystem.path)
		if err == nil {
			key, err = filepath.EvalSymlinks(key)
		}
		if err != nil {
			return errctx.Wrap("resolve repository lock key", err)
		}
	}
	key += ":" + base
	return withKeyedLock(ctx, key, filepath.Join(filesystem.path, "db", base), try, action)
}

func withWriteLock(ctx context.Context, name string, action func() error) error {
	key, err := filepath.Abs(name)
	if err != nil {
		return errctx.Wrap("resolve write lock path", err)
	}
	return withKeyedLock(ctx, key, name, false, action)
}

func withKeyedLock(ctx context.Context, key, name string, try bool, action func() error) error {
	if err := ctx.Err(); err != nil {
		return errctx.Wrap("enter lock gate", err)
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
			return errctx.Wrap("wait for lock gate", ctx.Err())
		}
	}
	defer func() { <-gate.busy }()
	return withFileLock(ctx, name, try, action)
}

func withFileLock(ctx context.Context, name string, try bool, action func() error) error {
	flags := os.O_RDWR
	if !try {
		flags |= os.O_CREATE
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil { //nolint:gosec // FSFS repository directories use 0755 subject to umask.
			return errctx.Wrap("create repository lock directory", err)
		}
	}
	file, err := os.OpenFile(name, flags, 0o666) //nolint:gosec // Repository-internal lock file shared with native SVN writers.
	if try && errors.Is(err, os.ErrNotExist) {
		return svn.ErrFSNoSuchTransaction
	}
	if err != nil {
		return errctx.Wrap("open repository lock file", err)
	}
	defer file.Close()
	if try {
		err = tryLockFile(file)
		if err != nil && lockBusy(err) {
			return svn.ErrFSRepBeingWritten
		}
	} else {
		err = lockFile(file)
	}
	if err != nil {
		return err
	}
	// Closing the file also releases the lock; preserve the action's result.
	defer func() { _ = unlockFile(file) }()
	if err := ctx.Err(); err != nil {
		return errctx.Wrap("acquire repository lock", err)
	}
	return action()
}
