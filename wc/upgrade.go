package wc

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

	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/skel"
)

func checkoutFormat(format int, store *bool) (int, error) {
	if store != nil && !*store {
		if format == 0 {
			return MaxFormat, nil
		}
		if format != MaxFormat {
			return 0, errctx.Wrap("validate checkout format", svn.NewError(svn.ErrWCUnsupportedFormat, fmt.Sprintf("Working copy format %d does not support the requested capabilities", format)))
		}
	}
	if format == 0 {
		return CurrentFormat, nil
	}
	if format != MaxFormat && format != CurrentFormat {
		return 0, svn.ErrWCUnsupportedFormat
	}
	return format, nil
}

func entriesFormat(root string) (int, error) {
	path := filepath.Join(root, ".svn", "entries")
	stat, err := os.Lstat(path)
	if err != nil {
		return 0, errctx.Wrap("inspect legacy entries", err)
	}
	if !stat.Mode().IsRegular() {
		return 0, svn.ErrWCCorrupt
	}
	f, err := os.Open(path) //nolint:gosec // Fixed .svn/entries path under the requested WC; Lstat rejects non-regular entries.
	if err != nil {
		return 0, errctx.Wrap("open legacy entries", err)
	}
	defer f.Close()
	var b [16]byte
	n, err := f.Read(b[:])
	if err != nil {
		return 0, errctx.Wrap("read entries format", err)
	}
	line, _, _ := strings.Cut(string(b[:n]), "\n")
	if strings.HasPrefix(line, "<?xml") {
		return 4, nil
	}
	format, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		return 0, svn.ErrWCCorrupt
	}
	return format, nil
}

// Upgrade migrates a working copy root; zero selects the default without downgrading.
func Upgrade(ctx context.Context, target string, format int, cb *ra.Callbacks, notify func(string, bool)) error {
	root, err := filepath.Abs(target)
	if err != nil {
		return errctx.Wrap("resolve upgrade target", err)
	}
	if format != 0 && format != CurrentFormat && format != MaxFormat {
		return svn.ErrWCUnsupportedFormat
	}
	legacy, err := checkUpgradeRoot(root)
	if err != nil {
		return err
	}
	if legacy {
		err = upgradeEntries(ctx, root, format, cb, notify)
	} else {
		err = upgradeRoot(ctx, target, root, format, notify)
	}
	if err != nil {
		return err
	}
	db, err := Open(ctx, root, Options{Writable: true})
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	if db.RootPath() != root {
		return svn.ErrWCCorrupt
	}
	return db.upgradeExternals(ctx, format, cb, notify, legacy)
}

// checkUpgradeRoot distinguishes per-directory entries from a wc.db root.
func checkUpgradeRoot(root string) (bool, error) {
	admin := filepath.Join(root, ".svn")
	stat, err := os.Lstat(admin)
	if err != nil {
		return false, errctx.Wrap("validate upgrade target", svn.NewError(svn.ErrWCInvalidOpOnCwd, fmt.Sprintf("Can't upgrade '%s' as it is not a working copy root", root)))
	}
	if !stat.IsDir() {
		return false, svn.ErrWCObstructedUpdate
	}
	stat, err = os.Lstat(filepath.Join(admin, "wc.db"))
	if err == nil {
		if !stat.Mode().IsRegular() {
			return false, svn.ErrWCObstructedUpdate
		}
		return false, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return false, errctx.Wrap("inspect working copy database", err)
	}
	if _, err = os.Stat(filepath.Join(admin, "entries")); err != nil {
		return false, errctx.Wrap("validate upgrade target", svn.NewError(svn.ErrWCInvalidOpOnCwd, fmt.Sprintf("Can't upgrade '%s' as it is not a working copy root", root)))
	}
	return true, nil
}

func (db *Database) upgradeExternals(ctx context.Context, format int, cb *ra.Callbacks, notify func(string, bool), legacy bool) error {
	externals, err := db.Externals(ctx)
	if err != nil {
		return err
	}
	for _, ext := range externals {
		dir, err := db.upgradeExternalPath(ext)
		if err != nil {
			return err
		}
		if dir == "" {
			continue
		}
		if upgradeErr := Upgrade(ctx, dir, format, cb, notify); upgradeErr != nil {
			return upgradeErr
		}
		if legacy && !strings.Contains(ext.DefinitionReposPath, "://") {
			if err := db.verifyUpgradedExternal(ctx, dir, ext); err != nil {
				return err
			}
		}
	}
	return nil
}

// Only checked-out directory externals have their own metadata to upgrade.
func (db *Database) upgradeExternalPath(ext External) (string, error) {
	if ext.Kind != svn.NodeDir {
		return "", nil
	}
	dir, err := db.ExternalPath(ext.LocalPath)
	if err != nil {
		return "", err
	}
	_, err = os.Lstat(filepath.Join(dir, ".svn"))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("stat external .svn %s: %w", dir, err)
	}
	return dir, nil
}

func (db *Database) verifyUpgradedExternal(ctx context.Context, dir string, ext External) error {
	child, err := Open(ctx, dir, Options{})
	if err != nil {
		return err
	}
	info, err := child.Info(ctx, dir)
	_ = child.Close()
	if err != nil {
		return err
	}
	if info.RepositoryPath == ext.DefinitionReposPath && info.RepositoryRoot == db.RepositoryRoot() {
		return nil
	}
	_, err = db.sql.ExecContext(ctx, "UPDATE EXTERNALS SET kind='unknown' WHERE wc_id=? AND local_relpath=?", db.wcID, ext.LocalPath)
	return errctx.Wrap("mark mismatched directory external", err)
}

func upgradeRoot(ctx context.Context, target, root string, format int, notify func(string, bool)) error {
	name := filepath.Join(root, ".svn", "wc.db")
	db, err := sql.Open("sqlite", sqliteDSNForOS(name, "rw", runtime.GOOS))
	if err != nil {
		return errctx.Wrap("open database for upgrade", err)
	}
	defer func() { _ = db.Close() }()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return errctx.Wrap("begin working copy upgrade", err)
	}
	defer func() { _ = tx.Rollback() }()
	var old int
	if err = tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&old); err != nil {
		return errctx.Wrap("read working copy format", err)
	}
	format, err = upgradeFormat(target, root, old, format)
	if err != nil {
		return err
	}
	if err := upgradeSchema(ctx, tx, old, format); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "ANALYZE"); err != nil {
		return errctx.Wrap("analyze working copy database", err)
	}
	if err := tx.Commit(); err != nil {
		return errctx.Wrap("commit working copy upgrade", err)
	}
	if old < 31 {
		migrated, err := Open(ctx, root, Options{Writable: true})
		if err != nil {
			return err
		}
		defer func() { _ = migrated.Close() }()
		if err := migrated.restoreExternals(ctx, root); err != nil {
			return err
		}
	}
	if old != format && notify != nil {
		notify(root, false)
	}
	return nil
}

func upgradeFormat(target, root string, old, format int) (int, error) {
	if old >= 12 && old < 29 {
		step := "use a Subversion 1.7-1.9 client"
		if old < 19 {
			step = "use a format 18 client, then use 'tools/dev/wc-ng/bump-to-19.py'"
		}
		return 0, errctx.Wrap("check upgrade compatibility", svn.NewError(svn.ErrWCUpgradeRequired, fmt.Sprintf("Working copy '%s' is an old development version (format %d); to upgrade it, %s, then use the current client", root, old, step)))
	}
	if old < 29 || old > MaxFormat {
		return 0, formatError(root, old)
	}
	if format == 0 {
		format = max(old, CurrentFormat)
	}
	if old > format {
		return 0, errctx.Wrap("check upgrade compatibility", svn.NewError(svn.ErrWCUnsupportedFormat, fmt.Sprintf("Working copy '%s' is already at version 1.15 (format 32) and cannot be downgraded to version 1.8 (format 31)", target)))
	}
	return format, nil
}

func upgradeSchema(ctx context.Context, tx *sql.Tx, old, format int) error {
	if old == format {
		return nil
	}
	var pending bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM WORK_QUEUE)").Scan(&pending); err != nil {
		return fmt.Errorf("%w: %w", svn.ErrWCUpgradeRequired, err)
	}
	if pending {
		return svn.ErrWCCleanupRequired
	}
	if old == 29 {
		if _, err := tx.ExecContext(ctx, upgrade30); err != nil {
			return errctx.Wrap("upgrade schema to format 30", err)
		}
		if err := upgradeConflicts(ctx, tx); err != nil {
			return err
		}
	}
	if old < 31 {
		if _, err := tx.ExecContext(ctx, upgrade31); err != nil {
			return errctx.Wrap("upgrade schema to format 31", err)
		}
	}
	if format == MaxFormat {
		if _, err := tx.ExecContext(ctx, upgrade32); err != nil {
			return errctx.Wrap("upgrade schema to format 32", err)
		}
	}
	return nil
}

func (db *Database) restoreExternals(ctx context.Context, root string) error {
	externals, err := db.Externals(ctx)
	if err != nil || len(externals) != 0 {
		return err
	}
	if err = db.RefreshExternals(ctx, root); err != nil {
		return err
	}
	_, err = db.sql.ExecContext(ctx, markFileExternals)
	return errctx.Wrap("restore file external registrations", err)
}

const markFileExternals = "UPDATE EXTERNALS SET kind='file' WHERE local_relpath IN(SELECT local_relpath FROM NODES WHERE file_external=1)"

// Apache libsvn_wc/wc-metadata.sql, STMT_UPGRADE_TO_30 and _31.
const upgrade30 = `
CREATE UNIQUE INDEX IF NOT EXISTS I_NODES_MOVED
ON NODES (wc_id, moved_to, op_depth);

CREATE INDEX IF NOT EXISTS I_PRISTINE_MD5 ON PRISTINE (md5_checksum);

UPDATE nodes SET presence = 'server-excluded' WHERE presence = 'absent';
UPDATE nodes SET file_external=1 WHERE file_external IS NOT NULL;

`

const upgrade31 = `
ALTER TABLE NODES ADD COLUMN inherited_props BLOB;

DROP INDEX IF EXISTS I_ACTUAL_CHANGELIST;
DROP INDEX IF EXISTS I_EXTERNALS_PARENT;

DROP INDEX I_NODES_PARENT;
CREATE UNIQUE INDEX I_NODES_PARENT ON NODES (wc_id, parent_relpath,
                                             local_relpath, op_depth);

DROP INDEX I_ACTUAL_PARENT;
CREATE UNIQUE INDEX I_ACTUAL_PARENT ON ACTUAL_NODE (wc_id, parent_relpath,
                                                    local_relpath);

PRAGMA user_version = 31;
UPDATE NODES AS n SET inherited_props=X'2829'
WHERE op_depth=0 AND repos_path!='' AND NOT EXISTS (
 SELECT 1 FROM NODES p WHERE p.wc_id=n.wc_id AND p.local_relpath=n.parent_relpath
 AND p.op_depth=0 AND p.repos_id=n.repos_id AND n.repos_path=
 CASE WHEN p.repos_path='' THEN '' ELSE p.repos_path||'/' END ||
 substr(n.local_relpath, length(p.local_relpath)+CASE WHEN p.local_relpath='' THEN 1 ELSE 2 END));
`

func upgradeConflicts(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT wc_id,local_relpath,ifnull(conflict_old,''),ifnull(conflict_working,''),ifnull(conflict_new,''),ifnull(prop_reject,''),tree_conflict_data FROM actual_node WHERE conflict_old IS NOT NULL OR conflict_working IS NOT NULL OR conflict_new IS NOT NULL OR prop_reject IS NOT NULL OR tree_conflict_data IS NOT NULL`)
	if err != nil {
		return errctx.Wrap("query legacy conflicts", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int
		var rel, old, mine, theirs, reject string
		var tree []byte
		if err := rows.Scan(&id, &rel, &old, &mine, &theirs, &reject, &tree); err != nil {
			return errctx.Wrap("read legacy conflict", err)
		}
		data, err := oldConflict(old, mine, theirs, reject, tree)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE actual_node SET conflict_data=?, conflict_old=NULL,conflict_working=NULL,conflict_new=NULL,prop_reject=NULL,tree_conflict_data=NULL WHERE wc_id=? AND local_relpath=?", data, id, rel); err != nil {
			return errctx.Wrap("migrate legacy conflict", err)
		}
	}
	return errctx.Wrap("iterate legacy conflicts", rows.Err())
}

func oldConflict(old, mine, theirs, reject string, tree []byte) ([]byte, error) {
	atom, list := skel.NewString, skel.NewList
	var records []*skel.Node
	if old != "" || mine != "" || theirs != "" {
		records = append(records, list(atom("text"), list(atom(old), atom(mine), atom(theirs))))
	}
	if reject != "" {
		records = append(records, list(atom("prop"), list(atom(reject)), list(), list(), list(), list()))
	}
	header := list(atom("update"), list(list(), list()))
	if len(tree) > 0 {
		n, err := skel.Parse(tree)
		if err != nil {
			return nil, errctx.Wrap("parse legacy tree conflict", err)
		}
		c := n.Children
		if len(c) != 8 || string(c[0].Atom) != "conflict" {
			return nil, svn.ErrWCCorrupt
		}
		versions := list()
		for _, v := range c[6:] {
			f := v.Children
			if len(f) != 5 {
				return nil, svn.ErrWCCorrupt
			}
			versions.Children = append(versions.Children, list(atom("subversion"), f[1], list(), f[3], f[2], f[4]))
		}
		header = list(c[3], versions)
		records = append(records, list(atom("tree"), list(), c[5], c[4]))
	}
	data, err := list(header, list(records...)).MarshalBinary()
	return data, errctx.Wrap("encode migrated conflict", err)
}
