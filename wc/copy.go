package wc

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

// CopyFromRepository adds the tree at the session URL as a single WC operation.
func (db *Database) CopyFromRepository(ctx context.Context, session ra.Session, destination string, revision svn.Revnum, parents bool, fn notify.Func) error {
	if !db.writable {
		return svn.ErrWCNotLocked
	}
	if session == nil || !revision.IsValid() {
		return svn.ErrIncorrectParams
	}
	dst, err := db.localRelpath(destination)
	if err != nil {
		return err
	}
	if dst == "" {
		return svn.ErrEntryExists
	}
	root, err := session.RepositoryRoot(ctx)
	if err != nil {
		return errctx.Wrap("get copy source repository root", err)
	}
	source, ok := svnpath.URISkipAncestor(root, session.URL())
	if !ok {
		return svn.ErrRAIllegalURL
	}
	uuid, err := session.UUID(ctx)
	if err != nil {
		return errctx.Wrap("get copy source repository UUID", err)
	}
	entry, err := session.Stat(ctx, "", revision)
	if err != nil {
		return errctx.Wrap("stat repository copy source", err)
	}
	if entry == nil {
		return svn.ErrFSNotFound
	}
	op := repositoryCopy{session: session, revision: revision, source: source, uuid: uuid, destination: destination, dstRelpath: dst}
	if err := op.queue(ctx, db, *entry, parents); err != nil {
		return err
	}
	if err := db.RunWorkQueue(ctx); err != nil {
		return err
	}
	if fn != nil {
		for _, event := range op.events {
			fn(event)
		}
	}
	return nil
}

type repositoryCopy struct {
	session                 ra.Session
	revision                svn.Revnum
	source, uuid            string
	destination, dstRelpath string
	events                  []notify.Notify
}

func (op *repositoryCopy) queue(ctx context.Context, db *Database, entry svn.Dirent, parents bool) error {
	if _, err := db.sql.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return errctx.Wrap("begin repository copy", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = db.sql.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		}
	}()
	if err := db.prepareCopyDestination(ctx, op.dstRelpath, parents, &op.events); err != nil {
		return err
	}
	if op.uuid != db.repository.UUID {
		op.events = append(op.events, notify.Notify{Action: notify.ActionForeignCopyBegin, Path: op.session.URL()})
	}
	if err := op.visit(ctx, db, "", entry); err != nil {
		return err
	}
	if _, statErr := os.Lstat(op.destination); !errors.Is(statErr, os.ErrNotExist) {
		return fmt.Errorf("%w: %s", svn.ErrEntryExists, op.destination)
	}
	if _, err := db.sql.ExecContext(ctx, "COMMIT"); err != nil {
		return errctx.Wrap("commit repository copy", err)
	}
	committed = true
	return nil
}

// Like libsvn_client/copy.c:repos_to_wc_copy, fetch pristine contents and
// properties before exposing the tree. A foreign copy has no copy history.
func (op *repositoryCopy) visit(ctx context.Context, db *Database, name string, item svn.Dirent) error {
	local := path.Join(op.dstRelpath, name)
	var children []svn.Dirent
	var properties svn.Props
	var checksum, depth any
	work := DirectoryInstallWork(local)
	var err error
	switch item.Kind {
	case svn.NodeDir:
		children, _, properties, err = op.session.GetDir(ctx, name, op.revision, svn.DirentAll)
		depth = "infinity"
	case svn.NodeFile:
		properties, checksum, err = db.fetchCopyFile(ctx, op.session, name, op.revision)
		work = FileInstallWork(local, false, true, "")
	case svn.NodeNone, svn.NodeUnknown, svn.NodeSymlink:
		fallthrough
	default:
		return svn.ErrNodeUnknownKind
	}
	if err != nil {
		return errctx.Wrap("fetch repository copy node", err)
	}
	maps.DeleteFunc(properties, func(key string, _ []byte) bool { return !svn.IsRegularProp(key) })
	var reposID, reposPath, rev any
	opDepth := relpathDepth(op.dstRelpath)
	if op.uuid == db.repository.UUID {
		reposID, reposPath, rev = db.repository.ID, path.Join(op.source, name), op.revision
	} else {
		delete(properties, props.Mergeinfo)
		item = svn.Dirent{Kind: item.Kind, CreatedRev: svn.InvalidRevnum}
		opDepth = relpathDepth(local)
	}
	if err = db.insertCopyNode(ctx, local, opDepth, reposID, reposPath, rev, item, properties, depth, checksum); err != nil {
		return err
	}
	if _, err = db.Enqueue(ctx, work); err != nil {
		return err
	}
	op.events = append(op.events, notify.Notify{Action: notify.ActionCommitAdded, Path: filepath.Join(op.destination, filepath.FromSlash(name)), Kind: item.Kind})
	for _, child := range children {
		if !validCopyName(child.Path) {
			return fmt.Errorf("%w: %q", svn.ErrBadFilename, child.Path)
		}
		if err := op.visit(ctx, db, path.Join(name, child.Path), child); err != nil {
			return err
		}
	}
	return nil
}

func (db *Database) insertCopyNode(ctx context.Context, local string, opDepth int, reposID, reposPath, rev any, item svn.Dirent, properties svn.Props, depth, checksum any) error {
	var date any
	if !item.Time.IsZero() {
		date = item.Time.UnixMicro()
	}
	if _, err := db.sql.ExecContext(ctx, `DELETE FROM NODES WHERE wc_id=? AND local_relpath=? AND op_depth=? AND presence='base-deleted'`, db.wcID, local, opDepth); err != nil {
		return errctx.Wrap("clear deleted copy layer", err)
	}
	_, err := db.sql.ExecContext(ctx, `INSERT INTO NODES
 (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,
 kind,properties,depth,checksum,changed_revision,changed_date,changed_author)
 VALUES (?,?,?,?,?,?,?,'normal',?,?,?,?,NULLIF(?,-1),?,NULLIF(?,''))`, db.wcID, local, opDepth, svnpath.RelpathDirname(local), reposID, reposPath, rev, item.Kind.String(), propertyBytes(properties), depth, checksum, item.CreatedRev, date, item.LastAuthor)
	if err != nil {
		return errctx.Wrap("insert copied node", err)
	}
	if item.Kind == svn.NodeDir {
		return db.SetChangelist(ctx, filepath.Join(db.wcRoot, filepath.FromSlash(local)), "")
	}
	return nil
}

// AddMergeCopy schedules one node already written by the merge editor.
// Descendants of a copied directory share the operation root's layer.
func (db *Database) AddMergeCopy(ctx context.Context, destination string, source ConflictVersion, entry svn.Dirent, properties svn.Props, contents []byte) error {
	if !db.writable {
		return svn.ErrWCNotLocked
	}
	if source.Kind != svn.NodeFile && source.Kind != svn.NodeDir || source.Kind != entry.Kind ||
		source.UUID != db.repository.UUID || source.Root != db.repository.Root ||
		!source.Revision.IsValid() || !svnpath.RelpathIsCanonical(source.Path) {
		return svn.ErrIncorrectParams
	}
	local, err := db.localRelpath(destination)
	if err != nil {
		return err
	}
	opDepth, err := db.mergeCopyDepth(ctx, destination, local, source)
	if err != nil {
		return err
	}
	var checksum, depth any
	if source.Kind == svn.NodeFile {
		sum, installErr := db.installPristineBytes(ctx, contents)
		if installErr != nil {
			return installErr
		}
		checksum = sum.Serialize()
	} else {
		depth = "infinity"
	}
	return db.recordMergeCopy(ctx, destination, local, opDepth, source, entry, properties, depth, checksum)
}

func (db *Database) mergeCopyDepth(ctx context.Context, destination, local string, source ConflictVersion) (int, error) {
	stat, err := os.Lstat(destination)
	if err != nil {
		return 0, errctx.Wrap("stat merge copy destination", err)
	}
	if stat.IsDir() != (source.Kind == svn.NodeDir) || !stat.IsDir() && !stat.Mode().IsRegular() {
		return 0, svn.ErrIncorrectParams
	}
	parent, err := db.Info(ctx, filepath.Dir(destination))
	if err != nil {
		return 0, err
	}
	opDepth := relpathDepth(local)
	if parent.Copied && parent.CopyFromRevision == source.Revision && path.Join(parent.CopyFromPath, path.Base(local)) == source.Path {
		opDepth = parent.OperationDepth
	}
	if parent.Kind != svn.NodeDir || parent.Schedule == ScheduleDelete || parent.Presence != PresenceNormal || !validCopyName(path.Base(local)) {
		return 0, svn.ErrWCNotDirectory
	}
	return opDepth, nil
}

func (db *Database) recordMergeCopy(ctx context.Context, destination, local string, opDepth int, source ConflictVersion, entry svn.Dirent, properties svn.Props, depth, checksum any) error {
	_, err := db.sql.ExecContext(ctx, "SAVEPOINT merge_copy")
	if err != nil {
		return errctx.Wrap("begin merge copy", err)
	}
	defer func() {
		if err != nil {
			noCancel := context.WithoutCancel(ctx)
			_, _ = db.sql.ExecContext(noCancel, "ROLLBACK TO merge_copy")
			_, _ = db.sql.ExecContext(noCancel, "RELEASE merge_copy")
		}
	}()
	existing, err := db.Info(ctx, destination)
	if err != nil && !errors.Is(err, svn.ErrWCPathNotFound) {
		return err
	}
	if existing != nil && existing.Schedule != ScheduleDelete && existing.Presence != PresenceNotPresent {
		err = svn.ErrEntryExists
		return err
	}
	err = db.insertCopyNode(ctx, local, opDepth, db.repository.ID, source.Path, source.Revision, entry, properties, depth, checksum)
	if err != nil {
		return err
	}
	if source.Kind == svn.NodeFile && (len(properties[props.Keywords]) != 0 || len(properties[props.Special]) != 0 || len(properties[props.EOLStyle]) != 0) {
		if err = db.installFile(ctx, local, "", false, true); err != nil {
			return err
		}
	}
	_, err = db.sql.ExecContext(ctx, "RELEASE merge_copy")
	return errctx.Wrap("release merge copy savepoint", err)
}

func validCopyName(name string) bool {
	return filepath.IsLocal(name) && name != "." && !strings.ContainsAny(name, "/\\\x00") && !strings.EqualFold(name, ".svn")
}

func (db *Database) prepareCopyDestination(ctx context.Context, dst string, parents bool, events *[]notify.Notify) error {
	current := ""
	for _, part := range strings.Split(dst, "/") {
		if !validCopyName(part) {
			return svn.ErrBadFilename
		}
		current = path.Join(current, part)
		file := filepath.Join(db.wcRoot, filepath.FromSlash(current))
		stat, err := os.Lstat(file)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return errctx.Wrap("stat copy destination", err)
		}
		info, err := db.Info(ctx, file)
		if err != nil && !errors.Is(err, svn.ErrWCPathNotFound) {
			return err
		}
		if current == dst {
			return checkCopyDestination(file, stat, info)
		}
		if err := db.prepareCopyParent(ctx, file, stat, info, parents, events); err != nil {
			return err
		}
	}
	return nil
}

func checkCopyDestination(file string, stat os.FileInfo, info *Info) error {
	if info != nil && info.Presence == PresenceExcluded {
		return errctx.Wrap("check copy destination", svn.NewError(svn.ErrWCObstructedUpdate, fmt.Sprintf("Path '%s' exists, but is excluded", file)))
	}
	if stat == nil && info != nil && info.Kind == svn.NodeDir && info.Presence == PresenceNormal && info.Schedule != ScheduleDelete {
		return errctx.Wrap("check copy destination", svn.NewError(svn.ErrWCNotDirectory, fmt.Sprintf("Path '%s' is not a directory", file)))
	}
	if stat != nil || info != nil && info.Presence != PresenceNotPresent && info.Schedule != ScheduleDelete {
		return fmt.Errorf("%w: %s", svn.ErrEntryExists, file)
	}
	return nil
}

func (db *Database) prepareCopyParent(ctx context.Context, file string, stat os.FileInfo, info *Info, parents bool, events *[]notify.Notify) error {
	if stat != nil && !stat.IsDir() {
		return fmt.Errorf("%w: %s", svn.ErrWCNotDirectory, file)
	}
	if info != nil && info.Kind == svn.NodeDir && info.Presence == PresenceNormal && info.Schedule != ScheduleDelete && stat != nil {
		return nil
	}
	if !parents || info != nil {
		return fmt.Errorf("%w: %s", svn.ErrWCPathNotFound, file)
	}
	if stat == nil {
		if err := os.Mkdir(file, 0o755); err != nil { //nolint:gosec // working-copy directory respects user umask
			return errctx.Wrap("create copy parent", err)
		}
	}
	if err := db.Add(ctx, file, AddOptions{Depth: svn.DepthEmpty, NoIgnore: true}); err != nil {
		return err
	}
	*events = append(*events, notify.Notify{Action: notify.ActionCommitAdded, Path: file, Kind: svn.NodeDir})
	return nil
}

func (db *Database) fetchCopyFile(ctx context.Context, session ra.Session, name string, revision svn.Revnum) (svn.Props, string, error) {
	f, err := os.CreateTemp(filepath.Join(db.wcRoot, ".svn", "tmp"), "copy-")
	if err != nil {
		return nil, "", errctx.Wrap("create temporary copy file", err)
	}
	defer func() { _ = os.Remove(f.Name()) }()
	_, properties, err := session.GetFile(ctx, name, revision, f, true)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, "", err
	}
	sum, md5, size, err := checksumsForFile(f.Name())
	if err != nil {
		return nil, "", err
	}
	if err := db.installPristine(ctx, f.Name(), sum, md5, size); err != nil {
		return nil, "", err
	}
	return properties, sum.Serialize(), nil
}
