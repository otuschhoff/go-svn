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

	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	"github.com/otuschhoff/go-svn/svn/skel"
)

type reportNode struct {
	row  *nodeRow
	lock string
}

// Crawl reports the BASE revisions, depths, switches and locks below targetPath
// and finishes the report, or aborts it on failure.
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
		if err = reporter.SetPath(ctx, "", 0, depth, false, ""); err == nil {
			err = reporter.DeletePath(ctx, "")
		}
	} else {
		err = database.reportNodes(ctx, target, nodes, reporter, update)
	}
	if err == nil {
		err = reporter.FinishReport(ctx)
	}
	return err //nolint:wrapcheck // Crawl passes through reporter callbacks, including client.Layout visitor errors.
}

func (row *nodeRow) presentForReport() bool {
	return row.presence == string(PresenceNormal) || row.presence == string(PresenceIncomplete)
}

func (database *Database) readReportNodes(ctx context.Context, target string, depth svn.Depth) ([]reportNode, error) {
	// Reports are depth first: A/child must precede siblings such as A-copy.
	rows, err := database.sql.QueryContext(ctx, `SELECT `+nodeColumns+` FROM NODES_BASE WHERE wc_id = ? ORDER BY replace(local_relpath,'/',char(0))`, database.wcID)
	if err != nil {
		return nil, errctx.Wrap("query BASE report nodes", err)
	}
	defer func() { _ = rows.Close() }()
	var nodes []reportNode
	for rows.Next() {
		row := &nodeRow{}
		if scanErr := scanNode(rows, row); scanErr != nil {
			return nil, scanErr
		}
		if row.fileExternal && row.relpath != target {
			continue
		}
		if withinDepth(target, row.relpath, depth, row.kind != svn.NodeDir.String()) {
			nodes = append(nodes, reportNode{row: row})
		}
	}
	if err = rows.Err(); err != nil {
		return nil, errctx.Wrap("iterate BASE report nodes", err)
	}
	return nodes, errctx.Wrap("close BASE report nodes", rows.Close())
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
		if err != nil && err != sql.ErrNoRows {
			return errctx.Wrap("read report lock token", err)
		}
	}
	return nil
}

func (database *Database) reportNodes(ctx context.Context, target string, nodes []reportNode, reporter ra.Reporter, update *UpdateOptions) error {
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
			row.presence == string(PresenceExcluded) && update != nil && update.SetDepth != nil:
			err = reporter.DeletePath(ctx, reportPath)
		case row.presence == string(PresenceExcluded):
			err = reporter.SetPath(ctx, reportPath, nodes[0].row.revision, svn.DepthExclude, false, "")
		default:
			depths[row.relpath] = nodeDepth
			// A start-empty report must explicitly describe already populated children.
			if row.presence == string(PresenceIncomplete) {
				depths[row.relpath] = svn.DepthEmpty
			}
			parent, switched, switchErr := database.reportParent(ctx, nodes, row)
			if switchErr != nil {
				return switchErr
			}
			revision, known := revisions[parent]
			explicit := !known || row.revision != revision || item.needsReport(depths[parent], nodeDepth)
			err = item.report(ctx, reporter, database.repository.Root, reportPath, nodeDepth, index == 0, switched, explicit)
			revisions[row.relpath] = row.revision
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (row *nodeRow) reportDepth() (svn.Depth, error) {
	if row.depth == "" {
		return svn.DepthInfinity, nil
	}
	depth, err := svn.ParseDepth(row.depth)
	return depth, errctx.Wrap("parse BASE report depth", err)
}

func (database *Database) reportParent(ctx context.Context, nodes []reportNode, row *nodeRow) (string, bool, error) {
	if row.relpath == "" {
		return "", false, nil
	}
	parent := path.Dir(row.relpath)
	if parent == "." {
		parent = ""
	}
	parentReposPath := parentRepositoryPath(nodes, parent)
	if parentReposPath == "" {
		if err := database.sql.QueryRowContext(ctx, `SELECT repos_path FROM NODES_BASE WHERE wc_id=? AND local_relpath=?`, database.wcID, parent).Scan(&parentReposPath); err != nil {
			return "", false, errctx.Wrap("read parent repository path", err)
		}
	}
	return parent, path.Join(parentReposPath, path.Base(row.relpath)) != row.reposPath, nil
}

func (item reportNode) needsReport(parentDepth, nodeDepth svn.Depth) bool {
	// adm_crawler.c: explicitly report children beyond their parent's ambient depth.
	dir := item.row.kind == svn.NodeDir.String()
	sparse := parentDepth == svn.DepthEmpty || dir && (parentDepth == svn.DepthFiles || parentDepth == svn.DepthImmediates)
	return sparse || item.lock != "" || item.row.presence == string(PresenceIncomplete) || dir && nodeDepth != svn.DepthInfinity
}

func (item reportNode) report(ctx context.Context, reporter ra.Reporter, root, name string, depth svn.Depth, first, switched, explicit bool) error {
	row := item.row
	startEmpty := row.presence == string(PresenceIncomplete)
	// The initial set_path precedes even a linked or locked file target.
	if first {
		err := reporter.SetPath(ctx, "", row.revision, depth, startEmpty, "")
		if err != nil || row.kind == svn.NodeDir.String() || !switched && item.lock == "" {
			return err //nolint:wrapcheck // Preserve the initial SetPath callback's exact stop error.
		}
	}
	var err error
	if switched {
		url := strings.TrimSuffix(root, "/") + "/" + strings.TrimPrefix(row.reposPath, "/")
		err = reporter.LinkPath(ctx, name, url, row.revision, depth, startEmpty, item.lock)
	} else if first || explicit {
		err = reporter.SetPath(ctx, name, row.revision, depth, startEmpty, item.lock)
	}
	return err //nolint:wrapcheck // LinkPath and SetPath forward client.Layout visitor errors by identity.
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
	return database.restoreNode(ctx, row.relpath, name, info, opts)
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

func (database *Database) restoreNode(ctx context.Context, relpath, name string, info *Info, opts *UpdateOptions) error {
	switch {
	case info.Kind == svn.NodeDir:
		if err := os.Mkdir(name, 0o755); err != nil { //nolint:gosec // working-copy directory respects user umask
			return errctx.Wrap("restore missing directory", err)
		}
	case info.Checksum != nil:
		if err := database.installFile(ctx, relpath, "", opts.UseCommitTimes, true); err != nil {
			return err
		}
	default:
		return nil
	}
	if info.Conflict != nil {
		if err := database.resolveRestoredText(ctx, relpath, name, info.Conflict); err != nil {
			return err
		}
	}
	if opts.Notify != nil {
		opts.Notify(notify.Notify{Action: notify.ActionRestore, Path: name, Kind: info.Kind})
	}
	return nil
}

func (database *Database) resolveRestoredText(ctx context.Context, relpath, name string, c *Conflict) error {
	if !c.Property {
		return database.Resolve(ctx, name)
	}
	// Removing the victim resolves text, but not a simultaneous property conflict.
	if c.Data == nil || len(c.Data.Children) != 2 {
		return svn.ErrWCCorrupt
	}
	records := c.Data.Children[1]
	records.Children = slices.DeleteFunc(records.Children, func(n *skel.Node) bool { return len(n.Children) > 0 && string(n.Children[0].Atom) == "text" })
	data, err := c.Data.MarshalBinary()
	if err != nil {
		return errctx.Wrap("encode remaining property conflict", err)
	}
	for _, marker := range []string{c.WorkingPath, c.OldPath, c.NewPath} {
		if marker == "" {
			continue
		}
		if filepath.Dir(marker) != filepath.Dir(name) || !strings.HasPrefix(marker, name+".") {
			return svn.ErrWCCorrupt
		}
		if removeErr := os.Remove(marker); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			return errctx.Wrap("remove restored text conflict marker", removeErr)
		}
	}
	_, err = database.sql.ExecContext(ctx, "UPDATE ACTUAL_NODE SET conflict_data=? WHERE wc_id=? AND local_relpath=?", data, database.wcID, relpath)
	return errctx.Wrap("store remaining property conflict", err)
}

func parentRepositoryPath(nodes []reportNode, relpath string) string {
	for _, item := range nodes {
		if item.row.relpath == relpath {
			return item.row.reposPath
		}
	}
	return ""
}
