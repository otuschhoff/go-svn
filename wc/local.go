package wc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

// AddOptions controls recursion, ignored paths, and automatic properties for Add.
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

// DeleteOptions controls whether to keep working files or override local modification checks.
type DeleteOptions struct {
	KeepLocal bool
	Force     bool
}

// RevertOptions selects the changes to revert and how to report affected paths.
type RevertOptions struct {
	Depth       svn.Depth
	RemoveAdded bool
	Changelists []string
	Notify      func(path string)
	Skip        func(path string)
}

// Add schedules a local path for version control, recursing by default.
func (database *Database) Add(ctx context.Context, targetPath string, options AddOptions) error {
	relpath, err := database.localRelpath(targetPath)
	if err != nil {
		return err
	}
	for _, part := range strings.Split(relpath, "/") {
		if strings.EqualFold(part, ".svn") {
			return errctx.Wrap("validate add path", svn.NewError(svn.ErrReservedFilenameSpecified, fmt.Sprintf("'%s' is a reserved name", part)))
		}
	}
	if info, infoIncludingConflictsErr := database.InfoIncludingConflicts(ctx, targetPath); infoIncludingConflictsErr == nil && info.Conflict != nil && info.Conflict.Tree {
		return errctx.Wrap("check add conflicts", svn.NewError(svn.ErrWCFoundConflict, fmt.Sprintf("'%s' is an existing item in conflict; please mark the conflict as resolved before adding a new item here", targetPath)))
	}
	stat, err := os.Lstat(targetPath)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: '%s' not found", svn.ErrWCPathNotFound, targetPath)
	}
	if err != nil {
		return errctx.Wrap("inspect add target", err)
	}
	if parentErr := database.ensureAddParent(ctx, targetPath, relpath, options); parentErr != nil {
		return parentErr
	}
	if options.Depth == svn.DepthUnknown {
		options.Depth = svn.DepthInfinity
	}
	return database.addPath(ctx, relpath, stat, options)
}

func (database *Database) ensureAddParent(ctx context.Context, targetPath, relpath string, options AddOptions) error {
	parentRelpath := path.Dir(relpath)
	if parentRelpath == "." {
		parentRelpath = ""
	}
	parent, err := database.Info(ctx, filepath.Join(database.wcRoot, filepath.FromSlash(parentRelpath)))
	if (err != nil || parent.Kind != svn.NodeDir) && options.Parents {
		if addParentsErr := database.addParents(ctx, parentRelpath, options.Notify); addParentsErr != nil {
			return addParentsErr
		}
		parent, err = database.Info(ctx, filepath.Join(database.wcRoot, filepath.FromSlash(parentRelpath)))
	}
	if err != nil || parent.Kind != svn.NodeDir {
		return fmt.Errorf("%w: parent of %s is not versioned", svn.ErrWCPathNotFound, targetPath)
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
			return errctx.Wrap("check versioned add target", svn.NewError(svn.ErrEntryExists, fmt.Sprintf("'%s' is already under version control", name)))
		}
	} else if scheduleAddErr := database.scheduleAdd(ctx, relpath, stat, options); scheduleAddErr != nil {
		return scheduleAddErr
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
		return errctx.Wrap("list directory for add", err)
	}
	for _, entry := range entries {
		if skipAddEntry(name, entry) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return errctx.Wrap("inspect add entry", err)
		}
		if filesOnly && info.IsDir() {
			continue
		}
		childRelpath := path.Join(relpath, entry.Name())
		if !options.NoIgnore && database.isIgnored(ctx, childRelpath, options.GlobalIgnores) {
			continue
		}
		if err := database.addPath(ctx, childRelpath, info, options); err != nil {
			return err
		}
	}
	return nil
}

func skipAddEntry(parent string, entry os.DirEntry) bool {
	if entry.Name() == ".svn" {
		return true
	}
	if !entry.IsDir() {
		return false
	}
	_, err := os.Lstat(filepath.Join(parent, entry.Name(), ".svn"))
	return err == nil
}

func (database *Database) scheduleAdd(ctx context.Context, relpath string, stat os.FileInfo, options AddOptions) error {
	kind := "file"
	nodeDepth := ""
	properties := make(svn.Props)
	if stat.IsDir() {
		kind, nodeDepth = "dir", svn.DepthInfinity.String()
	} else if err := database.addFileProperties(ctx, relpath, stat.Mode(), options, properties); err != nil {
		return err
	}
	parent := path.Dir(relpath)
	if parent == "." {
		parent = ""
	}
	_, err := database.sql.ExecContext(ctx, `INSERT INTO NODES
		(wc_id, local_relpath, op_depth, parent_relpath, presence, kind, properties, depth)
		VALUES (?, ?, ?, ?, 'normal', ?, ?, NULLIF(?, ''))
		ON CONFLICT(wc_id, local_relpath, op_depth) DO UPDATE SET presence='normal', kind=excluded.kind, properties=excluded.properties`,
		database.wcID, relpath, relpathDepth(relpath), parent, kind, propertyBytes(properties), nodeDepth)
	if err == nil && stat.IsDir() {
		err = database.SetChangelist(ctx, filepath.Join(database.wcRoot, filepath.FromSlash(relpath)), "")
	}
	if err == nil && options.Notify != nil {
		k := svn.NodeFile
		if stat.IsDir() {
			k = svn.NodeDir
		}
		options.Notify(notify.Notify{Action: notify.ActionCommitAdded, Path: filepath.Join(database.wcRoot, filepath.FromSlash(relpath)), Kind: k, MimeType: string(properties[props.MIMEType])})
	}
	return errctx.Wrap("schedule addition", err)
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
		applyAutoProps(relpath, options.AutoProps, properties)
		if err := database.inheritedAutoProps(ctx, relpath, properties, options.ConfigAutoProps); err != nil {
			return err
		}
	}
	if options.DetectMIMEType && len(properties[props.MIMEType]) == 0 {
		if err := database.detectAddMIMEType(relpath, properties); err != nil {
			return err
		}
	}
	if mode&0o100 != 0 {
		properties[props.Executable] = []byte("*")
	}
	if style, ok := properties[props.EOLStyle]; ok {
		info := &Info{Path: filepath.Join(database.wcRoot, filepath.FromSlash(relpath)), Kind: svn.NodeFile, WorkingProperties: properties}
		_, err := canonicalWCProperty(info, props.EOLStyle, style, false)
		return err
	}
	return nil
}

func applyAutoProps(relpath string, patterns map[string]svn.Props, properties svn.Props) {
	for pattern, values := range patterns {
		if matched, _ := path.Match(strings.ToLower(pattern), strings.ToLower(path.Base(relpath))); matched {
			for name, value := range values {
				properties[name] = append([]byte(nil), value...)
			}
		}
	}
}

func (database *Database) detectAddMIMEType(relpath string, properties svn.Props) error {
	file, err := os.Open(filepath.Join(database.wcRoot, filepath.FromSlash(relpath)))
	if err != nil {
		return errctx.Wrap("open file for MIME detection", err)
	}
	data, readErr := io.ReadAll(io.LimitReader(file, 8192))
	_ = file.Close()
	if readErr != nil {
		return errctx.Wrap("read file for MIME detection", readErr)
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
	for index := len(missing) - 1; index >= 0; index-- {
		stat, err := os.Stat(filepath.Join(database.wcRoot, filepath.FromSlash(missing[index])))
		if err != nil || !stat.IsDir() {
			return fmt.Errorf("%w: missing parent %s", svn.ErrWCPathNotFound, missing[index])
		}
		if err := database.addPath(ctx, missing[index], stat, AddOptions{Depth: svn.DepthEmpty, Notify: fn}); err != nil {
			return err
		}
	}
	return nil
}

// Mkdir creates and schedules a directory, optionally including missing parents.
func (database *Database) Mkdir(ctx context.Context, targetPath string, parents bool) error {
	return database.MkdirWithNotify(ctx, targetPath, parents, nil)
}

// MkdirWithNotify reports directories as they are scheduled for addition.
func (database *Database) MkdirWithNotify(ctx context.Context, targetPath string, parents bool, fn notify.Func) error {
	mode := os.FileMode(0o755)
	if info, err := database.InfoIncludingConflicts(ctx, targetPath); err == nil && info.Conflict != nil && info.Conflict.Tree {
		return database.Add(ctx, targetPath, AddOptions{})
	}
	var err error
	if parents {
		err = os.MkdirAll(targetPath, mode)
	} else {
		err = os.Mkdir(targetPath, mode)
	}
	if err != nil {
		return errctx.Wrap("create working directory", err)
	}
	return database.Add(ctx, targetPath, AddOptions{Depth: svn.DepthEmpty, Parents: parents, Notify: fn})
}

// Copy copies a versioned path and its local changes with history.
func (database *Database) Copy(ctx context.Context, sourcePath, destinationPath string) error {
	return database.CopyWithParents(ctx, sourcePath, destinationPath, false, nil)
}

// CopyWithParents optionally creates missing parent directories and reports them to fn.
func (database *Database) CopyWithParents(ctx context.Context, sourcePath, destinationPath string, parents bool, fn notify.Func) error {
	return database.copyWithParents(ctx, sourcePath, destinationPath, parents, false, fn)
}

func (database *Database) copyWithParents(ctx context.Context, sourcePath, destinationPath string, parents, moving bool, fn notify.Func) error {
	sourceRelpath, err := database.localRelpath(sourcePath)
	if err != nil {
		return err
	}
	dst := database
	root, err := FindRoot(ctx, filepath.Dir(destinationPath))
	if err != nil {
		return err
	}
	if root != database.wcRoot {
		dst, err = Open(ctx, filepath.Dir(destinationPath), Options{Writable: true, Callbacks: database.callbacks})
		if err != nil {
			return err
		}
		defer func() { _ = dst.Close() }()
		if dst.RepositoryUUID() != database.RepositoryUUID() {
			return errctx.Wrap("check copy repository", svn.NewError(svn.ErrWCInvalidSchedule, fmt.Sprintf("Cannot copy to '%s', as it is not from repository '%s'", destinationPath, database.RepositoryRoot())))
		}
	}
	destinationRelpath, err := dst.localRelpath(destinationPath)
	if err != nil {
		return err
	}
	srcAbs := filepath.Join(database.wcRoot, filepath.FromSlash(sourceRelpath))
	dstAbs := filepath.Join(dst.wcRoot, filepath.FromSlash(destinationRelpath))
	rel, err := filepath.Rel(srcAbs, dstAbs)
	if destinationRelpath == "" || err == nil && filepath.IsLocal(rel) {
		return errctx.Wrap("check copy destination", svn.NewError(svn.ErrUnsupportedFeature, fmt.Sprintf("Cannot copy path '%s' into its own child '%s'", sourcePath, destinationPath)))
	}
	source, err := database.copySource(ctx, sourcePath)
	if err != nil {
		return err
	}
	op := localCopy{src: database, dst: dst, sourceRelpath: sourceRelpath, destinationRelpath: destinationRelpath, moving: moving}
	return op.run(ctx, source, dstAbs, parents, fn)
}

func (database *Database) copySource(ctx context.Context, sourcePath string) (*Info, error) {
	source, err := database.Info(ctx, sourcePath)
	if errors.Is(err, svn.ErrWCPathNotFound) {
		return nil, errctx.Wrap("locate copy source", svn.NewError(svn.ErrWCPathNotFound, fmt.Sprintf("Path '%s' does not exist", sourcePath)))
	}
	if err != nil {
		return nil, err
	}
	if source.Schedule == ScheduleDelete {
		return nil, errctx.Wrap("check copy source schedule", svn.NewError(svn.ErrWCPathNotFound, fmt.Sprintf("Path '%s' does not exist", source.Path)))
	}
	if source.Presence == PresenceServerExcluded {
		return nil, errctx.Wrap("check copy source access", svn.NewError(svn.ErrWCPathUnexpectedStatus, fmt.Sprintf("Cannot copy '%s' excluded by server", source.Path)))
	}
	if source.Presence != PresenceNormal {
		return nil, errctx.Wrap("check copy source status", svn.NewError(svn.ErrWCPathUnexpectedStatus, fmt.Sprintf("Cannot handle status of '%s'", sourcePath)))
	}
	return source, nil
}

// A local copy may span working copies, but both ends must use the same repository.
type localCopy struct {
	src, dst                          *Database
	sourceRelpath, destinationRelpath string
	moving                            bool
	actual                            map[string][]byte  // source properties for cross-WC copies
	origins                           map[string]nodeRow // destination layers indexed by copied path
}

func (op *localCopy) run(ctx context.Context, source *Info, dstAbs string, parents bool, fn notify.Func) error {
	var events []notify.Notify
	if err := op.dst.prepareCopyDestination(ctx, op.destinationRelpath, parents, &events); err != nil {
		return err
	}
	if fn != nil {
		for _, event := range events {
			fn(event)
		}
	}
	markers, err := op.src.copyExclusions(ctx, op.sourceRelpath, source.Kind)
	if err != nil {
		return err
	}
	nodes, err := op.src.copySourceNodes(ctx, op.sourceRelpath, markers)
	if err != nil {
		return err
	}
	nodes, partial := op.copyableNodes(nodes, markers)
	if partial != nil && op.moving {
		return partial
	}
	if op.src != op.dst {
		nodes, err = op.crossWCLayers(ctx, nodes)
		if err != nil {
			return err
		}
	}
	if err = copyTree(source.Path, dstAbs, markers); err != nil {
		return err
	}
	if err = op.writeMetadata(ctx, nodes); err != nil {
		return err
	}
	if err = op.syncDestination(ctx, dstAbs); err != nil {
		return err
	}
	return partial
}

func (database *Database) copyExclusions(ctx context.Context, sourceRelpath string, kind svn.NodeKind) (map[string]bool, error) {
	victims, err := database.conflictVictims(ctx, sourceRelpath)
	if err != nil {
		return nil, err
	}
	markers := map[string]bool{}
	if kind == svn.NodeDir {
		if err = database.excludeDirectoryExternals(ctx, sourceRelpath, markers); err != nil {
			return nil, err
		}
	}
	for _, p := range victims {
		info, err := database.InfoIncludingConflicts(ctx, p)
		if err != nil {
			return nil, err
		}
		if c := info.Conflict; c != nil {
			for _, marker := range []string{c.OldPath, c.NewPath, c.WorkingPath, c.PropertyPath} {
				markers[marker] = true
			}
		}
	}
	return markers, nil
}

func (database *Database) excludeDirectoryExternals(ctx context.Context, sourceRelpath string, markers map[string]bool) error {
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

func (database *Database) copySourceNodes(ctx context.Context, sourceRelpath string, markers map[string]bool) ([]nodeRow, error) {
	rows, err := database.sql.QueryContext(ctx, `SELECT `+nodeColumns+` FROM NODES_CURRENT WHERE wc_id=? AND (local_relpath=? OR local_relpath LIKE ? ESCAPE '#') ORDER BY local_relpath`, database.wcID, sourceRelpath, descendantPattern(sourceRelpath))
	if err != nil {
		return nil, errctx.Wrap("query copy source nodes", err)
	}
	defer func() { _ = rows.Close() }()
	var nodes []nodeRow
	for rows.Next() {
		var node nodeRow
		if err := scanNode(rows, &node); err != nil {
			return nil, err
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
	return nodes, errctx.Wrap("iterate copy source nodes", rows.Err())
}

// A copy leaves the visited prefix in place on error, but a move must fail before copying.
func (op *localCopy) copyableNodes(nodes []nodeRow, markers map[string]bool) ([]nodeRow, error) {
	for _, node := range nodes {
		if node.presence != string(PresenceServerExcluded) && node.presence != string(PresenceIncomplete) {
			continue
		}
		victim := filepath.Join(op.src.wcRoot, node.relpath)
		var partial error
		switch {
		case node.presence == string(PresenceServerExcluded):
			partial = svn.NewError(svn.ErrWCPathUnexpectedStatus, fmt.Sprintf("Cannot copy '%s' excluded by server", victim))
		case node.kind == "unknown":
			partial = svn.NewError(svn.ErrNodeUnexpectedKind, fmt.Sprintf("cannot handle node kind for '%s'", victim))
		default:
			partial = svn.NewError(svn.ErrWCPathUnexpectedStatus, fmt.Sprintf("Cannot handle status of '%s'", victim))
		}
		if !op.moving {
			nodes = op.src.partialCopyNodes(nodes, node.relpath, markers)
		}
		return nodes, errctx.Wrap("check copy descendants", partial)
	}
	return nodes, nil
}

// copy.c creates each directory with incomplete placeholders before descending.
func (database *Database) partialCopyNodes(nodes []nodeRow, stop string, markers map[string]bool) []nodeRow {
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

func (op *localCopy) crossWCLayers(ctx context.Context, nodes []nodeRow) ([]nodeRow, error) {
	op.actual = make(map[string][]byte)
	var layers []nodeRow
	for _, node := range nodes {
		if node.presence == string(PresenceBaseDeleted) {
			var lower nodeRow
			err := scanNode(op.src.sql.QueryRowContext(ctx, "SELECT "+nodeColumns+" FROM NODES WHERE wc_id=? AND local_relpath=? AND op_depth<? ORDER BY op_depth DESC LIMIT 1", op.src.wcID, node.relpath, node.opDepth), &lower)
			if err != nil {
				return nil, err
			}
			layers = append(layers, lower)
		}
		layers = append(layers, node)
		row, err := op.src.readActual(ctx, node.relpath)
		if err != nil {
			return nil, err
		}
		if row != nil {
			op.actual[node.relpath] = row.properties
		}
	}
	// Read all source layers before installing anything in the destination.
	for i := range layers {
		if err := op.importLayer(ctx, &layers[i]); err != nil {
			return nil, err
		}
	}
	return layers, nil
}

func (op *localCopy) importLayer(ctx context.Context, node *nodeRow) error {
	if node.reposID != 0 {
		if node.reposID != op.src.repository.ID {
			return svn.ErrWCInvalidSchedule
		}
		node.reposID = op.dst.repository.ID
	}
	if node.checksum == "" {
		return nil
	}
	sum, err := svn.ParseChecksum(node.checksum)
	if err != nil {
		return errctx.Wrap("parse pristine checksum", err)
	}
	if op.src.optional {
		return op.copyOptionalPristine(ctx, sum)
	}
	p, err := op.src.Pristine(ctx, sum)
	if err != nil {
		return err
	}
	if sum.Kind != svn.ChecksumSHA1 || len(sum.Digest) != 20 {
		return svn.ErrWCCorruptTextBase
	}
	file := filepath.Join(op.src.wcRoot, ".svn", "pristine", sum.Hex()[:2], sum.Hex()+".svn-base")
	return op.dst.installPristine(ctx, file, sum, p.MD5, p.Size)
}

func (op *localCopy) copyOptionalPristine(ctx context.Context, sum svn.Checksum) error {
	f, err := op.src.OpenPristine(ctx, sum)
	if err != nil {
		return err
	}
	data, err := io.ReadAll(f)
	_ = f.Close()
	if err != nil {
		return errctx.Wrap("read copy source pristine", err)
	}
	if !sum.Equal(svn.Sum(svn.ChecksumSHA1, data)) {
		return svn.ErrChecksumMismatch
	}
	_, err = op.dst.installPristineBytes(ctx, data)
	return err
}

func (op *localCopy) writeMetadata(ctx context.Context, nodes []nodeRow) error {
	transaction, err := op.dst.sql.BeginTx(ctx, nil)
	if err != nil {
		return errctx.Wrap("begin copy transaction", err)
	}
	defer func() { _ = transaction.Rollback() }()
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
			return errctx.Wrap("redirect incoming moves", err)
		}
	}
	return errctx.Wrap("commit copied nodes", transaction.Commit())
}

func (op *localCopy) writeNode(ctx context.Context, transaction *sql.Tx, node *nodeRow) error {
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
		return errctx.Wrap("insert copied node", err)
	}
	if op.src == op.dst {
		_, err = transaction.ExecContext(ctx, `INSERT INTO ACTUAL_NODE(wc_id,local_relpath,parent_relpath,properties)
 SELECT wc_id,?,?,properties FROM ACTUAL_NODE WHERE wc_id=? AND local_relpath=? AND properties IS NOT NULL
 ON CONFLICT(wc_id,local_relpath) DO UPDATE SET properties=excluded.properties`, relpath, parent, op.src.wcID, node.relpath)
		return errctx.Wrap("copy working properties", err)
	}
	if data := op.actual[node.relpath]; data != nil && node.presence != string(PresenceBaseDeleted) {
		_, err = transaction.ExecContext(ctx, "INSERT INTO ACTUAL_NODE(wc_id,local_relpath,parent_relpath,properties) VALUES(?,?,?,?) ON CONFLICT(wc_id,local_relpath) DO UPDATE SET properties=excluded.properties", op.dst.wcID, relpath, parent, data)
		return errctx.Wrap("import working properties", err)
	}
	return nil
}

func (op *localCopy) prepareCopyDepth(ctx context.Context, transaction *sql.Tx, node *nodeRow, relpath, parent string) (int, error) {
	depth := relpathDepth(relpath)
	if node.presence == string(PresenceBaseDeleted) {
		// Preserve the copied pristine under a local deletion (wc_db.c).
		copyDepth := relpathDepth(op.destinationRelpath)
		if op.dst == op.src {
			_, err := transaction.ExecContext(ctx, `INSERT INTO NODES(wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,kind,properties,depth,checksum,changed_revision,changed_date,changed_author)
            SELECT wc_id,?,?,?,repos_id,repos_path,revision,presence,kind,properties,depth,checksum,changed_revision,changed_date,changed_author FROM NODES
            WHERE wc_id=? AND local_relpath=? AND op_depth<? ORDER BY op_depth DESC LIMIT 1`, relpath, copyDepth, parent, op.src.wcID, node.relpath, node.opDepth)
			if err != nil {
				return 0, errctx.Wrap("copy layer below deletion", err)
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
				return 0, errctx.Wrap("record mixed-revision placeholder", err)
			}
		}
	}
	return depth, nil
}

func (op *localCopy) copyMoveTarget(ctx context.Context, transaction *sql.Tx, node *nodeRow, relpath string) (sql.NullString, error) {
	// Keep delete markers for children present only in the old tree.
	var movedTo sql.NullString
	if err := transaction.QueryRowContext(ctx, `DELETE FROM NODES WHERE wc_id=? AND local_relpath=? AND op_depth=? AND presence='base-deleted' RETURNING moved_to`, op.dst.wcID, relpath, node.opDepth).Scan(&movedTo); err != nil && err != sql.ErrNoRows {
		return movedTo, errctx.Wrap("read replaced delete marker", err)
	}
	// Move the source of nested moves too, even when the destination stays outside.
	if op.moving && node.relpath != op.sourceRelpath && node.movedTo != "" {
		movedTo = sql.NullString{String: node.movedTo, Valid: true}
		if strings.HasPrefix(node.movedTo, op.sourceRelpath+"/") {
			movedTo.String = op.destinationRelpath + strings.TrimPrefix(node.movedTo, op.sourceRelpath)
		}
		if _, err := transaction.ExecContext(ctx, "UPDATE NODES SET moved_to=NULL WHERE wc_id=? AND local_relpath=? AND moved_to=?", op.src.wcID, node.relpath, node.movedTo); err != nil {
			return movedTo, errctx.Wrap("clear nested move source", err)
		}
	}
	return movedTo, nil
}

func (op *localCopy) syncDestination(ctx context.Context, dstAbs string) error {
	for rel, node := range op.origins {
		if node.kind != "file" || node.presence != "normal" || !strings.Contains(node.properties, props.NeedsLock) {
			continue
		}
		if err := op.dst.syncFileFlags(ctx, rel); err != nil {
			return err
		}
	}
	if err := op.dst.repairTimestamps(ctx, dstAbs); err != nil {
		return err
	}
	return op.dst.syncPristines(ctx)
}

// Move relocates a versioned path, allowing copy-plus-delete for mixed revisions.
// The legacy force flag is ignored.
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
		return errctx.Wrap("check move destination", svn.NewError(svn.ErrUnsupportedFeature, fmt.Sprintf("Cannot move path '%s' into its own child '%s'", filepath.Join(database.wcRoot, sourceRelpath), filepath.Join(database.wcRoot, destinationRelpath))))
	}
	sourceInfo, err := database.moveSource(ctx, sourcePath, destinationPath)
	if err != nil {
		return err
	}
	recordMove := !crossWC
	if sourceInfo.Kind == svn.NodeDir {
		recordMove, err = database.checkDirectoryMove(ctx, sourcePath, sourceRelpath, sourceInfo, recordMove, allowMixed)
		if err != nil {
			return err
		}
	}
	if copyWithParentsErr := database.copyWithParents(ctx, sourcePath, destinationPath, parents, recordMove, fn); copyWithParentsErr != nil {
		return copyWithParentsErr
	}
	if deleteErr := database.Delete(ctx, sourcePath, DeleteOptions{Force: true}); deleteErr != nil {
		return deleteErr
	}
	if !recordMove {
		return nil
	}
	if err := database.moveChangelist(ctx, sourcePath, destinationPath, sourceInfo); err != nil {
		return err
	}
	return database.recordMove(ctx, sourceRelpath, destinationRelpath, sourceInfo)
}

func (database *Database) moveSource(ctx context.Context, sourcePath, destinationPath string) (*Info, error) {
	sourceInfo, err := database.Info(ctx, sourcePath)
	if errors.Is(err, svn.ErrWCPathNotFound) {
		if _, statErr := os.Lstat(sourcePath); errors.Is(statErr, os.ErrNotExist) {
			return nil, errctx.Wrap("locate move source", svn.NewError(svn.ErrWCPathNotFound, fmt.Sprintf("Path '%s' does not exist", sourcePath)))
		}
		return nil, errctx.Wrap("check move source versioning", svn.NewError(svn.ErrWCPathNotFound, fmt.Sprintf("'%s' is not under version control", sourcePath)))
	}
	if err != nil {
		return nil, err
	}
	if sourceInfo.FileExternal {
		return nil, errctx.Wrap("check move source external", svn.NewError(svn.ErrWCCannotMoveFileExternal, fmt.Sprintf("Cannot move the external at '%s'; please edit the svn:externals property on '%s'.", sourceInfo.Path, filepath.Dir(sourceInfo.Path))))
	}
	if sourceInfo.RepositoryPath == "" && sourceInfo.Schedule == ScheduleNormal {
		return nil, errctx.Wrap("check move source root", svn.NewError(svn.ErrWCPathUnexpectedStatus, fmt.Sprintf("'%s' represents the repository root and cannot be moved", sourcePath)))
	}
	if _, err := os.Lstat(sourcePath); err != nil {
		return nil, errctx.Wrap("inspect move source", svn.NewError(svn.ErrWCPathNotFound, fmt.Sprintf("Can't move '%s' to '%s': %v", sourcePath, destinationPath, err)))
	}
	return sourceInfo, nil
}

func (database *Database) checkDirectoryMove(ctx context.Context, sourcePath, sourceRelpath string, sourceInfo *Info, recordMove, allowMixed bool) (bool, error) {
	if recordMove && sourceInfo.Schedule == ScheduleNormal {
		var lo, hi sql.NullInt64
		err := database.sql.QueryRowContext(ctx, `SELECT min(revision),max(revision) FROM NODES_BASE
WHERE wc_id=? AND (local_relpath=? OR (local_relpath>? || '/' AND local_relpath<? || '0'))
AND presence IN ('normal','incomplete') AND file_external IS NULL`, database.wcID, sourceRelpath, sourceRelpath, sourceRelpath).Scan(&lo, &hi)
		if err != nil {
			return false, errctx.Wrap("read subtree revision range", err)
		}
		recordMove = lo.Int64 == hi.Int64
		if !recordMove && !allowMixed {
			return false, errctx.Wrap("check mixed-revision move", svn.NewError(svn.ErrWCMixedRevisions, fmt.Sprintf("Cannot move mixed-revision subtree '%s' [%d:%d]; try updating it first", sourceInfo.Path, lo.Int64, hi.Int64)))
		}
	}
	// copyTree deliberately omits administrative data; never delete a nested WC.
	if err := filepath.WalkDir(sourcePath, func(_ string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.EqualFold(entry.Name(), ".svn") {
			return svn.ErrWCObstructedUpdate
		}
		return ctx.Err()
	}); err != nil {
		if errors.Is(err, svn.ErrWCObstructedUpdate) {
			return false, svn.ErrWCObstructedUpdate
		}
		return false, errctx.Wrap("check for nested working copies", err)
	}
	return recordMove, nil
}

func (database *Database) moveChangelist(ctx context.Context, sourcePath, destinationPath string, sourceInfo *Info) error {
	if sourceInfo.Changelist == "" {
		return nil
	}
	if setChangelistErr := database.SetChangelist(ctx, destinationPath, sourceInfo.Changelist); setChangelistErr != nil {
		return setChangelistErr
	}
	if sourceInfo.Schedule == ScheduleAdd {
		return database.SetChangelist(ctx, sourcePath, "")
	}
	return nil
}

func (database *Database) recordMove(ctx context.Context, sourceRelpath, destinationRelpath string, sourceInfo *Info) error {
	var err error
	if sourceInfo.MovedFrom != "" {
		sourceRelpath, err = database.localRelpath(sourceInfo.MovedFrom)
		if err != nil {
			return err
		}
		if sourceRelpath == destinationRelpath {
			// Cancel only matching move layers; leave nested changes intact.
			_, err = database.sql.ExecContext(ctx, `DELETE FROM NODES WHERE wc_id=? AND (local_relpath=? OR local_relpath LIKE ? ESCAPE '#') AND op_depth=? AND EXISTS
 (SELECT 1 FROM NODES_BASE b WHERE b.wc_id=NODES.wc_id AND b.local_relpath=NODES.local_relpath AND b.repos_path=NODES.repos_path AND b.revision=NODES.revision)`, database.wcID, destinationRelpath, descendantPattern(destinationRelpath), relpathDepth(destinationRelpath))
			return errctx.Wrap("cancel matching move layers", err)
		}
	} else if !sourceInfo.Revision.IsValid() || sourceInfo.Schedule == ScheduleAdd && sourceInfo.OperationDepth == relpathDepth(sourceRelpath) {
		return nil
	}
	if _, err = database.sql.ExecContext(ctx, `UPDATE NODES SET moved_here=1 WHERE wc_id=? AND (local_relpath=? OR local_relpath LIKE ? ESCAPE '#') AND op_depth=?`, database.wcID, destinationRelpath, descendantPattern(destinationRelpath), relpathDepth(destinationRelpath)); err != nil {
		return errctx.Wrap("mark move destination", err)
	}
	_, err = database.sql.ExecContext(ctx, `UPDATE NODES SET moved_to=? WHERE wc_id=? AND local_relpath=? AND op_depth=?`, destinationRelpath, database.wcID, sourceRelpath, relpathDepth(sourceRelpath))
	return errctx.Wrap("record move source", err)
}

func (database *Database) conflictVictims(ctx context.Context, rel string) ([]string, error) {
	rows, err := database.sql.QueryContext(ctx, `SELECT local_relpath FROM ACTUAL_NODE WHERE wc_id=? AND conflict_data IS NOT NULL AND (local_relpath=? OR local_relpath LIKE ? ESCAPE '#') ORDER BY local_relpath`, database.wcID, rel, descendantPattern(rel))
	if err != nil {
		return nil, errctx.Wrap("query conflict victims", err)
	}
	defer func() { _ = rows.Close() }()
	var paths []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, errctx.Wrap("scan conflict victim", err)
		}
		paths = append(paths, filepath.Join(database.wcRoot, filepath.FromSlash(p)))
	}
	return paths, errctx.Wrap("iterate conflict victims", rows.Err())
}

// Delete schedules a path for removal and normally removes it from disk.
func (database *Database) Delete(ctx context.Context, targetPath string, options DeleteOptions) error {
	return database.DeleteWithNotify(ctx, targetPath, options, nil)
}

// DeleteWithNotify also reports descendants removed with the target.
func (database *Database) DeleteWithNotify(ctx context.Context, targetPath string, options DeleteOptions, fn notify.Func) error {
	relpath, err := database.localRelpath(targetPath)
	if err != nil {
		return err
	}
	if relpath == "" {
		return errctx.Wrap("check working copy root for deletion", svn.NewError(svn.ErrWCPathUnexpectedStatus, fmt.Sprintf("'%s' is the root of a working copy and cannot be deleted", database.wcRoot)))
	}
	info, err := database.InfoIncludingConflicts(ctx, targetPath)
	if err == nil && info.Presence == PresenceNotPresent && info.Conflict != nil && info.Kind == svn.NodeNone {
		return errctx.Wrap("check conflicted deletion target", svn.NewError(svn.ErrUnversionedResource, fmt.Sprintf("'%s' is not under version control", info.Path)))
	}
	if errors.Is(err, svn.ErrWCPathNotFound) {
		return database.deleteUnversioned(relpath, options)
	}
	if err != nil {
		return err
	}
	if err = database.checkDeleteTarget(ctx, info, relpath, targetPath); err != nil {
		return err
	}
	if options.Force || options.KeepLocal {
		err = database.resolveDeleteConflicts(ctx, relpath)
	} else {
		err = database.checkDeleteSafe(ctx, targetPath)
	}
	if err != nil {
		return err
	}
	return database.deleteVersioned(ctx, targetPath, relpath, info.Kind, options, fn)
}

func (database *Database) deleteUnversioned(relpath string, options DeleteOptions) error {
	if options.KeepLocal {
		return nil
	}
	if !options.Force {
		return errctx.Wrap("check delete target versioning", svn.NewError(svn.ErrUnversionedResource, fmt.Sprintf("'%s' is not under version control", filepath.Join(database.wcRoot, relpath))))
	}
	for current := relpath; current != ""; current = svnpath.RelpathDirname(current) {
		if strings.EqualFold(path.Base(current), ".svn") {
			return svn.ErrReservedFilenameSpecified
		}
		st, err := os.Lstat(filepath.Join(database.wcRoot, filepath.FromSlash(current)))
		if err != nil {
			return errctx.Wrap("inspect unversioned delete path", err)
		}
		if current != relpath && !st.IsDir() {
			return svn.ErrWCObstructedUpdate
		}
	}
	return errctx.Wrap("remove unversioned target", os.Remove(filepath.Join(database.wcRoot, filepath.FromSlash(relpath))))
}

func (database *Database) checkDeleteTarget(ctx context.Context, info *Info, relpath, targetPath string) error {
	if info.FileExternal {
		return errctx.Wrap("check external for deletion", svn.NewError(svn.ErrWCCannotDeleteFileExternal, fmt.Sprintf("Cannot remove the external at '%s'; please edit or delete the svn:externals property on '%s'", info.Path, filepath.Dir(info.Path))))
	}
	if info.Presence == PresenceServerExcluded {
		return errctx.Wrap("check delete target access", svn.NewError(svn.ErrWCPathUnexpectedStatus, fmt.Sprintf("Cannot delete '%s' as it is excluded by server", info.Path)))
	}
	if info.Kind == svn.NodeDir {
		var hidden string
		err := database.sql.QueryRowContext(ctx, `SELECT local_relpath FROM NODES_BASE WHERE wc_id=? AND presence='server-excluded' AND local_relpath LIKE ? ESCAPE '#' LIMIT 1`, database.wcID, descendantPattern(relpath)).Scan(&hidden)
		if err == nil {
			return errctx.Wrap("check excluded descendants", svn.NewError(svn.ErrWCPathUnexpectedStatus, fmt.Sprintf("Cannot delete '%s' as '%s' is excluded by server", info.Path, filepath.Join(database.wcRoot, filepath.FromSlash(hidden)))))
		}
		if err != sql.ErrNoRows {
			return errctx.Wrap("query excluded descendants", err)
		}
	}
	if info.RepositoryPath == "" && info.Schedule == ScheduleNormal {
		return errctx.Wrap("check repository root for deletion", svn.NewError(svn.ErrWCPathUnexpectedStatus, fmt.Sprintf("'%s' represents the repository root and cannot be deleted", targetPath)))
	}
	return nil
}

func (database *Database) resolveDeleteConflicts(ctx context.Context, relpath string) error {
	paths, err := database.conflictVictims(ctx, relpath)
	if err != nil {
		return err
	}
	for _, p := range paths {
		if err := database.ResolveWithChoice(ctx, p, ConflictWorking); err != nil {
			return err
		}
	}
	return nil
}

func (database *Database) deleteVersioned(ctx context.Context, targetPath, relpath string, kind svn.NodeKind, options DeleteOptions, fn notify.Func) error {
	var err error
	var deleted []string
	if fn != nil && kind == svn.NodeDir {
		deleted, err = database.versionedPaths(ctx, relpath, svn.DepthInfinity)
		if err != nil {
			return err
		}
	}
	err = database.insertDeleteLayer(ctx, relpath)
	if err != nil {
		return err
	}
	if kind == svn.NodeFile {
		if _, err = database.sql.ExecContext(ctx, "UPDATE ACTUAL_NODE SET properties=NULL WHERE wc_id=? AND local_relpath=?", database.wcID, relpath); err != nil {
			return errctx.Wrap("clear deleted file properties", err)
		}
	}
	if !options.KeepLocal {
		if err := os.RemoveAll(targetPath); err != nil {
			return errctx.Wrap("remove working tree", err)
		}
	}
	if fn == nil {
		return nil
	}
	fn(notify.Notify{Action: notify.ActionCommitDeleted, Path: targetPath})
	for _, p := range deleted {
		if p != relpath {
			fn(notify.Notify{Action: notify.ActionCommitDeleted, Path: filepath.Join(database.wcRoot, filepath.FromSlash(p))})
		}
	}
	return nil
}

func (database *Database) checkDeleteSafe(ctx context.Context, targetPath string) error {
	return database.Status(ctx, targetPath, StatusOptions{Depth: svn.DepthInfinity, NoIgnore: true}, func(status *Status) error {
		// delete.c: a deleted node can still carry a tree conflict.
		deletedTree := status.NodeStatus == StatusDeleted && status.TreeConflicted && !status.Conflict.Text && !status.Conflict.Property
		unsafe := status.TextStatus == StatusModified || status.PropertyStatus == StatusModified || status.Conflicted && !deletedTree ||
			(status.NodeStatus == StatusAdded || status.NodeStatus == StatusReplaced) && !status.Copied && status.Kind != svn.NodeDir ||
			status.NodeStatus == StatusObstructed || status.NodeStatus == StatusUnversioned || status.NodeStatus == StatusExternal || status.NodeStatus == StatusIgnored
		if unsafe {
			return fmt.Errorf("%w: %s has local modifications", svn.ErrClientModified, status.Path)
		}
		return nil
	})
}

func (database *Database) insertDeleteLayer(ctx context.Context, relpath string) error {
	opDepth := relpathDepth(relpath)
	if opDepth == 0 {
		return svn.ErrWCInvalidOpOnCwd
	}
	// Deleting a copied child must leave the parent copy layer below it.
	if _, err := database.sql.ExecContext(ctx, `SAVEPOINT insert_delete_layer`); err != nil {
		return errctx.Wrap("begin delete layer", err)
	}
	rollback := func() {
		_, _ = database.sql.ExecContext(ctx, `ROLLBACK TO insert_delete_layer`)
		_, _ = database.sql.ExecContext(ctx, `RELEASE insert_delete_layer`)
	}
	// Removing the destination breaks the move, not the source deletion.
	if _, err := database.sql.ExecContext(ctx, `UPDATE NODES SET moved_to=NULL WHERE wc_id=? AND (moved_to=? OR moved_to LIKE ? ESCAPE '#')`, database.wcID, relpath, descendantPattern(relpath)); err != nil {
		rollback()
		return errctx.Wrap("unlink deleted move destinations", err)
	}
	// Keep move-out links when an enclosing delete subsumes a child delete.
	if _, err := database.sql.ExecContext(ctx, `UPDATE NODES AS n SET op_depth=?1 WHERE wc_id=?2 AND local_relpath LIKE ?3 ESCAPE '#'
 AND op_depth>?1 AND presence='base-deleted' AND moved_to IS NOT NULL AND moved_to NOT LIKE ?3 ESCAPE '#'
 AND NOT EXISTS(SELECT 1 FROM NODES x WHERE x.wc_id=n.wc_id AND x.local_relpath=n.local_relpath AND x.op_depth>=?1 AND x.op_depth<n.op_depth)`, opDepth, database.wcID, descendantPattern(relpath)); err != nil {
		rollback()
		return errctx.Wrap("preserve moves out of deleted subtree", err)
	}
	if _, err := database.sql.ExecContext(ctx, `DELETE FROM NODES WHERE wc_id=? AND
 (local_relpath=? OR local_relpath LIKE ? ESCAPE '#') AND op_depth>=? AND NOT (op_depth=? AND presence='base-deleted' AND moved_to IS NOT NULL)`, database.wcID, relpath, descendantPattern(relpath), opDepth, opDepth); err != nil {
		rollback()
		return errctx.Wrap("remove superseded layers", err)
	}
	if _, err := database.sql.ExecContext(ctx, `INSERT OR REPLACE INTO NODES
		(wc_id, local_relpath, op_depth, parent_relpath, presence, kind)
		SELECT wc_id, local_relpath, ?, parent_relpath, 'base-deleted', kind FROM NODES_CURRENT
		WHERE wc_id=? AND presence IN ('normal','incomplete') AND (local_relpath=? OR local_relpath LIKE ? ESCAPE '#')`, opDepth, database.wcID, relpath, descendantPattern(relpath)); err != nil {
		rollback()
		return errctx.Wrap("insert delete markers", err)
	}
	_, err := database.sql.ExecContext(ctx, `RELEASE insert_delete_layer`)
	return errctx.Wrap("release delete layer savepoint", err)
}

// libsvn_wc/props.c: force skips MIME/EOL checks, not kind or structural validation.
func canonicalWCProperty(info *Info, name string, value []byte, force bool) ([]byte, error) {
	if !props.ValidPropertyName(name) {
		return nil, svn.ErrClientPropertyName
	}
	switch name {
	case props.Externals:
		if info.Kind == svn.NodeDir {
			return canonicalExternals(info.Path, value)
		}
	case props.MIMEType, props.EOLStyle:
		if force && info.Kind == svn.NodeFile {
			return value, nil
		}
	case props.Mergeinfo:
		value = absoluteMergeinfoPaths(value)
	}
	canonical, err := props.Canonicalize(name, value, info.Kind)
	if err != nil {
		return invalidWorkingProperty(info, name, value, force, err)
	}
	switch name {
	case props.Ignore, props.GlobalIgnores, props.AutoProps:
		return lineProperty(canonical), nil
	case props.Keywords, props.MIMEType:
		return []byte(strings.TrimSpace(string(value))), nil
	case props.EOLStyle:
		if err := checkEOLStyle(info); err != nil {
			return nil, err
		}
	case props.Mergeinfo:
		if err := checkMergeinfoInheritance(info, canonical); err != nil {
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
	seen := map[string]bool{}
	for _, d := range definitions {
		if seen[d.LocalPath] {
			return nil, errctx.Wrap("validate external targets", svn.NewError(svn.ErrWCDuplicateExternalsTarget, fmt.Sprintf("Invalid svn:externals property on '%s': target '%s' appears more than once", target, d.LocalPath)))
		}
		seen[d.LocalPath] = true
	}
	return lineProperty(value), nil
}

func absoluteMergeinfoPaths(value []byte) []byte {
	lines := strings.Split(string(value), "\n")
	for i, line := range lines {
		if line != "" && !strings.HasPrefix(line, "/") {
			lines[i] = "/" + line
		}
	}
	return []byte(strings.Join(lines, "\n"))
}

func invalidWorkingProperty(info *Info, name string, value []byte, force bool, err error) ([]byte, error) {
	if errors.Is(err, svn.ErrClientPropertyName) {
		if force {
			return value, nil
		}
		return nil, errctx.Wrap("check reserved property name", svn.NewError(svn.ErrClientPropertyName, fmt.Sprintf("'%s' is not a valid svn: property name; use '--force' to set it", name)))
	}
	if errors.Is(err, svn.ErrBadPropKind) {
		kind := "file"
		if info.Kind == svn.NodeDir {
			kind = "directory"
		}
		return nil, svn.Wrap(svn.ErrIllegalTarget, fmt.Sprintf("Cannot set '%s' on a %s ('%s')", name, kind, info.Path), err)
	}
	return nil, errctx.Wrap("canonicalize working property", err)
}

func checkEOLStyle(info *Info) error {
	if props.IsBinaryMIMEType(string(info.WorkingProperties[props.MIMEType])) {
		return errctx.Wrap("check MIME type for EOL style", svn.NewError(svn.ErrIllegalTarget, fmt.Sprintf("Can't set '%s': file '%s' has binary mime type property", props.EOLStyle, info.Path)))
	}
	f, err := os.Open(info.Path)
	if err != nil {
		return errctx.Wrap("open file for newline check", err)
	}
	defer f.Close()
	if err = props.Translate(f, io.Discard, "LF", nil, false, false); err != nil {
		if errors.Is(err, svn.ErrIOInconsistentEol) {
			return svn.Wrap(svn.ErrIllegalTarget, fmt.Sprintf("File '%s' has inconsistent newlines", info.Path), err)
		}
		return errctx.Wrap("check working file newlines", err)
	}
	return nil
}

func checkMergeinfoInheritance(info *Info, canonical []byte) error {
	if info.Kind != svn.NodeDir && strings.ContainsAny(string(canonical), "*") {
		for _, line := range strings.Split(string(canonical), "\n") {
			if strings.Contains(line[strings.LastIndexByte(line, ':')+1:], "*") {
				return errctx.Wrap("validate file mergeinfo", svn.NewError(svn.ErrMergeinfoParseError, fmt.Sprintf("Cannot set non-inheritable mergeinfo on a non-directory ('%s')", info.Path)))
			}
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

// SetProperty updates a working property or removes it when value is nil.
func (database *Database) SetProperty(ctx context.Context, targetPath, name string, value []byte, force bool) error {
	info, err := database.Info(ctx, targetPath)
	if err != nil {
		return err
	}
	if info.Schedule == ScheduleDelete {
		return errctx.Wrap("check property target schedule", svn.NewError(svn.ErrWCInvalidSchedule, fmt.Sprintf("Can't set properties on '%s': invalid status for updating properties.", info.Path)))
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
		parent := path.Dir(info.RelativePath)
		if parent == "." {
			parent = ""
		}
		_, err = database.sql.ExecContext(ctx, `INSERT INTO ACTUAL_NODE (wc_id, local_relpath, parent_relpath, properties)
		VALUES (?, ?, ?, ?) ON CONFLICT(wc_id, local_relpath) DO UPDATE SET properties=excluded.properties`, database.wcID, info.RelativePath, nullableParent(info.RelativePath, parent), propertyBytes(properties))
	}
	if err == nil && info.Kind == svn.NodeFile && (name == props.Executable || name == props.NeedsLock && value == nil) {
		return database.syncFileFlags(ctx, info.RelativePath)
	}
	return errctx.Wrap("write working properties", err)
}

// SetChangelist assigns a path to a changelist, or clears the assignment for an empty name.
func (database *Database) SetChangelist(ctx context.Context, targetPath, changelist string) error {
	relpath, err := database.localRelpath(targetPath)
	if err != nil {
		return err
	}
	parent := path.Dir(relpath)
	if parent == "." {
		parent = ""
	}
	if changelist == "" {
		_, err = database.sql.ExecContext(ctx, `UPDATE ACTUAL_NODE SET changelist=NULL WHERE wc_id=? AND local_relpath=?`, database.wcID, relpath)
	} else {
		_, err = database.sql.ExecContext(ctx, `INSERT INTO ACTUAL_NODE (wc_id, local_relpath, parent_relpath, changelist)
			VALUES (?, ?, ?, ?) ON CONFLICT(wc_id, local_relpath) DO UPDATE SET changelist=excluded.changelist`, database.wcID, relpath, nullableParent(relpath, parent), changelist)
	}
	return errctx.Wrap("update changelist", err)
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
	err := scanner.Scan(&node.relpath, &node.opDepth, &node.reposID, &node.reposPath, &node.revision, &node.presence,
		&node.movedHere, &node.movedTo, &node.kind, &node.properties, &node.depth, &node.checksum, &node.symlinkTarget,
		&node.changedRevision, &node.changedDate, &node.changedAuthor, &node.translatedSize, &node.lastModified, &node.fileExternal)
	if errors.Is(err, sql.ErrNoRows) {
		return sql.ErrNoRows
	}
	return errctx.Wrap("scan working copy node", err)
}

func copyTree(source, destination string, markers map[string]bool) error {
	if markers[source] {
		return nil
	}
	info, err := os.Lstat(source)
	if err != nil {
		return errctx.Wrap("inspect copy source", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, linkErr := os.Readlink(source)
		if linkErr != nil {
			return errctx.Wrap("read symlink target", linkErr)
		}
		return errctx.Wrap("copy symlink", os.Symlink(target, destination))
	}
	if !info.IsDir() {
		return copyFile(source, destination, info.Mode().Perm())
	}
	if err = os.MkdirAll(destination, info.Mode().Perm()); err != nil {
		return errctx.Wrap("create copied directory", err)
	}
	entries, err := os.ReadDir(source)
	if err != nil {
		return errctx.Wrap("list copy source", err)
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
