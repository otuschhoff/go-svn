package wc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	"github.com/otuschhoff/go-svn/svn/skel"
)

type reportNode struct {
	row  *nodeRow
	lock string
}

func (database *Database) Crawl(ctx context.Context, targetPath string, depth svn.Depth, reporter ra.Reporter) error {
	return database.crawl(ctx, targetPath, depth, reporter, nil)
}

func (database *Database) crawl(ctx context.Context, targetPath string, depth svn.Depth, reporter ra.Reporter, update *UpdateOptions) (resultErr error) {
	target, err := database.localRelpath(targetPath)
	if err != nil {
		return err
	}
	defer func() {
		if resultErr != nil {
			_ = reporter.AbortReport(ctx)
		}
	}()
	// Reports are depth first: A/child must precede siblings such as A-copy.
	rows, err := database.sql.QueryContext(ctx, `SELECT `+nodeColumns+` FROM NODES_BASE WHERE wc_id = ? ORDER BY replace(local_relpath,'/',char(0))`, database.wcID)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	var nodes []reportNode
	for rows.Next() {
		row := &nodeRow{}
		if err := rows.Scan(&row.relpath, &row.opDepth, &row.reposID, &row.reposPath, &row.revision, &row.presence, &row.movedHere, &row.movedTo, &row.kind, &row.properties, &row.depth, &row.checksum, &row.symlinkTarget, &row.changedRevision, &row.changedDate, &row.changedAuthor, &row.translatedSize, &row.lastModified, &row.fileExternal); err != nil {
			return err
		}
		if row.fileExternal && row.relpath != target {
			continue
		}
		if !withinDepth(target, row.relpath, depth, row.kind != svn.NodeDir.String()) {
			continue
		}
		nodes = append(nodes, reportNode{row: row})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for index := range nodes {
		if update != nil {
			if restoreMissingErr := database.restoreMissing(ctx, nodes[index].row, update); restoreMissingErr != nil {
				return restoreMissingErr
			}
		}
		err := database.sql.QueryRowContext(ctx, `SELECT lock_token FROM LOCK WHERE repos_id = ? AND repos_relpath = ?`, nodes[index].row.reposID, nodes[index].row.reposPath).Scan(&nodes[index].lock)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
	}
	// Matches libsvn_wc/adm_crawler.c: svn_wc_crawl_revisions6 always starts
	// with set_path, even when the target is absent or linked.
	if len(nodes) == 0 || nodes[0].row.relpath != target ||
		(nodes[0].row.presence != string(PresenceNormal) && nodes[0].row.presence != string(PresenceIncomplete)) {
		if depth == svn.DepthUnknown {
			depth = svn.DepthInfinity
		}
		if err := reporter.SetPath(ctx, "", 0, depth, false, ""); err != nil {
			return err
		}
		if err := reporter.DeletePath(ctx, ""); err != nil {
			return err
		}
		return reporter.FinishReport(ctx)
	}
	depths := make(map[string]svn.Depth, len(nodes))
	revisions := make(map[string]svn.Revnum, len(nodes))
	for index, item := range nodes {
		row := item.row
		reportPath := strings.TrimPrefix(strings.TrimPrefix(row.relpath, target), "/")
		nodeDepth := svn.DepthInfinity
		if row.depth != "" {
			nodeDepth, err = svn.ParseDepth(row.depth)
			if err != nil {
				return err
			}
		}
		if row.presence == string(PresenceNotPresent) || row.presence == string(PresenceServerExcluded) || row.presence == string(PresenceExcluded) && update != nil && update.SetDepth != nil {
			if err := reporter.DeletePath(ctx, reportPath); err != nil {
				return err
			}
			continue
		}
		if row.presence == string(PresenceExcluded) {
			if err := reporter.SetPath(ctx, reportPath, nodes[0].row.revision, svn.DepthExclude, false, ""); err != nil {
				return err
			}
			continue
		}
		parent := path.Dir(row.relpath)
		if parent == "." {
			parent = ""
		}
		depths[row.relpath] = nodeDepth
		// A start-empty report must explicitly describe already populated children.
		if row.presence == string(PresenceIncomplete) {
			depths[row.relpath] = svn.DepthEmpty
		}
		parentReposPath := parentRepositoryPath(nodes, parent)
		if row.relpath != "" && parentReposPath == "" {
			if err := database.sql.QueryRowContext(ctx, `SELECT repos_path FROM NODES_BASE WHERE wc_id=? AND local_relpath=?`, database.wcID, parent).Scan(&parentReposPath); err != nil {
				return err
			}
		}
		expectedReposPath := path.Join(parentReposPath, path.Base(row.relpath))
		switched := row.relpath != "" && expectedReposPath != row.reposPath
		if index == 0 {
			if err := reporter.SetPath(ctx, "", row.revision, nodeDepth, row.presence == string(PresenceIncomplete), ""); err != nil {
				return err
			}
			revisions[row.relpath] = row.revision
			if row.kind == svn.NodeDir.String() || !switched && item.lock == "" {
				continue
			}
		}
		parentRevision, parentKnown := revisions[parent]
		// adm_crawler.c: explicitly report children beyond their parent's ambient depth.
		sparse := depths[parent] == svn.DepthEmpty || row.kind == "dir" && (depths[parent] == svn.DepthFiles || depths[parent] == svn.DepthImmediates)
		mustReport := index == 0 || sparse || switched || !parentKnown || row.revision != parentRevision || item.lock != "" || row.presence == string(PresenceIncomplete) || (row.kind == svn.NodeDir.String() && nodeDepth != svn.DepthInfinity)
		if mustReport {
			startEmpty := row.presence == string(PresenceIncomplete)
			if switched {
				url := strings.TrimSuffix(database.repository.Root, "/") + "/" + strings.TrimPrefix(row.reposPath, "/")
				err = reporter.LinkPath(ctx, reportPath, url, row.revision, nodeDepth, startEmpty, item.lock)
			} else {
				err = reporter.SetPath(ctx, reportPath, row.revision, nodeDepth, startEmpty, item.lock)
			}
			if err != nil {
				return err
			}
		}
		revisions[row.relpath] = row.revision
	}
	return reporter.FinishReport(ctx)
}

// libsvn_wc/adm_crawler.c: restore missing BASE nodes before reporting them.
func (db *Database) restoreMissing(ctx context.Context, row *nodeRow, opts *UpdateOptions) error {
	if row.presence != string(PresenceNormal) && row.presence != string(PresenceIncomplete) || row.relpath == "" {
		return nil
	}
	name := filepath.Join(db.wcRoot, filepath.FromSlash(row.relpath))
	if _, err := os.Lstat(name); err == nil || errors.Is(err, syscall.ENOTDIR) {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("check for missing node: %w", err)
	}
	info, err := db.Info(ctx, name)
	if err != nil {
		return err
	}
	if info.OperationDepth != 0 && info.Presence != PresenceIncomplete || info.Conflict != nil && (info.Conflict.Tree || info.Kind != svn.NodeFile || !info.Conflict.Text) {
		return nil
	}
	for p := filepath.Dir(name); p != db.wcRoot; p = filepath.Dir(p) {
		stat, lstatErr := os.Lstat(p)
		if errors.Is(lstatErr, os.ErrNotExist) || errors.Is(lstatErr, syscall.ENOTDIR) {
			return nil
		}
		if lstatErr != nil {
			return fmt.Errorf("check parent before restore: %w", lstatErr)
		}
		if !stat.IsDir() {
			return nil
		}
	}
	switch {
	case info.Kind == svn.NodeDir:
		err = os.Mkdir(name, 0o755) //nolint:gosec // working-copy directory respects user umask
	case info.Checksum != nil:
		err = db.installFile(ctx, row.relpath, "", opts.UseCommitTimes, true)
	default:
		return nil
	}
	if c := info.Conflict; err == nil && c != nil {
		if !c.Property {
			err = db.Resolve(ctx, name)
		} else {
			// Removing the victim resolves text, but not a simultaneous property conflict.
			if c.Data == nil || len(c.Data.Children) != 2 {
				return svn.ErrWCCorrupt
			}
			records := c.Data.Children[1]
			records.Children = slices.DeleteFunc(records.Children, func(n *skel.Node) bool { return len(n.Children) > 0 && string(n.Children[0].Atom) == "text" })
			data, e := c.Data.MarshalBinary()
			if e != nil {
				return e
			}
			for _, marker := range []string{c.WorkingPath, c.OldPath, c.NewPath} {
				if marker == "" {
					continue
				}
				if filepath.Dir(marker) != filepath.Dir(name) || !strings.HasPrefix(marker, name+".") {
					return svn.ErrWCCorrupt
				}
				if e := os.Remove(marker); e != nil && !errors.Is(e, os.ErrNotExist) {
					return e
				}
			}
			_, err = db.sql.ExecContext(ctx, "UPDATE ACTUAL_NODE SET conflict_data=? WHERE wc_id=? AND local_relpath=?", data, db.wcID, row.relpath)
		}
	}
	if err == nil && opts.Notify != nil {
		opts.Notify(notify.Notify{Action: notify.ActionRestore, Path: name, Kind: info.Kind})
	}
	return err
}

func parentRepositoryPath(nodes []reportNode, relpath string) string {
	for _, item := range nodes {
		if item.row.relpath == relpath {
			return item.row.reposPath
		}
	}
	return ""
}
