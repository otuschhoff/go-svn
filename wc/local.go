package wc

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/otuschhoff/go-svn/internal/svnio"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

// AddOptions controls traversal, ignore rules, and automatic properties for Add.
type AddOptions struct {
	Depth           svn.Depth
	Force           bool
	Parents         bool
	NoIgnore        bool
	GlobalIgnores   []string
	AutoProps       map[string]svn.Props
	DetectMIMEType  bool
	NoAutoProps     bool
	ConfigAutoProps map[string]string
	Notify          notify.Func
}

// DeleteOptions controls local file removal and checks for modifications.
type DeleteOptions struct {
	KeepLocal bool
	Force     bool
	DryRun    bool // Only check that the path can be deleted.
}

// RevertOptions selects which local changes to undo and how to report them.
type RevertOptions struct {
	Depth       svn.Depth
	RemoveAdded bool
	Changelists []string
	Notify      func(path string)
	Skip        func(path string)
}

// Add schedules a working path and selected descendants for addition.
func (database *Database) Add(ctx context.Context, targetPath string, options AddOptions) error {
	if database == nil || database.sql == nil {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	if err := database.acquireTxGate(ctx); err != nil {
		return err
	}
	defer database.releaseTxGate()
	if err := database.verifyNoWorkLocked(ctx); err != nil {
		return err
	}
	return database.addInTx(ctx, targetPath, options)
}

func (database *Database) addInTx(ctx context.Context, targetPath string, options AddOptions) error {
	relpath, err := database.localRelpath(targetPath)
	if err != nil {
		return err
	}
	for part := range strings.SplitSeq(relpath, "/") {
		if strings.EqualFold(part, ".svn") {
			return svn.NewError(svn.ErrReservedFilenameSpecified, fmt.Sprintf("'%s' is a reserved name", part))
		}
	}
	if info, infoErr := database.InfoIncludingConflicts(ctx, targetPath); infoErr == nil && info.Conflict != nil && info.Conflict.Tree {
		return svn.NewError(svn.ErrWCFoundConflict, fmt.Sprintf("'%s' is an existing item in conflict; please mark the conflict as resolved before adding a new item here", absolutePath(targetPath)))
	}
	stat, err := os.Lstat(targetPath)
	if errors.Is(err, os.ErrNotExist) {
		return svn.NewError(svn.ErrWCPathNotFound, fmt.Sprintf("'%s' not found", absolutePath(targetPath)))
	}
	if err != nil {
		return fmt.Errorf("stat add target %q: %w", targetPath, err)
	}
	if err = database.ensureAddParent(ctx, targetPath, svnpath.RelpathDirname(relpath), options); err != nil {
		return err
	}
	if options.Depth == svn.DepthUnknown {
		options.Depth = svn.DepthInfinity
	}
	return database.addPath(ctx, relpath, stat, options)
}

func (database *Database) ensureAddParent(ctx context.Context, targetPath, parentRelpath string, options AddOptions) error {
	name := filepath.Join(database.wcRoot, filepath.FromSlash(parentRelpath))
	parent, err := database.Info(ctx, name)
	if (err != nil || parent.Kind != svn.NodeDir) && options.Parents {
		if err = database.addParents(ctx, parentRelpath, options.Notify); err != nil {
			return err
		}
		parent, err = database.Info(ctx, name)
	}
	if cancelErr := ctx.Err(); cancelErr != nil {
		return cancelErr
	}
	if err != nil || parent.Kind != svn.NodeDir {
		return svn.NewError(svn.ErrWCPathNotFound, fmt.Sprintf("parent of %s is not versioned", targetPath))
	}
	return nil
}

func (database *Database) addPath(ctx context.Context, relpath string, stat os.FileInfo, options AddOptions) error {
	name := filepath.Join(database.wcRoot, filepath.FromSlash(relpath))
	info, err := database.Info(ctx, name)
	if err != nil && !errors.Is(err, svn.ErrWCPathNotFound) {
		return err
	}
	if info != nil && info.Presence != PresenceNotPresent && info.Schedule != ScheduleDelete {
		if !options.Force {
			return svn.NewError(svn.ErrEntryExists, fmt.Sprintf("'%s' is already under version control", name))
		}
	} else if err = database.scheduleAdd(ctx, relpath, stat, options); err != nil {
		return err
	}
	if !stat.IsDir() || options.Depth == svn.DepthEmpty {
		return nil
	}
	filesOnly := options.Depth == svn.DepthFiles
	if filesOnly || options.Depth == svn.DepthImmediates {
		options.Depth = svn.DepthEmpty
	}
	return database.addChildren(ctx, name, relpath, filesOnly, options)
}

func (database *Database) addChildren(ctx context.Context, name, relpath string, filesOnly bool, options AddOptions) error {
	entries, err := os.ReadDir(name)
	if err != nil {
		return fmt.Errorf("read add directory %q: %w", name, err)
	}
	for _, entry := range entries {
		if err = ctx.Err(); err != nil {
			return err
		}
		info, infoErr := addEntryInfo(name, entry)
		if infoErr != nil {
			return infoErr
		}
		if info == nil || filesOnly && info.IsDir() {
			continue
		}
		childRelpath := path.Join(relpath, entry.Name())
		if !options.NoIgnore && database.isIgnored(ctx, childRelpath, options.GlobalIgnores) {
			continue
		}
		if err = database.addPath(ctx, childRelpath, info, options); err != nil {
			return err
		}
	}
	return nil
}

// Skip administrative directories and nested working copies before statting children.
func addEntryInfo(parent string, entry os.DirEntry) (os.FileInfo, error) {
	if entry.Name() == ".svn" {
		return nil, nil
	}
	if entry.IsDir() {
		if _, err := os.Lstat(filepath.Join(parent, entry.Name(), ".svn")); err == nil {
			return nil, nil
		}
	}
	info, err := entry.Info()
	if err != nil {
		return nil, fmt.Errorf("stat add child %q: %w", filepath.Join(parent, entry.Name()), err)
	}
	return info, nil
}

func (database *Database) scheduleAdd(ctx context.Context, relpath string, stat os.FileInfo, options AddOptions) error {
	kind := svn.NodeFile
	nodeDepth := ""
	properties := make(svn.Props)
	if stat.IsDir() {
		kind, nodeDepth = svn.NodeDir, svn.DepthInfinity.String()
	} else if err := database.addFileProperties(ctx, relpath, stat.Mode(), options, properties); err != nil {
		return err
	}
	parent := svnpath.RelpathDirname(relpath)
	_, err := database.sql.ExecContext(ctx, `INSERT INTO NODES
		(wc_id, local_relpath, op_depth, parent_relpath, presence, kind, properties, depth)
		VALUES (?, ?, ?, ?, 'normal', ?, ?, NULLIF(?, ''))
		ON CONFLICT(wc_id, local_relpath, op_depth) DO UPDATE SET presence='normal', kind=excluded.kind, properties=excluded.properties`,
		database.wcID, relpath, relpathDepth(relpath), parent, kind.String(), propertyBytes(properties), nodeDepth)
	if err != nil {
		return sqlTargetError("schedule addition of", relpath, err)
	}
	if stat.IsDir() {
		err = database.SetChangelist(ctx, filepath.Join(database.wcRoot, filepath.FromSlash(relpath)), "")
	}
	if err == nil && options.Notify != nil {
		options.Notify(notify.Notify{Action: notify.ActionCommitAdded, Path: filepath.Join(database.wcRoot, filepath.FromSlash(relpath)), Kind: kind, MimeType: string(properties[props.MIMEType])})
	}
	return err
}

func (database *Database) addFileProperties(ctx context.Context, relpath string, mode os.FileMode, options AddOptions, properties svn.Props) error {
	if mode&os.ModeSymlink != 0 {
		properties[props.Special] = []byte("*")
		return nil
	}
	if !mode.IsRegular() {
		return svn.ErrUnsupportedFeature
	}
	if !options.NoAutoProps {
		if len(options.AutoProps) > 0 {
			applyAddAutoProps(relpath, options.AutoProps, properties)
		}
		if err := database.inheritedAutoProps(ctx, relpath, properties, options.ConfigAutoProps); err != nil {
			return err
		}
	}
	if options.DetectMIMEType && len(properties[props.MIMEType]) == 0 {
		if err := database.detectAddMIMEType(relpath, properties); err != nil {
			return err
		}
	}
	const ownerExecute = 0o100
	if mode&ownerExecute != 0 {
		properties[props.Executable] = []byte("*")
	}
	if style, ok := properties[props.EOLStyle]; ok {
		info := &Info{Path: filepath.Join(database.wcRoot, filepath.FromSlash(relpath)), Kind: svn.NodeFile, WorkingProperties: properties}
		_, err := canonicalWCProperty(info, props.EOLStyle, style, false)
		return err
	}
	return nil
}

func applyAddAutoProps(relpath string, patterns map[string]svn.Props, properties svn.Props) {
	base := strings.ToLower(path.Base(relpath))
	for pattern, values := range patterns {
		if matched, _ := path.Match(strings.ToLower(pattern), base); !matched {
			continue
		}
		for name, value := range values {
			properties[name] = bytes.Clone(value)
		}
	}
}

func (database *Database) detectAddMIMEType(relpath string, properties svn.Props) error {
	file, err := os.Open(filepath.Join(database.wcRoot, filepath.FromSlash(relpath)))
	if err != nil {
		return fmt.Errorf("open %q for MIME detection: %w", relpath, err)
	}
	defer file.Close()
	const binaryProbeBytes = 8192
	data, err := io.ReadAll(io.LimitReader(file, binaryProbeBytes))
	if err != nil {
		return fmt.Errorf("probe MIME type of %q: %w", relpath, err)
	}
	if mimeType := props.DetectMIMEType("", data); props.IsBinaryMIMEType(mimeType) {
		properties[props.MIMEType] = []byte(mimeType)
	}
	return nil
}

func (database *Database) addParents(ctx context.Context, parentRelpath string, fn notify.Func) error {
	var missing []string
	for current := parentRelpath; current != ""; current = path.Dir(current) {
		if _, err := database.Info(ctx, filepath.Join(database.wcRoot, filepath.FromSlash(current))); err == nil {
			break
		}
		missing = append(missing, current)
		if path.Dir(current) == "." {
			break
		}
	}
	for _, m := range slices.Backward(missing) {
		stat, err := os.Stat(filepath.Join(database.wcRoot, filepath.FromSlash(m)))
		if err != nil || !stat.IsDir() {
			return svn.NewError(svn.ErrWCPathNotFound, "missing parent "+m)
		}
		if err := database.addPath(ctx, m, stat, AddOptions{Depth: svn.DepthEmpty, Notify: fn}); err != nil {
			return err
		}
	}
	return nil
}

// Mkdir creates a directory and schedules it for addition.
func (database *Database) Mkdir(ctx context.Context, targetPath string, parents bool) error {
	return database.MkdirWithNotify(ctx, targetPath, parents, nil)
}

// MkdirWithNotify also reports additions, including newly versioned parents.
func (database *Database) MkdirWithNotify(ctx context.Context, targetPath string, parents bool, fn notify.Func) error {
	if database == nil || database.sql == nil {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	if err := database.acquireTxGate(ctx); err != nil {
		return err
	}
	defer database.releaseTxGate()
	if err := database.verifyNoWorkLocked(ctx); err != nil {
		return err
	}
	if info, infoErr := database.InfoIncludingConflicts(ctx, targetPath); infoErr == nil && info.Conflict != nil && info.Conflict.Tree {
		return database.addInTx(ctx, targetPath, AddOptions{})
	}
	var err error
	message := "Can't create directory '%s'"
	if parents {
		message = "Can't make directory '%s'"
		err = os.MkdirAll(targetPath, workingDirectoryMode)
	} else {
		err = os.Mkdir(targetPath, workingDirectoryMode)
	}
	if err != nil {
		absolute, absErr := filepath.Abs(targetPath)
		if absErr != nil {
			absolute = targetPath
		}
		if systemErr := svnio.WrapErrno(err, fmt.Sprintf(message, absolute)); systemErr != nil {
			return systemErr
		}
		return fmt.Errorf("create working directory %q: %w", targetPath, err)
	}
	return database.addInTx(ctx, targetPath, AddOptions{Depth: svn.DepthEmpty, Parents: parents, Notify: fn})
}

func (database *Database) copyExclusions(ctx context.Context, sourceRelpath string, kind svn.NodeKind, victims []string, markers map[string]bool) error {
	if kind == svn.NodeDir {
		if err := database.excludeCopyExternals(ctx, sourceRelpath, markers); err != nil {
			return err
		}
	}
	for _, p := range victims {
		info, err := database.InfoIncludingConflicts(ctx, p)
		if err != nil {
			return err
		}
		if c := info.Conflict; c != nil {
			for _, marker := range []string{c.OldPath, c.NewPath, c.WorkingPath, c.PropertyPath} {
				markers[marker] = true
			}
		}
	}
	return nil
}

func (database *Database) excludeCopyExternals(ctx context.Context, sourceRelpath string, markers map[string]bool) error {
	externals, err := database.Externals(ctx)
	if err != nil {
		return err
	}
	for _, ext := range externals {
		if ext.Kind != svn.NodeDir || ext.LocalPath == sourceRelpath || !svnpath.RelpathIsAncestor(sourceRelpath, ext.LocalPath) {
			continue
		}
		local, err := database.ExternalPath(ext.LocalPath)
		if err != nil {
			return err
		}
		if _, err := os.Stat(filepath.Join(local, ".svn", "wc.db")); err == nil {
			markers[local] = true
		}
	}
	return nil
}

func (database *Database) copySourceNodes(ctx context.Context, sourceRelpath string, kind svn.NodeKind, victims []string, markers map[string]bool) ([]nodeRow, error) {
	if err := database.copyExclusions(ctx, sourceRelpath, kind, victims, markers); err != nil {
		return nil, err
	}
	rows, err := database.sql.QueryContext(ctx, `SELECT `+nodeColumns+` FROM NODES_CURRENT WHERE wc_id=? AND (local_relpath=? OR local_relpath LIKE ? ESCAPE '#') ORDER BY local_relpath`, database.wcID, sourceRelpath, descendantPattern(sourceRelpath))
	if err != nil {
		return nil, sqlTargetError("query copy source", sourceRelpath, err)
	}
	defer func() { _ = rows.Close() }()
	var nodes []nodeRow
	for rows.Next() {
		var node nodeRow
		if err := scanNode(rows, &node); err != nil {
			return nil, sqlTargetError("scan copy source", sourceRelpath, err)
		}
		if !svnpath.RelpathIsCanonical(node.relpath) || !svnpath.RelpathIsAncestor(sourceRelpath, node.relpath) {
			return nil, svn.ErrWCCorrupt
		}
		if node.fileExternal && node.relpath != sourceRelpath {
			markers[filepath.Join(database.wcRoot, filepath.FromSlash(node.relpath))] = true
			continue
		}
		nodes = append(nodes, node)
	}
	return nodes, sqlTargetError("iterate copy source", sourceRelpath, rows.Err())
}

// A copy preserves the visited prefix on error; a move must stop before writing.
func (database *Database) copyableNodes(nodes []nodeRow, markers map[string]bool, moving bool) ([]nodeRow, error) {
	var partial error
	for _, node := range nodes {
		if node.presence != string(PresenceServerExcluded) && node.presence != string(PresenceIncomplete) {
			continue
		}
		victim := filepath.Join(database.wcRoot, node.relpath)
		switch {
		case node.presence == string(PresenceServerExcluded):
			partial = svn.NewError(svn.ErrWCPathUnexpectedStatus, fmt.Sprintf("Cannot copy '%s' excluded by server", victim))
		case node.kind == "unknown":
			partial = svn.NewError(svn.ErrNodeUnexpectedKind, fmt.Sprintf("cannot handle node kind for '%s'", victim))
		default:
			partial = svn.NewError(svn.ErrWCPathUnexpectedStatus, fmt.Sprintf("Cannot handle status of '%s'", victim))
		}
		if !moving {
			nodes = database.partialCopyNodes(nodes, node.relpath, markers)
		}
		return nodes, partial
	}
	return nodes, nil
}

func (database *Database) partialCopyNodes(nodes []nodeRow, stop string, markers map[string]bool) []nodeRow {
	// copy.c creates each directory with incomplete placeholders before descending.
	visited := nodes[:0]
	for _, child := range nodes {
		if child.relpath < stop {
			visited = append(visited, child)
			continue
		}
		parent := svnpath.RelpathDirname(child.relpath)
		if parent >= stop {
			continue
		}
		markers[filepath.Join(database.wcRoot, child.relpath)] = true
		if child.opDepth == 0 || child.presence == string(PresenceIncomplete) {
			visited = append(visited, nodeRow{relpath: child.relpath, kind: "unknown", presence: "incomplete", revision: svn.InvalidRevnum, changedRevision: svn.InvalidRevnum, translatedSize: -1})
		}
	}
	return visited
}

func (database *Database) copyLayers(ctx context.Context, dst *Database, nodes []nodeRow) ([]nodeRow, map[string]*actualRow, error) {
	if dst == database {
		return nodes, nil, nil
	}
	actual := make(map[string]*actualRow)
	layers := make([]nodeRow, 0, len(nodes))
	for _, node := range nodes {
		if node.presence == string(PresenceBaseDeleted) {
			var lower nodeRow
			err := scanNode(database.sql.QueryRowContext(ctx, "SELECT "+nodeColumns+" FROM NODES WHERE wc_id=? AND local_relpath=? AND op_depth<? ORDER BY op_depth DESC LIMIT 1", database.wcID, node.relpath, node.opDepth), &lower)
			if err != nil {
				return nil, nil, sqlTargetError("read layer below deletion", node.relpath, err)
			}
			// Do not import ACTUAL_NODE for locally deleted children. writeNode
			// writes lower (presence='normal') before the base-deleted overlay so
			// the destination retains a pristine underneath the deletion; caching
			// ACTUAL_NODE here would cause copyActual to attach the deleted child's
			// changelist when writing lower. In svn 1.15.0, neither same-WC nor
			// cross-WC copies transfer changelists for deleted children (and
			// reverting the deletion at the destination does not restore one).
			layers = append(layers, lower, node)
			continue
		}
		layers = append(layers, node)
		row, err := database.readActual(ctx, node.relpath)
		if err != nil {
			return nil, nil, err
		}
		if row != nil {
			actual[node.relpath] = row
		}
	}
	// Finish reading the source layers before installing any pristines.
	for i := range layers {
		if err := database.importCopyLayer(ctx, dst, &layers[i]); err != nil {
			return nil, nil, err
		}
	}
	return layers, actual, nil
}

func (database *Database) importCopyLayer(ctx context.Context, dst *Database, node *nodeRow) error {
	if node.reposID != 0 {
		if node.reposID != database.repository.ID {
			return svn.ErrWCInvalidSchedule
		}
		node.reposID = dst.repository.ID
	}
	if node.checksum == "" {
		return nil
	}
	sum, err := svn.ParseChecksum(node.checksum)
	if err != nil {
		return err
	}
	if database.optional {
		return database.copyOptionalPristine(ctx, dst, sum)
	}
	p, err := database.Pristine(ctx, sum)
	if err != nil {
		return err
	}
	if sum.Kind != svn.ChecksumSHA1 || len(sum.Digest) != sha1.Size {
		return svn.ErrWCCorruptTextBase
	}
	return dst.installPristine(ctx, database.pristinePath(sum), sum, p.MD5, p.Size)
}

func (database *Database) copyOptionalPristine(ctx context.Context, dst *Database, sum svn.Checksum) error {
	source, err := database.OpenPristine(ctx, sum)
	if err != nil {
		return err
	}
	defer func() { _ = source.Close() }()
	file, err := os.CreateTemp(filepath.Join(dst.wcRoot, adminDirName, adminTmpDirName), "pristine-")
	if err != nil {
		return fmt.Errorf("stage copied pristine: %w", err)
	}
	installed := false
	defer func() {
		if !installed {
			_ = os.Remove(file.Name())
		}
	}()
	sha1Hash, md5Hash := sha1.New(), md5.New()
	bufPtr := acquireCopyBuf()
	size, copyErr := io.CopyBuffer(io.MultiWriter(file, sha1Hash, md5Hash), source, *bufPtr)
	releaseCopyBuf(bufPtr)
	closeErr := file.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return fmt.Errorf("close staged pristine: %w", closeErr)
	}
	if !sum.Equal(svn.Checksum{Kind: svn.ChecksumSHA1, Digest: sha1Hash.Sum(nil)}) {
		return svn.ErrChecksumMismatch
	}
	if err := dst.installPristineOn(ctx, dst.sql, file.Name(), sum, svn.Checksum{Kind: svn.ChecksumMD5, Digest: md5Hash.Sum(nil)}, size, true); err != nil {
		return err
	}
	installed = true
	return nil
}

// Copy copies a versioned path with history and local changes.
func (database *Database) Copy(ctx context.Context, sourcePath, destinationPath string) error {
	return database.CopyWithParents(ctx, sourcePath, destinationPath, false, nil)
}

// CopyWithParents optionally creates and reports missing destination parents.
func (database *Database) CopyWithParents(ctx context.Context, sourcePath, destinationPath string, parents bool, fn notify.Func) error {
	return database.copyWithParents(ctx, sourcePath, destinationPath, parents, false, fn)
}

func (database *Database) copyWithParents(ctx context.Context, sourcePath, destinationPath string, parents, moving bool, fn notify.Func) error {
	sourceRelpath, err := database.localRelpath(sourcePath)
	if err != nil {
		return err
	}
	dst, err := database.openCopyDestination(ctx, destinationPath)
	if err != nil {
		return err
	}
	if dst != database {
		defer func() { _ = dst.Close() }()
	}
	if err = dst.VerifyNoWork(ctx); err != nil {
		return err
	}
	if moving && dst != database {
		if err = database.VerifyNoWork(ctx); err != nil {
			return err
		}
	}
	destinationRelpath, err := dst.localRelpath(destinationPath)
	if err != nil {
		return err
	}
	dstAbs := filepath.Join(dst.wcRoot, filepath.FromSlash(destinationRelpath))
	source, err := database.copySource(ctx, sourcePath, sourceRelpath, destinationPath, destinationRelpath, dstAbs)
	if err != nil {
		return err
	}
	if err = dst.prepareLocalCopy(ctx, destinationRelpath, parents, fn); err != nil {
		return err
	}
	victims, err := database.conflictVictims(ctx, sourceRelpath)
	if err != nil {
		return err
	}
	markers := map[string]bool{}
	nodes, err := database.copySourceNodes(ctx, sourceRelpath, source.Kind, victims, markers)
	if err != nil {
		return err
	}
	nodes, partial := database.copyableNodes(nodes, markers, moving)
	if partial != nil && moving {
		return partial
	}
	nodes, actual, err := database.copyLayers(ctx, dst, nodes)
	if err != nil {
		return err
	}
	if err := copySourceTree(source.Path, dstAbs, markers, moving); err != nil {
		return err
	}
	op := copyMetadata{src: database, dst: dst, sourceRelpath: sourceRelpath, destinationRelpath: destinationRelpath, actual: actual, moving: moving}
	if err := op.write(ctx, nodes); err != nil {
		return err
	}
	return op.syncDestination(ctx, dstAbs, partial)
}

type copyMetadata struct {
	src, dst                          *Database
	sourceRelpath, destinationRelpath string
	moving                            bool
	actual                            map[string]*actualRow // Working properties and changelists imported from a different WC.
	origins                           map[string]nodeRow    // Destination layers indexed by copied path.
}

func (op *copyMetadata) write(ctx context.Context, nodes []nodeRow) error {
	transaction, finishTx, err := op.dst.beginTx(ctx)
	if err != nil {
		return sqlTargetError("begin local copy to", op.destinationRelpath, err)
	}
	defer finishTx()
	// Mixed revisions and switches start their own copy operations.
	op.origins = make(map[string]nodeRow, len(nodes))
	for _, node := range nodes {
		if err = op.writeNode(ctx, transaction, &node); err != nil {
			return err
		}
	}
	if op.moving {
		// A descendant may have been moved in from outside the tree.
		if _, err := transaction.ExecContext(ctx, `UPDATE NODES SET moved_to=? || substr(moved_to,length(?)+1)
WHERE wc_id=? AND moved_to LIKE ? ESCAPE '#' AND local_relpath NOT LIKE ? ESCAPE '#'`, op.destinationRelpath, op.sourceRelpath, op.src.wcID, descendantPattern(op.sourceRelpath), descendantPattern(op.sourceRelpath)); err != nil {
			return sqlTargetError("redirect incoming moves to", op.destinationRelpath, err)
		}
	}
	return sqlTargetError("commit local copy to", op.destinationRelpath, transaction.Commit())
}

func (op *copyMetadata) writeNode(ctx context.Context, transaction *sql.Tx, node *nodeRow) error {
	suffix := strings.TrimPrefix(node.relpath, op.sourceRelpath)
	relpath := path.Join(op.destinationRelpath, suffix)
	parent := svnpath.RelpathDirname(relpath)
	depth, err := op.prepareCopyDepth(ctx, transaction, node, relpath, parent)
	if err != nil {
		return err
	}
	node.opDepth = depth
	if node.presence != string(PresenceBaseDeleted) {
		op.origins[relpath] = *node
	}
	movedTo, err := op.copyMoveTarget(ctx, transaction, node, relpath)
	if err != nil {
		return err
	}
	_, err = transaction.ExecContext(ctx, `INSERT INTO NODES
			(wc_id, local_relpath, op_depth, parent_relpath, repos_id, repos_path, revision, presence, moved_here,moved_to,
			kind, properties, depth, checksum, symlink_target, changed_revision, changed_date, changed_author, file_external, translated_size,last_mod_time)
			VALUES (?, ?, ?, ?, NULLIF(?, 0), NULLIF(?, ''), NULLIF(?, -1), ?, ?, ?, ?, ?, NULLIF(?, ''),
			NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, -1), NULLIF(?, 0), NULLIF(?, ''), ?,NULLIF(?,-1),NULLIF(?,0))`,
		op.dst.wcID, relpath, depth, parent, node.reposID, node.reposPath, node.revision, node.presence, op.moving && node.movedHere, movedTo, node.kind,
		[]byte(node.properties), node.depth, node.checksum, node.symlinkTarget, node.changedRevision, node.changedDate,
		node.changedAuthor, node.fileExternal, node.translatedSize, node.lastModified)
	if err != nil {
		return sqlTargetError("insert copied node", relpath, err)
	}
	return op.copyActual(ctx, transaction, node, relpath, parent)
}

func (op *copyMetadata) prepareCopyDepth(ctx context.Context, transaction *sql.Tx, node *nodeRow, relpath, parent string) (int, error) {
	depth := relpathDepth(relpath)
	if node.presence == string(PresenceBaseDeleted) {
		// Preserve the copied pristine under a local deletion (wc_db.c).
		copyDepth := relpathDepth(op.destinationRelpath)
		if op.dst == op.src {
			// The delete marker of an earlier deletion or move may be in this layer. A move from here keeps its link.
			_, err := transaction.ExecContext(ctx, `INSERT INTO NODES(wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind,properties,depth,checksum,changed_revision,changed_date,changed_author)
            SELECT wc_id,?,?,?,repos_id,repos_path,revision,presence,kind,properties,depth,checksum,changed_revision,changed_date,changed_author FROM NODES
            WHERE wc_id=? AND local_relpath=? AND op_depth<? ORDER BY op_depth DESC LIMIT 1
            ON CONFLICT(wc_id,local_relpath,op_depth) DO UPDATE SET repos_id=excluded.repos_id,repos_path=excluded.repos_path,revision=excluded.revision,
            presence=excluded.presence,kind=excluded.kind,properties=excluded.properties,depth=excluded.depth,checksum=excluded.checksum,
            changed_revision=excluded.changed_revision,changed_date=excluded.changed_date,changed_author=excluded.changed_author`, relpath, copyDepth, parent, op.src.wcID, node.relpath, node.opDepth)
			if err != nil {
				return 0, sqlTargetError("copy layer below deletion", relpath, err)
			}
		}
		depth = copyDepth + node.opDepth - relpathDepth(op.sourceRelpath)
	}
	if p, ok := op.origins[parent]; ok {
		inherited := svnpath.RelpathJoin(p.reposPath, path.Base(relpath))
		switch {
		case node.presence == string(PresenceIncomplete) || node.presence == string(PresenceNotPresent) || node.presence == string(PresenceExcluded) || node.revision.IsValid() && node.revision == p.revision && node.reposPath == inherited && node.opDepth < relpathDepth(node.relpath):
			depth = p.opDepth
		case node.opDepth == 0 && p.revision.IsValid() && node.revision.IsValid():
			// Deleting a mixed-revision child must still hide the parent's snapshot.
			if _, err := transaction.ExecContext(ctx, `INSERT INTO NODES(wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind)
				VALUES(?,?,?,?,?,?,?,'not-present',?)`, op.dst.wcID, relpath, p.opDepth, parent, p.reposID, inherited, p.revision, node.kind); err != nil {
				return 0, sqlTargetError("record mixed-revision placeholder", relpath, err)
			}
		}
	}
	return depth, nil
}

func (op *copyMetadata) copyMoveTarget(ctx context.Context, transaction *sql.Tx, node *nodeRow, relpath string) (sql.NullString, error) {
	// Keep delete markers for children present only in the old tree.
	var movedTo sql.NullString
	if delErr := transaction.QueryRowContext(ctx, `DELETE FROM NODES WHERE wc_id=? AND local_relpath=? AND op_depth=? AND presence='base-deleted' RETURNING moved_to`, op.dst.wcID, relpath, node.opDepth).Scan(&movedTo); delErr != nil && !errors.Is(delErr, sql.ErrNoRows) {
		return movedTo, sqlTargetError("delete base-deleted node", relpath, delErr)
	}
	// Move the source of nested moves too, even when the destination stays outside.
	if op.moving && node.relpath != op.sourceRelpath && node.movedTo != "" {
		movedTo = sql.NullString{String: node.movedTo, Valid: true}
		if strings.HasPrefix(node.movedTo, op.sourceRelpath+"/") {
			movedTo.String = op.destinationRelpath + strings.TrimPrefix(node.movedTo, op.sourceRelpath)
		}
		if _, err := transaction.ExecContext(ctx, "UPDATE NODES SET moved_to=NULL WHERE wc_id=? AND local_relpath=? AND moved_to=?", op.src.wcID, node.relpath, node.movedTo); err != nil {
			return movedTo, sqlTargetError("clear nested move source", node.relpath, err)
		}
	}
	return movedTo, nil
}

// copyActual copies working properties and changelists, matching svn 1.15.0
// (libsvn_wc/wc_db.c): locally deleted children (base-deleted) do not copy
// their ACTUAL_NODE row to the destination, and a source without working
// properties or a changelist leaves any pre-existing destination ACTUAL_NODE
// untouched (so moving back after removing a changelist restores the prior
// changelist unless a property edit overwrites the row).
func (op *copyMetadata) copyActual(ctx context.Context, transaction *sql.Tx, node *nodeRow, relpath, parent string) error {
	if node.presence == string(PresenceBaseDeleted) {
		return nil
	}
	if op.src == op.dst {
		_, err := transaction.ExecContext(ctx, `INSERT INTO ACTUAL_NODE(wc_id,local_relpath,parent_relpath,properties,changelist)
 SELECT wc_id,?,?,properties,changelist FROM ACTUAL_NODE WHERE wc_id=? AND local_relpath=? AND (properties IS NOT NULL OR changelist IS NOT NULL)
 ON CONFLICT(wc_id,local_relpath) DO UPDATE SET properties=excluded.properties,changelist=excluded.changelist`, relpath, parent, op.src.wcID, node.relpath)
		return sqlTargetError("copy working state to", relpath, err)
	}
	row := op.actual[node.relpath]
	if row == nil || row.properties == nil && row.changelist == "" {
		return nil
	}
	var data any // NULL without working properties, not an empty blob
	if row.properties != nil {
		data = row.properties
	}
	_, err := transaction.ExecContext(ctx, "INSERT INTO ACTUAL_NODE(wc_id,local_relpath,parent_relpath,properties,changelist) VALUES(?,?,?,?,NULLIF(?,'')) ON CONFLICT(wc_id,local_relpath) DO UPDATE SET properties=excluded.properties,changelist=excluded.changelist", op.dst.wcID, relpath, parent, data, row.changelist)
	return sqlTargetError("import working state to", relpath, err)
}

func (database *Database) copySource(ctx context.Context, sourcePath, sourceRelpath, destinationPath, destinationRelpath, dstAbs string) (*Info, error) {
	srcAbs := filepath.Join(database.wcRoot, filepath.FromSlash(sourceRelpath))
	rel, err := filepath.Rel(srcAbs, dstAbs)
	if destinationRelpath == "" || err == nil && filepath.IsLocal(rel) {
		return nil, svn.NewError(svn.ErrUnsupportedFeature, fmt.Sprintf("Cannot copy path '%s' into its own child '%s'", sourcePath, destinationPath))
	}
	source, err := database.Info(ctx, sourcePath)
	if errors.Is(err, svn.ErrWCPathNotFound) {
		return nil, svn.NewError(svn.ErrWCPathNotFound, fmt.Sprintf("Path '%s' does not exist", absolutePath(sourcePath)))
	}
	if err != nil {
		return nil, err
	}
	if source.Schedule == ScheduleDelete {
		return nil, svn.NewError(svn.ErrWCPathNotFound, fmt.Sprintf("Path '%s' does not exist", source.Path))
	}
	if source.Presence == PresenceServerExcluded {
		return nil, svn.NewError(svn.ErrWCPathUnexpectedStatus, fmt.Sprintf("Cannot copy '%s' excluded by server", source.Path))
	}
	if source.Presence != PresenceNormal {
		return nil, svn.NewError(svn.ErrWCPathUnexpectedStatus, fmt.Sprintf("Cannot handle status of '%s'", sourcePath))
	}
	return source, nil
}

func (database *Database) prepareLocalCopy(ctx context.Context, destinationRelpath string, parents bool, fn notify.Func) error {
	if err := database.acquireTxGate(ctx); err != nil {
		return err
	}
	var events []notify.Notify
	err := database.verifyNoWorkLocked(ctx)
	if err == nil {
		err = database.prepareCopyDestination(ctx, destinationRelpath, parents, &events)
	}
	database.releaseTxGate()
	if err != nil {
		return err
	}
	if fn != nil {
		for _, event := range events {
			fn(event)
		}
	}
	return nil
}

func (database *Database) openCopyDestination(ctx context.Context, destinationPath string) (*Database, error) {
	parent := filepath.Dir(destinationPath)
	root, err := FindRoot(ctx, parent)
	if err != nil {
		return nil, err
	}
	if root == database.wcRoot {
		return database, nil
	}
	dst, err := Open(ctx, parent, Options{Writable: true, Callbacks: database.callbacks})
	if err != nil {
		return nil, err
	}
	if dst.RepositoryUUID() != database.RepositoryUUID() {
		_ = dst.Close()
		return nil, svn.NewError(svn.ErrWCInvalidSchedule, fmt.Sprintf("Cannot copy to '%s', as it is not from repository '%s'", destinationPath, database.RepositoryRoot()))
	}
	return dst, nil
}

func (op *copyMetadata) syncDestination(ctx context.Context, dstAbs string, partial error) error {
	for rel, node := range op.origins {
		if err := ctx.Err(); err != nil {
			return err
		}
		if node.kind != svn.NodeFile.String() || node.presence != string(PresenceNormal) || !strings.Contains(node.properties, props.NeedsLock) {
			continue
		}
		// A file that is missing in the source is missing in the copy too.
		if err := op.dst.syncFileFlags(ctx, rel); err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return err
		}
	}
	if err := op.dst.repairTimestamps(ctx, dstAbs); err != nil {
		return err
	}
	if err := op.dst.syncPristines(ctx); err != nil {
		return err
	}
	return partial
}

// Move relocates a path, allowing mixed-revision copies. The legacy force flag is ignored.
func (database *Database) Move(ctx context.Context, sourcePath, destinationPath string, _ bool) error {
	return database.MoveWithParents(ctx, sourcePath, destinationPath, false, nil)
}

// MoveWithParents optionally creates and reports missing destination parents.
func (database *Database) MoveWithParents(ctx context.Context, sourcePath, destinationPath string, parents bool, fn notify.Func) error {
	return database.MoveWithRevisions(ctx, sourcePath, destinationPath, parents, true, fn)
}

// MoveWithRevisions rejects mixed subtrees unless copy-plus-delete is allowed.
func (database *Database) MoveWithRevisions(ctx context.Context, sourcePath, destinationPath string, parents, allowMixed bool, fn notify.Func) error {
	sourceRelpath, err := database.localRelpath(sourcePath)
	if err != nil {
		return err
	}
	root, err := FindRoot(ctx, filepath.Dir(destinationPath))
	if err != nil {
		return err
	}
	crossWC := root != database.wcRoot
	destinationRelpath, err := database.localRelpath(destinationPath)
	if err != nil && !crossWC {
		return err
	}
	if sourceRelpath == "" || strings.HasPrefix(destinationRelpath, sourceRelpath+"/") {
		return svn.NewError(svn.ErrUnsupportedFeature, fmt.Sprintf("Cannot move path '%s' into its own child '%s'", filepath.Join(database.wcRoot, sourceRelpath), filepath.Join(database.wcRoot, destinationRelpath)))
	}
	sourceInfo, err := database.moveSource(ctx, sourcePath, destinationPath)
	if err != nil {
		return err
	}
	recordMove, err := database.checkMoveTree(ctx, sourceInfo, !crossWC, allowMixed)
	if err != nil {
		return err
	}
	if err = database.copyWithParents(ctx, sourcePath, destinationPath, parents, recordMove, fn); err != nil {
		return err
	}
	if fn != nil {
		fn(notify.Notify{Action: notify.ActionCommitAdded, Path: destinationPath})
	}
	if err = database.deleteWithNotify(ctx, sourcePath, DeleteOptions{Force: true}, true, fn); err != nil {
		return err
	}
	if !recordMove {
		return nil
	}
	return database.recordMove(ctx, sourceRelpath, destinationRelpath, sourceInfo)
}

func (database *Database) moveSource(ctx context.Context, sourcePath, destinationPath string) (*Info, error) {
	sourceInfo, err := database.Info(ctx, sourcePath)
	if errors.Is(err, svn.ErrWCPathNotFound) {
		if _, statErr := os.Lstat(absolutePath(sourcePath)); errors.Is(statErr, os.ErrNotExist) {
			return nil, svn.NewError(svn.ErrWCPathNotFound, fmt.Sprintf("Path '%s' does not exist", absolutePath(sourcePath)))
		}
		return nil, svn.NewError(svn.ErrWCPathNotFound, fmt.Sprintf("'%s' is not under version control", absolutePath(sourcePath)))
	}
	if err != nil {
		return nil, err
	}
	if sourceInfo.FileExternal {
		return nil, svn.NewError(svn.ErrWCCannotMoveFileExternal, fmt.Sprintf("Cannot move the external at '%s'; please edit the svn:externals property on '%s'.", sourceInfo.Path, filepath.Dir(sourceInfo.Path)))
	}
	if sourceInfo.RepositoryPath == "" && sourceInfo.Schedule == ScheduleNormal {
		return nil, svn.NewError(svn.ErrWCPathUnexpectedStatus, fmt.Sprintf("'%s' represents the repository root and cannot be moved", sourcePath))
	}
	if _, err = os.Lstat(absolutePath(sourcePath)); err != nil {
		return nil, svn.Wrap(svn.ErrWCPathNotFound, fmt.Sprintf("Can't move '%s' to '%s': %v", sourcePath, destinationPath, err), err)
	}
	return sourceInfo, nil
}

func (database *Database) checkMoveTree(ctx context.Context, sourceInfo *Info, recordMove, allowMixed bool) (bool, error) {
	if sourceInfo.Kind != svn.NodeDir {
		return recordMove, nil
	}
	if recordMove && sourceInfo.Schedule == ScheduleNormal {
		sourceRelpath := sourceInfo.RelativePath
		var lo, hi sql.NullInt64
		err := database.sql.QueryRowContext(ctx, `SELECT min(revision),max(revision) FROM NODES_BASE
WHERE wc_id=? AND (local_relpath=? OR (local_relpath>? || '/' AND local_relpath<? || '0'))
AND presence IN ('normal','incomplete') AND file_external IS NULL`, database.wcID, sourceRelpath, sourceRelpath, sourceRelpath).Scan(&lo, &hi)
		if err != nil {
			return false, sqlTargetError("read move revisions for", sourceRelpath, err)
		}
		recordMove = lo.Int64 == hi.Int64
		if !recordMove && !allowMixed {
			return false, svn.NewError(svn.ErrWCMixedRevisions, fmt.Sprintf("Cannot move mixed-revision subtree '%s' [%d:%d]; try updating it first", sourceInfo.Path, lo.Int64, hi.Int64))
		}
	}
	return recordMove, checkMoveObstructions(ctx, sourceInfo.Path)
}

// copyTree omits administrative data; never delete a nested working copy.
func checkMoveObstructions(ctx context.Context, sourcePath string) error {
	err := filepath.WalkDir(sourcePath, func(_ string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if strings.EqualFold(entry.Name(), ".svn") {
			return svn.ErrWCObstructedUpdate
		}
		return ctx.Err()
	})
	if err == nil {
		return nil
	}
	if errors.Is(err, svn.ErrWCObstructedUpdate) {
		return svn.ErrWCObstructedUpdate
	}
	if cancelErr := ctx.Err(); errors.Is(err, cancelErr) {
		return cancelErr
	}
	return fmt.Errorf("walk move source %q: %w", sourcePath, err)
}

func (database *Database) recordMove(ctx context.Context, sourceRelpath, destinationRelpath string, sourceInfo *Info) error {
	if sourceInfo.MovedFrom != "" {
		var err error
		sourceRelpath, err = database.localRelpath(sourceInfo.MovedFrom)
		if err != nil {
			return err
		}
		if sourceRelpath == destinationRelpath {
			// Cancel only matching move layers; leave nested changes intact.
			_, err = database.sql.ExecContext(ctx, `DELETE FROM NODES WHERE wc_id=? AND (local_relpath=? OR local_relpath LIKE ? ESCAPE '#') AND op_depth=? AND EXISTS
 (SELECT 1 FROM NODES_BASE b WHERE b.wc_id=NODES.wc_id AND b.local_relpath=NODES.local_relpath AND b.repos_path=NODES.repos_path AND b.revision=NODES.revision)`, database.wcID, destinationRelpath, descendantPattern(destinationRelpath), relpathDepth(destinationRelpath))
			return sqlTargetError("cancel move to", destinationRelpath, err)
		}
	} else if !sourceInfo.Revision.IsValid() || sourceInfo.Schedule == ScheduleAdd && sourceInfo.OperationDepth == relpathDepth(sourceRelpath) {
		return nil
	}
	if _, err := database.sql.ExecContext(ctx, `UPDATE NODES SET moved_here=1 WHERE wc_id=? AND (local_relpath=? OR local_relpath LIKE ? ESCAPE '#') AND op_depth=?`, database.wcID, destinationRelpath, descendantPattern(destinationRelpath), relpathDepth(destinationRelpath)); err != nil {
		return sqlTargetError("mark move destination", destinationRelpath, err)
	}
	_, err := database.sql.ExecContext(ctx, `UPDATE NODES SET moved_to=? WHERE wc_id=? AND local_relpath=? AND op_depth=?`, destinationRelpath, database.wcID, sourceRelpath, relpathDepth(sourceRelpath))
	return sqlTargetError("mark move source", sourceRelpath, err)
}

func (database *Database) conflictVictims(ctx context.Context, rel string) ([]string, error) {
	return database.pathsUnder(ctx, rel, `SELECT local_relpath FROM ACTUAL_NODE WHERE wc_id=? AND conflict_data IS NOT NULL AND (local_relpath=? OR local_relpath LIKE ? ESCAPE '#') ORDER BY local_relpath`)
}

func (database *Database) presentPaths(ctx context.Context, rel string) ([]string, error) {
	return database.pathsUnder(ctx, rel, `SELECT local_relpath FROM NODES_CURRENT WHERE wc_id=? AND presence IN ('normal','incomplete') AND (local_relpath=? OR local_relpath LIKE ? ESCAPE '#') ORDER BY local_relpath`)
}

func (database *Database) pathsUnder(ctx context.Context, rel, query string) ([]string, error) {
	rows, err := database.sql.QueryContext(ctx, query, database.wcID, rel, descendantPattern(rel))
	if err != nil {
		return nil, sqlTargetError("query paths under", rel, err)
	}
	defer func() { _ = rows.Close() }()
	var paths []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, sqlTargetError("scan path under", rel, err)
		}
		paths = append(paths, filepath.Join(database.wcRoot, filepath.FromSlash(p)))
	}
	return paths, sqlTargetError("iterate paths under", rel, rows.Err())
}

// Delete schedules a path for deletion and optionally keeps its local contents.
func (database *Database) Delete(ctx context.Context, targetPath string, options DeleteOptions) error {
	return database.DeleteWithNotify(ctx, targetPath, options, nil)
}

// DeleteWithNotify also reports descendants removed with the target.
func (database *Database) DeleteWithNotify(ctx context.Context, targetPath string, options DeleteOptions, fn notify.Func) error {
	return database.deleteWithNotify(ctx, targetPath, options, false, fn)
}

// deleteWithNotify removes an item of whatever kind if it was moved away.
func (database *Database) deleteWithNotify(ctx context.Context, targetPath string, options DeleteOptions, moved bool, fn notify.Func) error {
	relpath, err := database.localRelpath(targetPath)
	if err != nil {
		return err
	}
	if relpath == "" {
		return svn.NewError(svn.ErrWCPathUnexpectedStatus, fmt.Sprintf("'%s' is the root of a working copy and cannot be deleted", database.wcRoot))
	}
	info, err := database.InfoIncludingConflicts(ctx, targetPath)
	if errors.Is(err, svn.ErrWCPathNotFound) {
		return database.deleteUnversioned(ctx, relpath, options)
	}
	if err != nil {
		return err
	}
	if err = database.checkDeleteTarget(ctx, info, relpath, targetPath); err != nil {
		return err
	}
	keepItem := options.KeepLocal
	if !keepItem && !moved {
		if keepItem, err = database.keepsOtherKind(info); err != nil {
			return err
		}
	}
	if !options.Force && !options.KeepLocal {
		if err = database.checkDeleteSafe(ctx, targetPath); err != nil {
			return err
		}
	}
	if options.DryRun {
		return nil
	}
	if info.Schedule == ScheduleDelete {
		return removeWorkingPath(info.Path, keepItem)
	}
	if err = database.resolveDeleteConflicts(ctx, relpath); err != nil {
		return err
	}
	return database.deleteVersioned(ctx, targetPath, relpath, info.Kind, options.KeepLocal, keepItem, fn)
}

// keepsOtherKind reports whether an item in the place of a versioned directory stays, because it is not that directory.
// svn fails on a directory in the place of a file only after it has changed the database.
// It also deletes through a symlink in the place of a directory above, which is an error here.
func (database *Database) keepsOtherKind(info *Info) (bool, error) {
	if err := database.rejectSymlinkParents([]string{info.RelativePath}); err != nil {
		return false, err
	}
	stat, err := os.Lstat(info.Path)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return true, nil // Nothing to remove.
	}
	if err != nil {
		return false, fmt.Errorf("inspect %s: %w", info.Path, err)
	}
	if info.Kind == svn.NodeFile && stat.IsDir() {
		return false, svn.NewError(svn.ErrNodeUnexpectedKind, fmt.Sprintf("'%s' is in the way of the resource actually under version control", info.Path))
	}
	return info.Kind == svn.NodeDir && !stat.IsDir(), nil
}

func (database *Database) deleteUnversioned(ctx context.Context, relpath string, options DeleteOptions) error {
	if options.KeepLocal {
		return nil
	}
	if !options.Force {
		return svn.NewError(svn.ErrUnversionedResource, fmt.Sprintf("'%s' is not under version control", filepath.Join(database.wcRoot, relpath)))
	}
	for current := relpath; current != ""; current = svnpath.RelpathDirname(current) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if strings.EqualFold(path.Base(current), ".svn") {
			return svn.ErrReservedFilenameSpecified
		}
		name := filepath.Join(database.wcRoot, filepath.FromSlash(current))
		st, err := os.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			return svn.NewError(svn.ErrBadFilename, fmt.Sprintf("'%s' does not exist", name))
		}
		if err != nil {
			return fmt.Errorf("stat unversioned path %q: %w", current, err)
		}
		if current != relpath && !st.IsDir() {
			return svn.ErrWCObstructedUpdate
		}
	}
	if options.DryRun {
		return nil
	}
	if err := os.Remove(filepath.Join(database.wcRoot, filepath.FromSlash(relpath))); err != nil {
		return fmt.Errorf("remove unversioned path %q: %w", relpath, err)
	}
	return nil
}

func (database *Database) checkDeleteTarget(ctx context.Context, info *Info, relpath, targetPath string) error {
	if info.Presence == PresenceNotPresent && info.Conflict != nil && info.Kind == svn.NodeNone {
		return svn.NewError(svn.ErrUnversionedResource, fmt.Sprintf("'%s' is not under version control", info.Path))
	}
	if info.FileExternal {
		return svn.NewError(svn.ErrWCCannotDeleteFileExternal, fmt.Sprintf("Cannot remove the external at '%s'; please edit or delete the svn:externals property on '%s'", info.Path, filepath.Dir(info.Path)))
	}
	if info.Presence == PresenceServerExcluded {
		return svn.NewError(svn.ErrWCPathUnexpectedStatus, fmt.Sprintf("Cannot delete '%s' as it is excluded by server", info.Path))
	}
	if info.Kind == svn.NodeDir {
		var hidden string
		err := database.sql.QueryRowContext(ctx, `SELECT local_relpath FROM NODES_BASE WHERE wc_id=? AND presence='server-excluded' AND local_relpath LIKE ? ESCAPE '#' LIMIT 1`, database.wcID, descendantPattern(relpath)).Scan(&hidden)
		if err == nil {
			return svn.NewError(svn.ErrWCPathUnexpectedStatus, fmt.Sprintf("Cannot delete '%s' as '%s' is excluded by server", info.Path, filepath.Join(database.wcRoot, filepath.FromSlash(hidden))))
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return sqlTargetError("check excluded descendants of", relpath, err)
		}
	}
	if info.RepositoryPath == "" && info.Schedule == ScheduleNormal {
		return svn.NewError(svn.ErrWCPathUnexpectedStatus, fmt.Sprintf("'%s' represents the repository root and cannot be deleted", targetPath))
	}
	return nil
}

func (database *Database) resolveDeleteConflicts(ctx context.Context, relpath string) error {
	paths, err := database.conflictVictims(ctx, relpath)
	if err != nil {
		return err
	}
	for _, p := range paths {
		if err = database.resolveWithChoice(ctx, p, ConflictWorking); err != nil {
			return err
		}
	}
	return nil
}

func (database *Database) deleteVersioned(ctx context.Context, targetPath, relpath string, kind svn.NodeKind, keepLocal, keepItem bool, fn notify.Func) error {
	deleted, err := database.deleteNodes(ctx, relpath, fn != nil && kind == svn.NodeDir, keepLocal)
	if err != nil {
		return err
	}
	if _, err := database.sql.ExecContext(ctx, "UPDATE ACTUAL_NODE SET properties=NULL WHERE wc_id=? AND (local_relpath=? OR local_relpath LIKE ? ESCAPE '#')", database.wcID, relpath, descendantPattern(relpath)); err != nil {
		return sqlTargetError("clear working properties of", relpath, err)
	}
	// A deleted addition leaves no node, so prune its ACTUAL_NODE row. Match
	// svn 1.15.0 by checking any NODES row (including a not-present BASE row
	// left after committing a prior deletion without updating the parent).
	if _, err := database.sql.ExecContext(ctx, `DELETE FROM ACTUAL_NODE WHERE wc_id=? AND (local_relpath=? OR local_relpath LIKE ? ESCAPE '#')
 AND NOT EXISTS (SELECT 1 FROM NODES n WHERE n.wc_id=ACTUAL_NODE.wc_id AND n.local_relpath=ACTUAL_NODE.local_relpath)`, database.wcID, relpath, descendantPattern(relpath)); err != nil {
		return sqlTargetError("clear changelists of", relpath, err)
	}
	rootPath := filepath.Join(database.wcRoot, filepath.FromSlash(relpath)) // targetPath may have ".." after a symlink.
	if err := removeWorkingPath(rootPath, keepItem); err != nil {
		return err
	}
	if fn == nil {
		return nil
	}
	fn(notify.Notify{Action: notify.ActionCommitDeleted, Path: targetPath})
	for _, p := range deleted {
		if p != rootPath {
			fn(notify.Notify{Action: notify.ActionCommitDeleted, Path: p})
		}
	}
	return nil
}

// deleteNodes hides a node and forgets the externals below it, or does neither. With list it returns the nodes that were present.
func (database *Database) deleteNodes(ctx context.Context, relpath string, list, keepLocal bool) ([]string, error) {
	if err := database.acquireTxGate(ctx); err != nil {
		return nil, err
	}
	defer database.releaseTxGate()
	if _, err := database.sql.ExecContext(ctx, `SAVEPOINT delete_nodes`); err != nil {
		return nil, sqlTargetError("create savepoint to delete", relpath, err)
	}
	released := false
	defer func() {
		if !released {
			noCancel := context.WithoutCancel(ctx)
			_, _ = database.sql.ExecContext(noCancel, `ROLLBACK TO delete_nodes`)
			_, _ = database.sql.ExecContext(noCancel, `RELEASE delete_nodes`)
		}
	}()
	if err := database.unregisterExternalsBelow(ctx, relpath, keepLocal); err != nil {
		return nil, err
	}
	var deleted []string
	if list {
		var err error
		if deleted, err = database.presentPaths(ctx, relpath); err != nil {
			return nil, err
		}
	}
	if err := database.insertDeleteLayer(ctx, relpath); err != nil {
		return nil, err
	}
	if _, err := database.sql.ExecContext(ctx, `RELEASE delete_nodes`); err != nil {
		return nil, sqlTargetError("release savepoint to delete", relpath, err)
	}
	released = true
	return deleted, nil
}

// unregisterExternalsBelow forgets the externals of a deleted folder, but not the folders that stay on disk with keepDirs.
// Otherwise a later update removes whatever is at their paths by then.
//
// Ported from subversion/libsvn_wc/wc_db.c (1.15.0): delete_node.
func (database *Database) unregisterExternalsBelow(ctx context.Context, relpath string, keepDirs bool) error {
	if _, err := database.sql.ExecContext(ctx, `DELETE FROM NODES WHERE wc_id=? AND local_relpath LIKE ? ESCAPE '#' AND op_depth=0 AND file_external=1`, database.wcID, descendantPattern(relpath)); err != nil {
		return sqlTargetError("delete file externals under", relpath, err)
	}
	_, err := database.sql.ExecContext(ctx, `DELETE FROM EXTERNALS WHERE wc_id=? AND local_relpath LIKE ? ESCAPE '#' AND (kind<>'dir' OR NOT ?)`, database.wcID, descendantPattern(relpath), keepDirs)
	return sqlTargetError("delete external registrations under", relpath, err)
}

func removeWorkingPath(name string, keepLocal bool) error {
	if keepLocal {
		return nil
	}
	if err := os.RemoveAll(name); err != nil {
		return fmt.Errorf("remove working path %q: %w", name, err)
	}
	return nil
}

func (database *Database) checkDeleteSafe(ctx context.Context, targetPath string) error {
	return database.Status(ctx, targetPath, StatusOptions{Depth: svn.DepthInfinity, NoIgnore: true}, func(status *Status) error {
		// delete.c: a tree conflict alone is no local modification.
		onlyTree := status.TreeConflicted && status.Conflict != nil && !status.Conflict.Text && !status.Conflict.Property
		unsafe := status.TextStatus == StatusModified || status.PropertyStatus == StatusModified || status.Conflicted && !onlyTree ||
			(status.NodeStatus == StatusAdded || status.NodeStatus == StatusReplaced) && !status.Copied && status.Kind != svn.NodeDir ||
			status.NodeStatus == StatusObstructed || status.NodeStatus == StatusUnversioned || status.NodeStatus == StatusExternal || status.NodeStatus == StatusIgnored
		switch {
		case !unsafe:
			return nil
		case status.NodeStatus == StatusObstructed:
			return svn.NewError(svn.ErrNodeUnexpectedKind, fmt.Sprintf("'%s' is in the way of the resource actually under version control", status.Path))
		case status.NodeStatus == StatusUnversioned || status.NodeStatus == StatusExternal || status.NodeStatus == StatusIgnored:
			return svn.NewError(svn.ErrUnversionedResource, fmt.Sprintf("'%s' is not under version control", status.Path))
		default:
			return svn.NewError(svn.ErrClientModified, fmt.Sprintf("'%s' has local modifications -- commit or revert them first", status.Path))
		}
	})
}

func (database *Database) insertDeleteLayer(ctx context.Context, relpath string) error {
	opDepth := relpathDepth(relpath)
	if opDepth == 0 {
		return svn.ErrWCInvalidOpOnCwd
	}
	// Deleting a copied child must leave the parent copy layer below it.
	if _, err := database.sql.ExecContext(ctx, `SAVEPOINT insert_delete_layer`); err != nil {
		return sqlTargetError("create delete savepoint for", relpath, err)
	}
	released := false
	defer func() {
		if !released {
			noCancel := context.WithoutCancel(ctx)
			_, _ = database.sql.ExecContext(noCancel, `ROLLBACK TO insert_delete_layer`)
			_, _ = database.sql.ExecContext(noCancel, `RELEASE insert_delete_layer`)
		}
	}()
	descendants := descendantPattern(relpath)
	// Removing the destination breaks the move, not the source deletion.
	if _, err := database.sql.ExecContext(ctx, `UPDATE NODES SET moved_to=NULL WHERE wc_id=? AND (moved_to=? OR moved_to LIKE ? ESCAPE '#')`, database.wcID, relpath, descendants); err != nil {
		return sqlTargetError("clear moves to", relpath, err)
	}
	// Keep move-out links when an enclosing delete subsumes a child delete.
	if _, err := database.sql.ExecContext(ctx, `UPDATE NODES AS n SET op_depth=?1 WHERE wc_id=?2 AND local_relpath LIKE ?3 ESCAPE '#'
 AND op_depth>?1 AND presence='base-deleted' AND moved_to IS NOT NULL AND moved_to NOT LIKE ?3 ESCAPE '#'
 AND NOT EXISTS(SELECT 1 FROM NODES x WHERE x.wc_id=n.wc_id AND x.local_relpath=n.local_relpath AND x.op_depth>=?1 AND x.op_depth<n.op_depth)`, opDepth, database.wcID, descendants); err != nil {
		return sqlTargetError("preserve outgoing moves under", relpath, err)
	}
	if _, err := database.sql.ExecContext(ctx, `DELETE FROM NODES WHERE wc_id=? AND
 (local_relpath=? OR local_relpath LIKE ? ESCAPE '#') AND op_depth>=? AND NOT (op_depth=? AND presence='base-deleted' AND moved_to IS NOT NULL)`, database.wcID, relpath, descendants, opDepth, opDepth); err != nil {
		return sqlTargetError("delete working layers under", relpath, err)
	}
	if _, err := database.sql.ExecContext(ctx, `INSERT OR REPLACE INTO NODES
		(wc_id, local_relpath, op_depth, parent_relpath, presence, kind)
		SELECT wc_id, local_relpath, ?, parent_relpath, 'base-deleted', kind FROM NODES_CURRENT
		WHERE wc_id=? AND presence IN ('normal','incomplete') AND (local_relpath=? OR local_relpath LIKE ? ESCAPE '#')`, opDepth, database.wcID, relpath, descendants); err != nil {
		return sqlTargetError("insert delete layer for", relpath, err)
	}
	if _, err := database.sql.ExecContext(ctx, `RELEASE insert_delete_layer`); err != nil {
		return sqlTargetError("release delete savepoint for", relpath, err)
	}
	released = true
	return nil
}

// libsvn_wc/props.c: force skips MIME/EOL checks, not kind or structural validation.
func canonicalWCProperty(info *Info, name string, value []byte, force bool) ([]byte, error) {
	if !props.ValidPropertyName(name) {
		return nil, svn.ErrClientPropertyName
	}
	if name == props.Externals && info.Kind == svn.NodeDir {
		return canonicalExternals(info.Path, value)
	}
	if force && info.Kind == svn.NodeFile && (name == props.MIMEType || name == props.EOLStyle) {
		return value, nil
	}
	if name == props.Mergeinfo {
		value = absoluteMergeinfoPaths(value)
	}
	canonical, err := canonicalNodeProperty(info, name, value, force)
	if err != nil {
		return nil, err
	}
	switch name {
	case props.Ignore, props.GlobalIgnores, props.AutoProps:
		return lineProperty(canonical), nil
	case props.Keywords, props.MIMEType:
		return []byte(strings.TrimSpace(string(value))), nil
	case props.EOLStyle:
		if err = checkEOLStyle(info); err != nil {
			return nil, err
		}
	case props.Mergeinfo:
		if err = checkMergeinfoInheritance(info, canonical); err != nil {
			return nil, err
		}
	}
	return canonical, nil
}

func canonicalExternals(target string, value []byte) ([]byte, error) {
	definitions, err := parseExternals(string(value), target)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(definitions))
	for _, d := range definitions {
		if seen[d.LocalPath] {
			return nil, svn.NewError(svn.ErrWCDuplicateExternalsTarget, fmt.Sprintf("Invalid svn:externals property on '%s': target '%s' appears more than once", target, d.LocalPath))
		}
		seen[d.LocalPath] = true
	}
	return lineProperty(value), nil
}

func absoluteMergeinfoPaths(value []byte) []byte {
	result := make([]byte, 0, len(value))
	for line := range strings.SplitAfterSeq(string(value), "\n") {
		if line != "" && line != "\n" && !strings.HasPrefix(line, "/") {
			result = append(result, '/')
		}
		result = append(result, line...)
	}
	return result
}

func canonicalNodeProperty(info *Info, name string, value []byte, force bool) ([]byte, error) {
	canonical, err := props.Canonicalize(name, value, info.Kind)
	if errors.Is(err, svn.ErrClientPropertyName) {
		if force {
			return value, nil
		}
		return nil, svn.NewError(svn.ErrClientPropertyName, fmt.Sprintf("'%s' is not a valid svn: property name; use '--force' to set it", name))
	}
	if errors.Is(err, svn.ErrBadPropKind) {
		kind := "file"
		if info.Kind == svn.NodeDir {
			kind = "directory"
		}
		return nil, svn.Wrap(svn.ErrIllegalTarget, fmt.Sprintf("Cannot set '%s' on a %s ('%s')", name, kind, info.Path), err)
	}
	return canonical, err
}

func checkEOLStyle(info *Info) error {
	if props.IsBinaryMIMEType(string(info.WorkingProperties[props.MIMEType])) {
		return svn.NewError(svn.ErrIllegalTarget, fmt.Sprintf("Can't set '%s': file '%s' has binary mime type property", props.EOLStyle, info.Path))
	}
	f, err := os.Open(info.Path)
	if err != nil {
		return fmt.Errorf("open %q to check line endings: %w", info.Path, err)
	}
	defer f.Close()
	err = props.Translate(f, io.Discard, "LF", nil, false, false)
	if errors.Is(err, svn.ErrIOInconsistentEol) {
		return svn.Wrap(svn.ErrIllegalTarget, fmt.Sprintf("File '%s' has inconsistent newlines", info.Path), err)
	}
	return err
}

func checkMergeinfoInheritance(info *Info, canonical []byte) error {
	if info.Kind == svn.NodeDir || !strings.Contains(string(canonical), "*") {
		return nil
	}
	for line := range strings.SplitSeq(string(canonical), "\n") {
		if strings.Contains(line[strings.LastIndexByte(line, ':')+1:], "*") {
			return svn.NewError(svn.ErrMergeinfoParseError, fmt.Sprintf("Cannot set non-inheritable mergeinfo on a non-directory ('%s')", info.Path))
		}
	}
	return nil
}

func lineProperty(value []byte) []byte {
	text := strings.ReplaceAll(strings.ReplaceAll(string(value), "\r\n", "\n"), "\r", "\n")
	if !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	return []byte(text)
}

// SetProperty sets a working property or deletes it when value is nil.
func (database *Database) SetProperty(ctx context.Context, targetPath, name string, value []byte, force bool) error {
	info, err := database.Info(ctx, targetPath)
	if err != nil {
		return err
	}
	if info.Schedule == ScheduleDelete || info.absent() {
		return svn.Wrap(svn.ErrWCInvalidSchedule, fmt.Sprintf("Can't set properties on '%s': invalid status for updating properties.", info.Path), svn.ErrWCPathNotFound)
	}
	if value != nil {
		value, err = canonicalWCProperty(info, name, value, force)
		if err != nil {
			return err
		}
	}
	properties := info.WorkingProperties.Clone()
	if properties == nil {
		properties = svn.Props{}
	}
	setPropertyValue(properties, name, value, value != nil)
	if info.OperationDepth > 0 && info.Schedule == ScheduleAdd && !info.Copied {
		_, err = database.sql.ExecContext(ctx, `UPDATE NODES SET properties=? WHERE wc_id=? AND local_relpath=? AND op_depth=?`, propertyBytes(properties), database.wcID, info.RelativePath, info.OperationDepth)
	} else {
		var stored any // NULL: as in svn, restoring the base properties is not a modification
		if !propsEqual(properties, info.BaseProperties) {
			stored = propertyBytes(properties)
		}
		parent := svnpath.RelpathDirname(info.RelativePath)
		_, err = database.sql.ExecContext(ctx, `INSERT INTO ACTUAL_NODE (wc_id, local_relpath, parent_relpath, properties)
		VALUES (?, ?, ?, ?) ON CONFLICT(wc_id, local_relpath) DO UPDATE SET properties=excluded.properties`, database.wcID, info.RelativePath, nullableParent(info.RelativePath, parent), stored)
	}
	if err == nil && info.Kind == svn.NodeFile && (name == props.Executable || name == props.NeedsLock && value == nil) {
		return database.syncFileFlags(ctx, info.RelativePath)
	}
	return sqlTargetError("set working property on", info.RelativePath, err)
}

// SetChangelist assigns a changelist or removes the assignment for an empty name.
func (database *Database) SetChangelist(ctx context.Context, targetPath, changelist string) error {
	relpath, err := database.localRelpath(targetPath)
	if err != nil {
		return err
	}
	if changelist == "" {
		_, err = database.sql.ExecContext(ctx, `UPDATE ACTUAL_NODE SET changelist=NULL WHERE wc_id=? AND local_relpath=?`, database.wcID, relpath)
	} else {
		parent := svnpath.RelpathDirname(relpath)
		_, err = database.sql.ExecContext(ctx, `INSERT INTO ACTUAL_NODE (wc_id, local_relpath, parent_relpath, changelist)
			VALUES (?, ?, ?, ?) ON CONFLICT(wc_id, local_relpath) DO UPDATE SET changelist=excluded.changelist`, database.wcID, relpath, nullableParent(relpath, parent), changelist)
	}
	return sqlTargetError("set changelist on", relpath, err)
}

func relpathDepth(relpath string) int {
	if relpath == "" {
		return 0
	}
	return strings.Count(relpath, "/") + 1
}

func escapeLike(value string) string {
	value = strings.ReplaceAll(value, "#", "##")
	value = strings.ReplaceAll(value, "%", "#%")
	return strings.ReplaceAll(value, "_", "#_")
}

func descendantPattern(relpath string) string {
	if relpath == "" {
		return "%"
	}
	return escapeLike(relpath) + "/%"
}

type nodeScanner interface {
	Scan(...any) error
}

func scanNode(scanner nodeScanner, node *nodeRow) error {
	return scanner.Scan(&node.relpath, &node.opDepth, &node.reposID, &node.reposPath, &node.revision, &node.presence,
		&node.movedHere, &node.movedTo, &node.kind, &node.properties, &node.depth, &node.checksum, &node.symlinkTarget,
		&node.changedRevision, &node.changedDate, &node.changedAuthor, &node.translatedSize, &node.lastModified, &node.fileExternal)
}

// copySourceTree is copyTree, but as in svn a copy of an item that is missing on disk is missing too.
func copySourceTree(source, destination string, markers map[string]bool, moving bool) error {
	if _, err := os.Lstat(source); !moving && (errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)) {
		return nil
	}
	return copyTree(source, destination, markers)
}

func copyTree(source, destination string, markers map[string]bool) error {
	if markers[source] {
		return nil
	}
	info, err := os.Lstat(source)
	if err != nil {
		return fmt.Errorf("stat copy source %q: %w", source, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return copyTreeSymlink(source, destination)
	}
	if !info.IsDir() {
		return copyFile(source, destination, info.Mode().Perm())
	}
	if err = os.MkdirAll(destination, info.Mode().Perm()); err != nil {
		return fmt.Errorf("create copy directory %q: %w", destination, err)
	}
	entries, err := os.ReadDir(source)
	if err != nil {
		return fmt.Errorf("read copy directory %q: %w", source, err)
	}
	for _, entry := range entries {
		if entry.Name() == ".svn" {
			continue
		}
		if err := copyTree(filepath.Join(source, entry.Name()), filepath.Join(destination, entry.Name()), markers); err != nil {
			return err
		}
	}
	return nil
}

func copyTreeSymlink(source, destination string) error {
	target, err := os.Readlink(source)
	if err != nil {
		return fmt.Errorf("read copy symlink %q: %w", source, err)
	}
	if err = os.Symlink(target, destination); err != nil {
		return fmt.Errorf("create copied symlink %q: %w", destination, err)
	}
	return nil
}
