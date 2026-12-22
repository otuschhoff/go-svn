package fsfs

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"

	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/svn"
)

func ensureRepCacheFile(dir, path string) error {
	if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
		return nil
	}
	current, err := os.Stat(filepath.Join(dir, "current"))
	if err != nil {
		return fmt.Errorf("stat current: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, current.Mode().Perm()) //nolint:gosec // repository-internal rep-cache.db path
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("create rep-cache.db: %w", err)
	}
	chmodErr := f.Chmod(current.Mode().Perm())
	closeErr := f.Close()
	if chmodErr != nil {
		return fmt.Errorf("chmod rep-cache.db: %w", chmodErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close rep-cache.db: %w", closeErr)
	}
	return nil
}

func resolveRepCacheDriver(name string) (string, error) {
	if name == "" {
		name = "sqlite"
	}
	if !slices.Contains(sql.Drivers(), name) {
		return "", fmt.Errorf("%w: SQLite driver %q for rep-cache.db is not registered", svn.ErrSQLiteError, name)
	}
	return name, nil
}

// rep-cache.c:123. Caller holds cacheMu through the SQLite operation.
func (fs *FS) openRepCache(ctx context.Context) error {
	if fs.cache != nil {
		return nil
	}
	driver, err := resolveRepCacheDriver(fs.repCacheDriver)
	if err != nil {
		return err
	}
	dir := filepath.Join(fs.path, "db")
	path := filepath.Join(dir, "rep-cache.db")
	if err = ensureRepCacheFile(dir, path); err != nil {
		return err
	}
	name := filepath.ToSlash(path)
	if name[0] != '/' {
		name = "/" + name
	}
	u := url.URL{Scheme: "file", Path: name}
	db, err := sql.Open(driver, u.String())
	if err != nil {
		return errctx.Wrap("open representation cache", err)
	}
	db.SetMaxOpenConns(1)
	// libsvn_subr/sqlite.c: svn_sqlite__open.
	_, err = db.ExecContext(ctx, `PRAGMA busy_timeout=10000; PRAGMA case_sensitive_like=1;
 PRAGMA synchronous=OFF; PRAGMA recursive_triggers=ON; PRAGMA foreign_keys=OFF;
 PRAGMA locking_mode=NORMAL; PRAGMA journal_mode=TRUNCATE; PRAGMA temp_store=MEMORY;`)
	var version int
	if err == nil {
		err = db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version)
	}
	if err == nil && version <= 0 {
		suffix := "; PRAGMA user_version=1;"
		if fs.format.Number >= 8 {
			suffix = " WITHOUT ROWID; PRAGMA user_version=2;"
		}
		_, err = db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS rep_cache (
 hash TEXT NOT NULL PRIMARY KEY, revision INTEGER NOT NULL, offset INTEGER NOT NULL,
 size INTEGER NOT NULL, expanded_size INTEGER NOT NULL)`+suffix)
	}
	if err != nil {
		_ = db.Close()
		return errctx.Wrap("initialize representation cache", err)
	}
	fs.cache = db
	// Older FS callers have no Close method in their interface.
	fs.cacheCleanup = runtime.AddCleanup(fs, func(db *sql.DB) { _ = db.Close() }, db)
	return nil
}

// Close releases the filesystem's lazy representation cache.
func (fs *FS) Close() error {
	fs.cacheMu.Lock()
	defer fs.cacheMu.Unlock()
	return fs.closeRepCache()
}

func (fs *FS) closeRepCache() error {
	if fs.cache == nil {
		return nil
	}
	fs.cacheCleanup.Stop()
	db := fs.cache
	fs.cache = nil
	return errctx.Wrap("close representation cache", db.Close())
}

// Like svn_fs_fs__commit, populate the cache only after publishing current
// and releasing write-lock. A concurrent writer may have won the same hash.
func (t *Transaction) cacheReps(ctx context.Context, reps []*Representation) (err error) {
	fs := t.filesystem
	fs.cacheMu.Lock()
	defer fs.cacheMu.Unlock()
	if openRepCacheErr := fs.openRepCache(ctx); openRepCacheErr != nil {
		return openRepCacheErr
	}
	if len(reps) == 0 {
		return nil
	}
	tx, err := fs.cache.BeginTx(ctx, nil)
	if err != nil {
		return errctx.Wrap("begin representation cache update", err)
	}
	// transaction.c:4008: never reuse a connection after a failed rollback.
	defer func() {
		if rollback := tx.Rollback(); rollback != nil && !errors.Is(rollback, sql.ErrTxDone) {
			err = errors.Join(err, rollback, fs.closeRepCache())
		}
	}()
	stmt, err := tx.PrepareContext(ctx, `INSERT OR IGNORE INTO rep_cache (hash,revision,offset,size,expanded_size) VALUES (?,?,?,?,?)`)
	if err != nil {
		return errctx.Wrap("prepare representation cache insert", err)
	}
	defer func() { _ = stmt.Close() }()
	for _, r := range reps {
		if _, err = stmt.ExecContext(ctx, r.SHA1, r.Revision, r.Item, r.Length, r.ExpandedSize); err != nil {
			return errctx.Wrap("insert cached representation", err)
		}
	}
	if err := tx.Commit(); err != nil {
		// database/sql marks the transaction done even on a failed COMMIT.
		return errors.Join(err, fs.closeRepCache())
	}
	return nil
}

type repCandidate struct {
	rep         *Representation
	offset, end int64  // protorev byte offset, not logical item number
	props       []byte // property containers are still in memory until finalize
}

// transaction.c: get_shared_rep. A failed SQLite lookup is a miss, but a
// successful lookup pointing beyond HEAD is corruption, not a miss.
func (t *Transaction) sharedRep(ctx context.Context, fresh repCandidate, props map[string]repCandidate) (repCandidate, error) {
	hash := fresh.rep.SHA1
	old, ok := props[hash]
	if !ok {
		var err error
		old, err = t.lookupRepCache(ctx, hash, props != nil)
		if err != nil {
			return repCandidate{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return repCandidate{}, errctx.Wrap("look up shared representation", err)
	}
	if old.rep == nil {
		old = t.textReps[hash]
	}
	if old.rep == nil {
		return repCandidate{}, nil
	}
	previous, closeOld, err := t.repReader(ctx, old)
	if err != nil {
		return repCandidate{}, err
	}
	defer closeOld()
	if old.rep.ExpandedSize != fresh.rep.ExpandedSize {
		return repCandidate{}, nil
	}
	current, closeNew, err := t.repReader(ctx, fresh)
	if err != nil {
		return repCandidate{}, err
	}
	defer closeNew()
	if err = compareRepContents(ctx, previous, current, fresh.rep.ExpandedSize, hash); err != nil {
		return repCandidate{}, err
	}
	r := *old.rep
	r.MD5, r.Uniquifier = fresh.rep.MD5, fresh.rep.Uniquifier
	old.rep = &r
	return old, nil
}

func (t *Transaction) lookupRepCache(ctx context.Context, hash string, properties bool) (repCandidate, error) {
	r := &Representation{SHA1: hash}
	fs := t.filesystem
	fs.cacheMu.Lock()
	err := fs.openRepCache(ctx)
	if err == nil {
		err = fs.cache.QueryRowContext(ctx, `SELECT revision,offset,size,expanded_size FROM rep_cache WHERE hash=?`, hash).Scan(&r.Revision, &r.Item, &r.Length, &r.ExpandedSize)
	}
	// Property lookups always run inside Commit, even on a resumed txn.
	if !t.batchReps && !properties {
		_ = fs.closeRepCache()
	}
	fs.cacheMu.Unlock()
	if err != nil {
		return repCandidate{}, nil //nolint:nilerr // FSFS treats SQLite lookup failures as misses and still checks transaction-local reps.
	}
	head, err := fs.YoungestRevision(ctx)
	if err != nil {
		return repCandidate{}, err
	}
	if !r.Revision.IsValid() || r.Revision > head {
		return repCandidate{}, fmt.Errorf("%w: checksum %s in rep-cache is beyond HEAD", svn.ErrFSCorrupt, hash)
	}
	// Legacy PLAIN reps used zero to denote an uncompressed payload.
	if r.ExpandedSize == 0 && hash != "da39a3ee5e6b4b0d3255bfef95601890afd80709" {
		r.ExpandedSize = r.Length
	}
	return repCandidate{rep: r}, nil
}

func compareRepContents(ctx context.Context, previous, current io.Reader, length int64, hash string) error {
	// Compare fulltexts, not just digests: a corrupt cache or a SHA1 collision
	// must never turn into a noderev pointing at different contents.
	var a, b [32768]byte
	for left := length; ; {
		size := min(int64(len(a)), left)
		if size == 0 {
			size = 1
		}
		_, e := io.ReadFull(previous, a[:size])
		_, f := io.ReadFull(current, b[:size])
		if err := ctx.Err(); err != nil {
			return errctx.Wrap("compare representation contents", err)
		}
		if left == 0 && e == io.EOF && f == io.EOF {
			return nil
		}
		if left == 0 || e != nil || f != nil || !bytes.Equal(a[:size], b[:size]) {
			return fmt.Errorf("%w: SHA1 %s matches but contents differ", svn.ErrFSAmbiguousChecksumRep, hash)
		}
		left -= size
	}
}

func (t *Transaction) repReader(ctx context.Context, c repCandidate) (io.Reader, func(), error) {
	if c.props != nil {
		return bytes.NewReader(c.props), func() {}, nil
	}
	var h representationHeader
	var err error
	if c.rep.Revision.IsValid() {
		h, err = t.filesystem.readRepresentation(c.rep)
	} else {
		f, errOpen := os.Open(t.protorevPath())
		if errOpen != nil {
			return nil, nil, errctx.Wrap("open protorevision for comparison", errOpen)
		}
		h, err = headerAt(f, c.offset, c.end, c.rep)
	}
	if err != nil {
		return nil, nil, err
	}
	stream, err := t.filesystem.openStream(ctx, h)
	if err != nil {
		return nil, nil, err
	}
	return stream, stream.close, nil
}
