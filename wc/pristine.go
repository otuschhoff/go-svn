package wc

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

// PristineInfo describes a text base and whether its contents are stored locally.
type PristineInfo struct {
	Checksum svn.Checksum
	MD5      svn.Checksum
	Size     int64
	RefCount int64
	Hydrated bool
}

// Pristine looks up the metadata for a text base by its SHA-1 checksum.
func (db *Database) Pristine(ctx context.Context, checksum svn.Checksum) (*PristineInfo, error) {
	var serialized, md5 string
	info := &PristineInfo{}
	hydrated := "1"
	if db.format == MaxFormat {
		hydrated = "hydrated"
	}
	err := db.sql.QueryRowContext(ctx, "SELECT checksum,md5_checksum,size,refcount,"+hydrated+" FROM PRISTINE WHERE checksum=?", checksum.Serialize()).Scan(&serialized, &md5, &info.Size, &info.RefCount, &info.Hydrated)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("%w: pristine %s", svn.ErrWCPathNotFound, checksum.Hex())
	}
	if err != nil {
		return nil, errctx.Wrap("read pristine metadata", err)
	}
	var parseErr error
	info.Checksum, parseErr = svn.ParseChecksum(serialized)
	if parseErr == nil {
		info.MD5, parseErr = svn.ParseChecksum(md5)
	}
	if parseErr != nil {
		return nil, fmt.Errorf("%w: %w", svn.ErrWCCorrupt, parseErr)
	}
	return info, nil
}

type pristineReader interface {
	io.ReadSeekCloser
	io.ReaderAt
}
type memoryBase struct{ *bytes.Reader }

func (memoryBase) Close() error { return nil }

// OpenPristine opens a text base, reconstructing an optional base if necessary.
// The caller must close the returned reader.
func (db *Database) OpenPristine(ctx context.Context, checksum svn.Checksum) (io.ReadCloser, error) {
	return db.openPristine(ctx, checksum)
}

func (db *Database) openPristine(ctx context.Context, checksum svn.Checksum) (pristineReader, error) { //nolint:ireturn // Delta application needs random access to both on-disk and in-memory bases.
	if checksum.Kind != svn.ChecksumSHA1 || len(checksum.Digest) != 20 {
		return nil, fmt.Errorf("%w: pristine key must be SHA-1", svn.ErrBadChecksumKind)
	}
	info, err := db.Pristine(ctx, checksum)
	if err != nil {
		return nil, err
	}
	if db.optional && !info.Hydrated {
		data, baseErr := db.optionalBase(ctx, checksum)
		if baseErr != nil {
			return nil, baseErr
		}
		return memoryBase{bytes.NewReader(data)}, nil
	}
	hexValue := checksum.Hex()
	file, err := os.Open(filepath.Join(db.wcRoot, ".svn", "pristine", hexValue[:2], hexValue+".svn-base")) //nolint:gosec // Both path components come from the validated SHA-1 hex digest.
	if err != nil {
		return nil, fmt.Errorf("%w: pristine %s: %w", svn.ErrWCCorruptTextBase, hexValue, err)
	}
	return file, nil
}

// libsvn_wc/textbase.c: an unmodified working file is itself a text base.
func (db *Database) optionalBase(ctx context.Context, sum svn.Checksum) ([]byte, error) {
	var rel, root, uuid, name string
	var rev svn.Revnum
	err := db.sql.QueryRowContext(ctx, `SELECT n.local_relpath,r.root,r.uuid,n.repos_path,n.revision FROM NODES n JOIN REPOSITORY r ON r.id=n.repos_id WHERE n.wc_id=? AND n.checksum=? AND n.revision IS NOT NULL ORDER BY n.op_depth LIMIT 1`, db.wcID, sum.Serialize()).Scan(&rel, &root, &uuid, &name, &rev)
	if err != nil {
		return nil, errctx.Wrap("locate optional text base", err)
	}
	if rel == "" || !svnpath.RelpathIsCanonical(rel) || !svnpath.RelpathIsCanonical(name) || !rev.IsValid() {
		return nil, svn.ErrWCCorrupt
	}
	local, err := db.resolveWorkPath(rel)
	if err != nil {
		return nil, err
	}
	if data, ok := db.workingBase(ctx, local, sum); ok {
		return data, nil
	}
	session, _, err := ra.Open(ctx, root, db.callbacks)
	if err != nil {
		return nil, errctx.Wrap("open text base repository", err)
	}
	defer func() { _ = session.Close() }()
	id, err := session.UUID(ctx)
	if err != nil {
		return nil, errctx.Wrap("read text base repository UUID", err)
	}
	if id != uuid {
		return nil, svn.ErrRAUUIDMismatch
	}
	var b bytes.Buffer
	if _, _, err = session.GetFile(ctx, name, rev, &b, false); err != nil {
		return nil, errctx.Wrap("fetch optional text base", err)
	}
	if !sum.Equal(svn.Sum(svn.ChecksumSHA1, b.Bytes())) {
		return nil, svn.ErrChecksumMismatch
	}
	if db.writable {
		if _, err = db.installPristineBytes(ctx, b.Bytes()); err != nil {
			return nil, err
		}
	}
	return b.Bytes(), nil
}

// Fall back to the repository when the working file is missing, unreadable or modified.
func (db *Database) workingBase(ctx context.Context, local string, sum svn.Checksum) ([]byte, bool) {
	info, err := db.Info(ctx, local)
	if err != nil {
		return nil, false
	}
	stat, err := os.Lstat(info.Path)
	if err != nil {
		return nil, false
	}
	specialLink := stat.Mode()&os.ModeSymlink != 0 && len(info.WorkingProperties[props.Special]) != 0
	if !stat.Mode().IsRegular() && !specialLink {
		return nil, false
	}
	f, err := openWorkingContents(info)
	if err != nil {
		return nil, false
	}
	data, err := canonicalWorking(info, f)
	_ = f.Close()
	return data, err == nil && sum.Equal(svn.Sum(svn.ChecksumSHA1, data))
}

// Keep shadowed and modified bases pinned, including shared checksums.
// Never evict an install source while work is still queued.
func (db *Database) syncPristines(ctx context.Context) error {
	if !db.optional {
		return nil
	}
	refs, err := db.pristineRefs(ctx)
	if err != nil {
		return err
	}
	tx, err := db.sql.BeginTx(ctx, nil)
	if err != nil {
		return errctx.Wrap("begin pristine sync", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, r := range refs {
		q := "DELETE FROM TEXTBASE_REFS WHERE wc_id=? AND local_relpath=? AND op_depth=?"
		if r.keep {
			q = "INSERT OR IGNORE INTO TEXTBASE_REFS VALUES(?,?,?)"
		}
		if _, err = tx.ExecContext(ctx, q, db.wcID, r.rel, r.depth); err != nil {
			return errctx.Wrap("update pristine reference", err)
		}
	}
	paths, err := db.evictPristines(ctx, tx)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return errctx.Wrap("commit pristine sync", err)
	}
	for _, p := range paths {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return errctx.Wrap("remove evicted pristine", err)
		}
	}
	return nil
}

type pristineRef struct {
	rel   string
	depth int
	top   int
	keep  bool
}

func (db *Database) pristineRefs(ctx context.Context) ([]pristineRef, error) {
	rows, err := db.sql.QueryContext(ctx, `SELECT n.local_relpath,n.op_depth,c.op_depth FROM NODES n JOIN NODES_CURRENT c USING(wc_id,local_relpath) JOIN PRISTINE p ON p.checksum=n.checksum WHERE n.wc_id=? AND p.hydrated=1`, db.wcID)
	if err != nil {
		return nil, errctx.Wrap("list hydrated pristine references", err)
	}
	defer func() { _ = rows.Close() }()
	var refs []pristineRef
	for rows.Next() {
		var r pristineRef
		if err = rows.Scan(&r.rel, &r.depth, &r.top); err != nil {
			return nil, errctx.Wrap("read pristine reference", err)
		}
		refs = append(refs, r)
	}
	if err = rows.Close(); err != nil {
		return nil, errctx.Wrap("close pristine reference query", err)
	}
	if err = rows.Err(); err != nil {
		return nil, errctx.Wrap("iterate pristine references", err)
	}
	for i, r := range refs {
		refs[i].keep, err = db.keepPristine(ctx, r)
		if err != nil {
			return nil, err
		}
	}
	return refs, nil
}

func (db *Database) keepPristine(ctx context.Context, r pristineRef) (bool, error) {
	if !svnpath.RelpathIsCanonical(r.rel) {
		return false, svn.ErrWCCorrupt
	}
	if r.depth < r.top {
		return true, nil
	}
	name, err := db.resolveWorkPath(r.rel)
	if err != nil {
		return false, err
	}
	info, err := db.Info(ctx, name)
	if err != nil {
		return false, err
	}
	status, err := db.filesystemStatus(ctx, info)
	return status != StatusNormal, err
}

func (db *Database) evictPristines(ctx context.Context, tx *sql.Tx) ([]string, error) {
	var paths []string
	evicted, err := tx.QueryContext(ctx, `UPDATE PRISTINE SET hydrated=0
 WHERE hydrated=1 AND NOT EXISTS(SELECT 1 FROM WORK_QUEUE)
 AND checksum NOT IN (SELECT n.checksum FROM TEXTBASE_REFS t JOIN NODES n USING(wc_id,local_relpath,op_depth) WHERE n.checksum IS NOT NULL)
 RETURNING checksum`)
	if err != nil {
		return nil, errctx.Wrap("evict unpinned pristines", err)
	}
	defer func() { _ = evicted.Close() }()
	for evicted.Next() {
		var key string
		if err := evicted.Scan(&key); err != nil {
			return nil, errctx.Wrap("read evicted pristine checksum", err)
		}
		sum, err := svn.ParseChecksum(key)
		if err != nil || sum.Kind != svn.ChecksumSHA1 {
			return nil, svn.ErrWCCorrupt
		}
		hexValue := sum.Hex()
		paths = append(paths, filepath.Join(db.wcRoot, ".svn", "pristine", hexValue[:2], hexValue+".svn-base"))
	}
	if err := evicted.Err(); err != nil {
		return nil, errctx.Wrap("iterate evicted pristines", err)
	}
	return paths, nil
}
