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

// Crawl reports BASE revisions, depths, switches and locks at and below targetPath.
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
	nodes, err := database.readReportNodes(ctx, target, depth)
	if err != nil {
		return err
	}
	if err = database.prepareReportNodes(ctx, nodes, update); err != nil {
		return err
	}
	// libsvn_wc/adm_crawler.c: even an absent target needs an initial set_path.
	if len(nodes) == 0 || nodes[0].row.relpath != target || !nodes[0].row.presentForReport() {
		if depth == svn.DepthUnknown {
			depth = svn.DepthInfinity
		}
		if err = reporter.SetPath(ctx, "", 0, depth, false, ""); err != nil {
			return err
		}
		err = reporter.DeletePath(ctx, "")
	} else {
		err = database.reportNodes(ctx, target, nodes, reporter, update != nil && update.SetDepth != nil)
	}
	if err != nil {
		return err
	}
	return reporter.FinishReport(ctx)
}

func (row *nodeRow) presentForReport() bool {
	return row.presence == string(PresenceNormal) || row.presence == string(PresenceIncomplete)
}

func (database *Database) readReportNodes(ctx context.Context, target string, depth svn.Depth) ([]reportNode, error) {
	// Reports are depth first: A/child must precede siblings such as A-copy.
	rows, err := database.sql.QueryContext(ctx, `SELECT `+nodeColumns+` FROM NODES_BASE WHERE wc_id = ? ORDER BY replace(local_relpath,'/',char(0))`, database.wcID)
	if err != nil {
		return nil, sqlTargetError("query BASE report for", target, err)
	}
	defer func() { _ = rows.Close() }()
	var nodes []reportNode
	for rows.Next() {
		row := &nodeRow{}
		if err = scanNode(rows, row); err != nil {
			return nil, sqlTargetError("scan BASE report for", target, err)
		}
		if row.fileExternal && row.relpath != target {
			continue
		}
		if !withinDepth(target, row.relpath, depth, row.kind != svn.NodeDir.String()) {
			continue
		}
		nodes = append(nodes, reportNode{row: row})
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if err = rows.Close(); err != nil {
		return nil, sqlTargetError("close BASE report for", target, err)
	}
	return nodes, nil
}

func (database *Database) prepareReportNodes(ctx context.Context, nodes []reportNode, update *UpdateOptions) error {
	for index := range nodes {
		item := &nodes[index]
		if update != nil {
			if err := database.restoreMissing(ctx, item.row, update); err != nil {
				return err
			}
		}
		err := database.sql.QueryRowContext(ctx, `SELECT lock_token FROM LOCK WHERE repos_id = ? AND repos_relpath = ?`, item.row.reposID, item.row.reposPath).Scan(&item.lock)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return sqlTargetError("read report lock for", item.row.relpath, err)
		}
	}
	return nil
}

func (row *nodeRow) reportDepth() (svn.Depth, error) {
	if row.depth == "" {
		return svn.DepthInfinity, nil
	}
	return svn.ParseDepth(row.depth)
}

func (database *Database) reportNodes(ctx context.Context, target string, nodes []reportNode, reporter ra.Reporter, setDepth bool) error {
	depths := make(map[string]svn.Depth, len(nodes))
	revisions := make(map[string]svn.Revnum, len(nodes))
	for index, item := range nodes {
		row := item.row
		reportPath := strings.TrimPrefix(strings.TrimPrefix(row.relpath, target), "/")
		nodeDepth, err := row.reportDepth()
		if err != nil {
			return err
		}
		switch {
		case row.presence == string(PresenceNotPresent), row.presence == string(PresenceServerExcluded),
			row.presence == string(PresenceExcluded) && setDepth:
			err = reporter.DeletePath(ctx, reportPath)
		case row.presence == string(PresenceExcluded):
			err = reporter.SetPath(ctx, reportPath, nodes[0].row.revision, svn.DepthExclude, false, "")
		default:
			parent, linkURL, parentErr := database.reportParent(ctx, nodes, row)
			if parentErr != nil {
				return parentErr
			}
			parentRevision, known := revisions[parent]
			explicit := !known || row.revision != parentRevision || item.needsReport(depths[parent], nodeDepth)
			err = item.report(ctx, reporter, reportPath, linkURL, nodeDepth, index == 0, explicit)
			revisions[row.relpath] = row.revision
			depths[row.relpath] = nodeDepth
			// A start-empty report must explicitly describe already populated children.
			if row.presence == string(PresenceIncomplete) {
				depths[row.relpath] = svn.DepthEmpty
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (database *Database) reportParent(ctx context.Context, nodes []reportNode, row *nodeRow) (string, string, error) {
	if row.relpath == "" {
		return "", "", nil
	}
	parent := path.Dir(row.relpath)
	if parent == "." {
		parent = ""
	}
	parentReposPath := parentRepositoryPath(nodes, parent)
	if parentReposPath == "" {
		err := database.sql.QueryRowContext(ctx, `SELECT repos_path FROM NODES_BASE WHERE wc_id=? AND local_relpath=?`, database.wcID, parent).Scan(&parentReposPath)
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", sql.ErrNoRows
		}
		if err != nil {
			return "", "", sqlTargetError("read parent repository path for", row.relpath, err)
		}
	}
	if path.Join(parentReposPath, path.Base(row.relpath)) == row.reposPath {
		return parent, "", nil
	}
	url := strings.TrimSuffix(database.repository.Root, "/") + "/" + strings.TrimPrefix(row.reposPath, "/")
	return parent, url, nil
}

func (item reportNode) needsReport(parentDepth, nodeDepth svn.Depth) bool {
	// adm_crawler.c: explicitly report children beyond their parent's ambient depth.
	dir := item.row.kind == svn.NodeDir.String()
	sparse := parentDepth == svn.DepthEmpty || dir && (parentDepth == svn.DepthFiles || parentDepth == svn.DepthImmediates)
	return sparse || item.lock != "" || item.row.presence == string(PresenceIncomplete) || dir && nodeDepth != svn.DepthInfinity
}

func (item reportNode) report(ctx context.Context, reporter ra.Reporter, name, linkURL string, depth svn.Depth, first, explicit bool) error {
	row := item.row
	startEmpty := row.presence == string(PresenceIncomplete)
	// The initial set_path precedes even a linked or locked file target.
	if first {
		err := reporter.SetPath(ctx, "", row.revision, depth, startEmpty, "")
		if err != nil || row.kind == svn.NodeDir.String() || linkURL == "" && item.lock == "" {
			return err
		}
	}
	if linkURL != "" {
		return reporter.LinkPath(ctx, name, linkURL, row.revision, depth, startEmpty, item.lock)
	}
	if first || explicit {
		return reporter.SetPath(ctx, name, row.revision, depth, startEmpty, item.lock)
	}
	return nil
}

// libsvn_wc/adm_crawler.c: restore missing BASE nodes before reporting them.
func (database *Database) restoreMissing(ctx context.Context, row *nodeRow, opts *UpdateOptions) error {
	if !row.presentForReport() || row.relpath == "" {
		return nil
	}
	name := filepath.Join(database.wcRoot, filepath.FromSlash(row.relpath))
	if _, err := os.Lstat(name); err == nil || errors.Is(err, syscall.ENOTDIR) {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("check for missing node: %w", err)
	}
	info, err := database.Info(ctx, name)
	if err != nil {
		return err
	}
	if info.OperationDepth != 0 && info.Presence != PresenceIncomplete || info.Conflict != nil && (info.Conflict.Tree || info.Kind != svn.NodeFile || !info.Conflict.Text) {
		return nil
	}
	ready, err := database.restoreParentsPresent(name)
	if err != nil || !ready {
		return err
	}
	return database.restoreNode(ctx, row.relpath, info, opts)
}

func (database *Database) restoreParentsPresent(name string) (bool, error) {
	for p := filepath.Dir(name); p != database.wcRoot; p = filepath.Dir(p) {
		stat, err := os.Lstat(p)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("check parent before restore: %w", err)
		}
		if !stat.IsDir() {
			return false, nil
		}
	}
	return true, nil
}

func (database *Database) restoreNode(ctx context.Context, relpath string, info *Info, opts *UpdateOptions) error {
	var err error
	switch {
	case info.Kind == svn.NodeDir:
		err = os.Mkdir(info.Path, workingDirectoryMode)
	case info.Checksum != nil:
		err = database.installFile(ctx, relpath, "", opts.UseCommitTimes, true)
	default:
		return nil
	}
	if err == nil && info.Conflict != nil {
		err = database.resolveRestoredText(ctx, relpath, info)
	}
	if err == nil && opts.Notify != nil {
		opts.Notify(notify.Notify{Action: notify.ActionRestore, Path: info.Path, Kind: info.Kind})
	}
	return err
}

func (database *Database) resolveRestoredText(ctx context.Context, relpath string, info *Info) error {
	c := info.Conflict
	if !c.Property {
		return database.Resolve(ctx, info.Path)
	}
	// Removing the victim resolves text, but not a simultaneous property conflict.
	if c.Data == nil || len(c.Data.Children) != 2 || c.Data.Children[1] == nil {
		return svn.ErrWCCorrupt
	}
	records := c.Data.Children[1]
	records.Children = slices.DeleteFunc(records.Children, func(n *skel.Node) bool {
		return n != nil && len(n.Children) > 0 && skelAtom(n.Children[0]) == conflictKindText
	})
	data, err := c.Data.MarshalBinary()
	if err != nil {
		return err
	}
	// Process markers in order so a later invalid path cannot mask a removal error.
	for _, name := range []string{c.WorkingPath, c.OldPath, c.NewPath} {
		marker := []string{name}
		if err = database.validateConflictMarkers(info, marker); err != nil {
			return err
		}
		if err = removeConflictMarkers(marker); err != nil {
			return err
		}
	}
	_, err = database.sql.ExecContext(ctx, "UPDATE ACTUAL_NODE SET conflict_data=? WHERE wc_id=? AND local_relpath=?", data, database.wcID, relpath)
	if err != nil {
		return sqlTargetError("store remaining property conflict for", relpath, err)
	}
	return nil
}

func parentRepositoryPath(nodes []reportNode, relpath string) string {
	for _, item := range nodes {
		if item.row.relpath == relpath {
			return item.row.reposPath
		}
	}
	return ""
}
