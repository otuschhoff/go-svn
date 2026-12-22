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

	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

type PristineInfo struct {
	Checksum svn.Checksum
	MD5      svn.Checksum
	Size     int64
	RefCount int64
	Hydrated bool
}

func (database *Database) Pristine(ctx context.Context, checksum svn.Checksum) (*PristineInfo, error) {
	var serialized, md5 string
	info := &PristineInfo{}
	hydrated := "1"
	if database.format == MaxFormat {
		hydrated = "hydrated"
	}
	err := database.sql.QueryRowContext(ctx, "SELECT checksum,md5_checksum,size,refcount,"+hydrated+" FROM PRISTINE WHERE checksum=?", checksum.Serialize()).Scan(&serialized, &md5, &info.Size, &info.RefCount, &info.Hydrated)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("%w: pristine %s", svn.ErrWCPathNotFound, checksum.Hex())
	}
	if err != nil {
		return nil, err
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

func (database *Database) OpenPristine(ctx context.Context, checksum svn.Checksum) (io.ReadCloser, error) {
	return database.openPristine(ctx, checksum)
}

func (database *Database) openPristine(ctx context.Context, checksum svn.Checksum) (pristineReader, error) {
	if checksum.Kind != svn.ChecksumSHA1 || len(checksum.Digest) != 20 {
		return nil, fmt.Errorf("%w: pristine key must be SHA-1", svn.ErrBadChecksumKind)
	}
	info, err := database.Pristine(ctx, checksum)
	if err != nil {
		return nil, err
	}
	if database.optional && !info.Hydrated {
		return database.optionalBase(ctx, checksum)
	}
	hexValue := checksum.Hex()
	file, err := os.Open(filepath.Join(database.wcRoot, ".svn", "pristine", hexValue[:2], hexValue+".svn-base"))
	if err != nil {
		return nil, fmt.Errorf("%w: pristine %s: %w", svn.ErrWCCorruptTextBase, hexValue, err)
	}
	return file, nil
}

// libsvn_wc/textbase.c: an unmodified working file is itself a text base.
func (db *Database) optionalBase(ctx context.Context, sum svn.Checksum) (pristineReader, error) {
	var rel, root, uuid, name string
	var rev svn.Revnum
	err := db.sql.QueryRowContext(ctx, `SELECT n.local_relpath,r.root,r.uuid,n.repos_path,n.revision FROM NODES n JOIN REPOSITORY r ON r.id=n.repos_id WHERE n.wc_id=? AND n.checksum=? AND n.revision IS NOT NULL ORDER BY n.op_depth LIMIT 1`, db.wcID, sum.Serialize()).Scan(&rel, &root, &uuid, &name, &rev)
	if err != nil {
		return nil, err
	}
	if rel == "" || !svnpath.RelpathIsCanonical(rel) || !svnpath.RelpathIsCanonical(name) || !rev.IsValid() {
		return nil, svn.ErrWCCorrupt
	}
	local, err := db.resolveWorkPath(rel)
	if err != nil {
		return nil, err
	}
	info, err := db.Info(ctx, local)
	if err == nil {
		if stat, lstatErr := os.Lstat(info.Path); lstatErr == nil && (stat.Mode().IsRegular() || stat.Mode()&os.ModeSymlink != 0 && len(info.WorkingProperties[props.Special]) != 0) {
			if f, err := openWorkingContents(info); err == nil {
				data, err := canonicalWorking(info, f)
				f.Close()
				if err == nil && sum.Equal(svn.Sum(svn.ChecksumSHA1, data)) {
					return memoryBase{bytes.NewReader(data)}, nil
				}
			}
		}
	}
	session, _, err := ra.Open(ctx, root, db.callbacks)
	if err != nil {
		return nil, err
	}
	defer session.Close()
	id, err := session.UUID(ctx)
	if err != nil {
		return nil, err
	}
	if id != uuid {
		return nil, svn.ErrRAUUIDMismatch
	}
	var b bytes.Buffer
	if _, _, err = session.GetFile(ctx, name, rev, &b, false); err != nil {
		return nil, err
	}
	if !sum.Equal(svn.Sum(svn.ChecksumSHA1, b.Bytes())) {
		return nil, svn.ErrChecksumMismatch
	}
	if db.writable {
		if _, err = db.installPristineBytes(ctx, b.Bytes()); err != nil {
			return nil, err
		}
	}
	return memoryBase{bytes.NewReader(b.Bytes())}, nil
}

// Keep shadowed and modified bases pinned, including shared checksums.
// Never evict an install source while work is still queued.
func (db *Database) syncPristines(ctx context.Context) error {
	if !db.optional {
		return nil
	}
	rows, err := db.sql.QueryContext(ctx, `SELECT n.local_relpath,n.op_depth,c.op_depth FROM NODES n JOIN NODES_CURRENT c USING(wc_id,local_relpath) JOIN PRISTINE p ON p.checksum=n.checksum WHERE n.wc_id=? AND p.hydrated=1`, db.wcID)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	type ref struct {
		rel   string
		depth int
		top   int
		keep  bool
	}
	var refs []ref
	for rows.Next() {
		var r ref
		if err := rows.Scan(&r.rel, &r.depth, &r.top); err != nil {
			rows.Close()
			return err
		}
		refs = append(refs, r)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i, r := range refs {
		if !svnpath.RelpathIsCanonical(r.rel) {
			return svn.ErrWCCorrupt
		}
		keep := r.depth < r.top
		if !keep {
			name, resolveWorkPathErr := db.resolveWorkPath(r.rel)
			if resolveWorkPathErr != nil {
				return resolveWorkPathErr
			}
			info, resolveWorkPathErr := db.Info(ctx, name)
			if resolveWorkPathErr != nil {
				return resolveWorkPathErr
			}
			status, resolveWorkPathErr := db.filesystemStatus(ctx, info)
			if resolveWorkPathErr != nil {
				return resolveWorkPathErr
			}
			keep = status != StatusNormal
		}
		refs[i].keep = keep
	}
	tx, err := db.sql.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, r := range refs {
		q := "DELETE FROM TEXTBASE_REFS WHERE wc_id=? AND local_relpath=? AND op_depth=?"
		if r.keep {
			q = "INSERT OR IGNORE INTO TEXTBASE_REFS VALUES(?,?,?)"
		}
		if _, err := tx.ExecContext(ctx, q, db.wcID, r.rel, r.depth); err != nil {
			return err
		}
	}
	var paths []string
	evicted, err := tx.QueryContext(ctx, `UPDATE PRISTINE SET hydrated=0
 WHERE hydrated=1 AND NOT EXISTS(SELECT 1 FROM WORK_QUEUE)
 AND checksum NOT IN (SELECT n.checksum FROM TEXTBASE_REFS t JOIN NODES n USING(wc_id,local_relpath,op_depth) WHERE n.checksum IS NOT NULL)
 RETURNING checksum`)
	if err != nil {
		return err
	}
	defer func() { _ = evicted.Close() }()
	for evicted.Next() {
		var key string
		if err := evicted.Scan(&key); err != nil {
			return err
		}
		sum, err := svn.ParseChecksum(key)
		if err != nil || sum.Kind != svn.ChecksumSHA1 {
			return svn.ErrWCCorrupt
		}
		paths = append(paths, filepath.Join(db.wcRoot, ".svn", "pristine", sum.Hex()[:2], sum.Hex()+".svn-base"))
	}
	if err := evicted.Err(); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for _, p := range paths {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
