package wc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/otuschhoff/go-svn/internal/editcleanup"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	"github.com/otuschhoff/go-svn/svn/skel"
)

type reportNode struct {
	row  *nodeRow
	lock string
}

type lockKey struct {
	reposID   int64
	reposPath string
}

func (database *Database) loadCachedLockTokens(ctx context.Context) (map[lockKey]string, error) {
	rows, err := database.sql.QueryContext(ctx, `SELECT repos_id, repos_relpath, lock_token FROM LOCK`)
	if err != nil {
		return nil, sqlError("list cached repository locks", err)
	}
	defer func() { _ = rows.Close() }()
	var locks map[lockKey]string
	for rows.Next() {
		var key lockKey
		var token string
		if err = rows.Scan(&key.reposID, &key.reposPath, &token); err != nil {
			return nil, sqlError("scan cached repository lock", err)
		}
		if locks == nil {
			locks = make(map[lockKey]string)
		}
		locks[key] = token
	}
	if err = rows.Err(); err != nil {
		return nil, sqlError("iterate cached repository locks", err)
	}
	return locks, sqlError("close cached repository locks", rows.Close())
}

// Crawl reports BASE revisions, depths, switches and locks at and below targetPath.
func (database *Database) Crawl(ctx context.Context, targetPath string, depth svn.Depth, reporter ra.Reporter) error {
	return database.crawl(ctx, targetPath, depth, reporter, nil)
}

func (database *Database) crawl(ctx context.Context, targetPath string, depth svn.Depth, reporter ra.Reporter, update *UpdateOptions) (resultErr error) {
	if database == nil || database.sql == nil || reporter == nil {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	target, err := database.localRelpath(targetPath)
	if err != nil {
		return err
	}
	defer func() {
		if resultErr != nil {
			_ = editcleanup.AbortReport(ctx, reporter)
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
	// Read in primary-key order (avoiding a SQLite TEMP B-TREE on replace(...))
	// and sort depth-first in Go so A/child precedes siblings such as A-copy.
	rows, err := database.sql.QueryContext(ctx, `SELECT `+nodeColumns+` FROM NODES_BASE WHERE wc_id = ?`, database.wcID)
	if err != nil {
		return nil, sqlTargetError("query BASE report for", target, err)
	}
	defer func() { _ = rows.Close() }()
	backing := make([]nodeRow, 0, 64)
	for rows.Next() {
		var row nodeRow
		if err = scanNode(rows, &row); err != nil {
			return nil, sqlTargetError("scan BASE report for", target, err)
		}
		if row.fileExternal && row.relpath != target {
			continue
		}
		if !withinDepth(target, row.relpath, depth, row.kind != svn.NodeDir.String()) {
			continue
		}
		backing = append(backing, row)
	}
	if err = rows.Err(); err != nil {
		return nil, sqlTargetError("iterate BASE report for", target, err)
	}
	if err = rows.Close(); err != nil {
		return nil, sqlTargetError("close BASE report for", target, err)
	}
	slices.SortFunc(backing, func(a, b nodeRow) int {
		return compareDepthFirstRelpath(a.relpath, b.relpath)
	})
	nodes := make([]reportNode, len(backing))
	for i := range backing {
		nodes[i] = reportNode{row: &backing[i]}
	}
	return nodes, nil
}

// compareDepthFirstRelpath orders relpaths identically to SQLite's
// replace(local_relpath, '/', char(0)) so directory children precede siblings
// sharing a prefix (e.g. "A/child" < "A-copy").
func compareDepthFirstRelpath(a, b string) int {
	n := min(len(a), len(b))
	for i := range n {
		ca, cb := a[i], b[i]
		if ca == cb {
			continue
		}
		if ca == '/' {
			ca = 0
		}
		if cb == '/' {
			cb = 0
		}
		if ca < cb {
			return -1
		}
		return 1
	}
	switch {
	case len(a) < len(b):
		return -1
	case len(a) > len(b):
		return 1
	default:
		return 0
	}
}

func (database *Database) prepareReportNodes(ctx context.Context, nodes []reportNode, update *UpdateOptions) error {
	locks, err := database.loadCachedLockTokens(ctx)
	if err != nil {
		return err
	}
	if update != nil {
		if err = database.restoreMissingNodes(ctx, nodes, update); err != nil {
			return err
		}
	}
	if len(locks) == 0 {
		return nil
	}
	for index := range nodes {
		item := &nodes[index]
		item.lock = locks[lockKey{reposID: item.row.reposID, reposPath: item.row.reposPath}]
	}
	return nil
}

const minParallelCrawlNodes = 16

func (database *Database) restoreMissingNodes(ctx context.Context, nodes []reportNode, update *UpdateOptions) error {
	if len(nodes) <= minParallelCrawlNodes {
		for index := range nodes {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := database.restoreMissing(ctx, nodes[index].row, update, index == 0); err != nil {
				return err
			}
		}
		return nil
	}
	missing, probeErrs := database.probeMissingNodes(ctx, nodes)
	for i := range nodes {
		if err := ctx.Err(); err != nil {
			return err
		}
		if probeErrs[i] != nil {
			return probeErrs[i]
		}
		if missing[i] {
			if err := database.restoreMissing(ctx, nodes[i].row, update, i == 0); err != nil {
				return err
			}
		}
	}
	return nil
}

func (database *Database) probeMissingNodes(ctx context.Context, nodes []reportNode) ([]bool, []error) {
	missing := make([]bool, len(nodes))
	probeErrs := make([]error, len(nodes))
	runParallel(ctx, len(nodes), func(i int) {
		row := nodes[i].row
		if !row.presentForReport() || row.relpath == "" {
			return
		}
		_, err := os.Lstat(filepath.Join(database.wcRoot, filepath.FromSlash(row.relpath)))
		switch {
		case err == nil || errors.Is(err, syscall.ENOTDIR):
		case errors.Is(err, os.ErrNotExist):
			missing[i] = true
		default:
			probeErrs[i] = fmt.Errorf("check for missing node: %w", err)
		}
	})
	return missing, probeErrs
}

func (row *nodeRow) reportDepth() (svn.Depth, error) {
	if row.depth == "" {
		return svn.DepthInfinity, nil
	}
	return svn.ParseDepth(row.depth)
}

func (database *Database) reportNodes(ctx context.Context, target string, nodes []reportNode, reporter ra.Reporter, setDepth bool) error {
	// Only directories can be parents of later nodes, so avoid storing all
	// file rows in the parent lookup maps.
	depths := make(map[string]svn.Depth, 16)
	revisions := make(map[string]svn.Revnum, 16)
	reposPaths := make(map[string]string, 16)
	for index, item := range nodes {
		if err := ctx.Err(); err != nil {
			return err
		}
		row := item.row
		if row.kind == svn.NodeDir.String() {
			reposPaths[row.relpath] = row.reposPath
		}
		reportPath := strings.TrimPrefix(strings.TrimPrefix(row.relpath, target), "/")
		nodeDepth, err := row.reportDepth()
		if err != nil {
			return err
		}
		if err = database.reportOneNode(ctx, nodes[0].row.revision, reportPath, item, nodeDepth, index == 0, setDepth, reporter, depths, revisions, reposPaths); err != nil {
			return err
		}
	}
	return nil
}

func (database *Database) reportOneNode(ctx context.Context, rootRev svn.Revnum, reportPath string, item reportNode, nodeDepth svn.Depth, first, setDepth bool, reporter ra.Reporter, depths map[string]svn.Depth, revisions map[string]svn.Revnum, reposPaths map[string]string) error {
	row := item.row
	switch {
	case row.presence == string(PresenceNotPresent), row.presence == string(PresenceServerExcluded),
		row.presence == string(PresenceExcluded) && setDepth:
		return reporter.DeletePath(ctx, reportPath)
	case row.presence == string(PresenceExcluded):
		return reporter.SetPath(ctx, reportPath, rootRev, svn.DepthExclude, false, "")
	}
	parent, linkURL, err := database.reportParent(ctx, reposPaths, row)
	if err != nil {
		return err
	}
	parentRevision, known := revisions[parent]
	explicit := !known || row.revision != parentRevision || item.needsReport(depths[parent], nodeDepth)
	err = item.report(ctx, reporter, reportPath, linkURL, nodeDepth, first, explicit)
	if row.kind == svn.NodeDir.String() {
		revisions[row.relpath] = row.revision
		depths[row.relpath] = nodeDepth
		// A start-empty report must explicitly describe already populated children.
		if row.presence == string(PresenceIncomplete) {
			depths[row.relpath] = svn.DepthEmpty
		}
	}
	return err
}

func (database *Database) reportParent(ctx context.Context, reposPaths map[string]string, row *nodeRow) (string, string, error) {
	if row.relpath == "" {
		return "", "", nil
	}
	parent := path.Dir(row.relpath)
	if parent == "." {
		parent = ""
	}
	parentReposPath, known := reposPaths[parent]
	if !known {
		if err := database.sql.QueryRowContext(ctx, `SELECT repos_path FROM NODES_BASE WHERE wc_id=? AND local_relpath=?`, database.wcID, parent).Scan(&parentReposPath); err != nil {
			return "", "", sqlTargetError("read parent repository path for", row.relpath, err)
		}
		reposPaths[parent] = parentReposPath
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
func (database *Database) restoreMissing(ctx context.Context, row *nodeRow, opts *UpdateOptions, first bool) error {
	if !row.presentForReport() || row.relpath == "" {
		return nil
	}
	name := filepath.Join(database.wcRoot, filepath.FromSlash(row.relpath))
	fileTarget := first && row.kind == svn.NodeFile.String()
	if _, err := os.Lstat(name); err == nil || !fileTarget && errors.Is(err, syscall.ENOTDIR) {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
		return fmt.Errorf("check for missing node: %w", err)
	}
	info, err := database.Info(ctx, name)
	if err != nil {
		return err
	}
	if info.OperationDepth != 0 && info.Presence != PresenceIncomplete || info.Conflict != nil && (info.Conflict.Tree || info.Kind != svn.NodeFile || !info.Conflict.Text) {
		return nil
	}
	ready, err := database.canRestoreBelowParents(name, fileTarget)
	if err != nil || !ready {
		return err
	}
	return database.restoreNode(ctx, row.relpath, info, opts)
}

func (database *Database) canRestoreBelowParents(name string, fileTarget bool) (bool, error) {
	for p := filepath.Dir(name); p != database.wcRoot; p = filepath.Dir(p) {
		stat, err := os.Lstat(p)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			// Let installFile create missing parents for an explicit file target.
			if fileTarget {
				continue
			}
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("check parent before restore: %w", err)
		}
		if !stat.IsDir() {
			if fileTarget {
				return false, svn.NewError(svn.ErrWCBadAdmLog, fmt.Sprintf("Cannot restore '%s': '%s' is not a directory", name, p))
			}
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
