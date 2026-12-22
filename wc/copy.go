package wc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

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
		return err
	}
	source, ok := svnpath.URISkipAncestor(root, session.URL())
	if !ok {
		return svn.ErrRAIllegalURL
	}
	uuid, err := session.UUID(ctx)
	if err != nil {
		return err
	}
	entry, err := session.Stat(ctx, "", revision)
	if err != nil {
		return err
	}
	if entry == nil {
		return svn.ErrFSNotFound
	}
	if _, err = db.sql.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = db.sql.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		}
	}()
	var events []notify.Notify
	err = db.prepareCopyDestination(ctx, dst, parents, &events)
	if err != nil {
		return err
	}
	// Like libsvn_client/copy.c:repos_to_wc_copy, fetch pristine contents and
	// properties before exposing the tree. A foreign copy has no copy history.
	var visit func(string, svn.Dirent) error
	visit = func(name string, item svn.Dirent) error {
		local := path.Join(dst, name)
		var children []svn.Dirent
		var properties svn.Props
		var checksum, depth any
		work := DirectoryInstallWork(local)
		var err error
		switch item.Kind {
		case svn.NodeDir:
			children, _, properties, err = session.GetDir(ctx, name, revision, svn.DirentAll)
			depth = "infinity"
		case svn.NodeFile:
			properties, checksum, err = db.fetchCopyFile(ctx, session, name, revision)
			work = FileInstallWork(local, false, true, "")
		default:
			return svn.ErrNodeUnknownKind
		}
		if err != nil {
			return err
		}
		for key := range properties {
			if !svn.IsRegularProp(key) {
				delete(properties, key)
			}
		}
		var reposID, reposPath, rev any
		opDepth := relpathDepth(dst)
		if uuid == db.repository.UUID {
			reposID, reposPath, rev = db.repository.ID, path.Join(source, name), revision
		} else {
			delete(properties, props.Mergeinfo)
			item = svn.Dirent{Kind: item.Kind, CreatedRev: svn.InvalidRevnum}
			opDepth = relpathDepth(local)
		}
		if insertCopyNodeErr := db.insertCopyNode(ctx, local, opDepth, reposID, reposPath, rev, item, properties, depth, checksum); insertCopyNodeErr != nil {
			return insertCopyNodeErr
		}
		if _, err = db.Enqueue(ctx, work); err != nil {
			return err
		}
		events = append(events, notify.Notify{Action: notify.ActionCommitAdded, Path: filepath.Join(destination, filepath.FromSlash(name)), Kind: item.Kind})
		for _, child := range children {
			if !validCopyName(child.Path) {
				return fmt.Errorf("%w: %q", svn.ErrBadFilename, child.Path)
			}
			if err := visit(path.Join(name, child.Path), child); err != nil {
				return err
			}
		}
		return nil
	}
	if uuid != db.repository.UUID {
		events = append(events, notify.Notify{Action: notify.ActionForeignCopyBegin, Path: session.URL()})
	}
	if err = visit("", *entry); err != nil {
		return err
	}
	if _, statErr := os.Lstat(destination); !errors.Is(statErr, os.ErrNotExist) {
		return fmt.Errorf("%w: %s", svn.ErrEntryExists, destination)
	}
	if _, err = db.sql.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	committed = true
	if err := db.RunWorkQueue(ctx); err != nil {
		return err
	}
	if fn != nil {
		for _, event := range events {
			fn(event)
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
		return err
	}
	_, err := db.sql.ExecContext(ctx, `INSERT INTO NODES
 (wc_id,local_relpath,op_depth,parent_relpath,repos_id,repos_path,revision,presence,
 kind,properties,depth,checksum,changed_revision,changed_date,changed_author)
 VALUES (?,?,?,?,?,?,?,'normal',?,?,?,?,NULLIF(?,-1),?,NULLIF(?,''))`, db.wcID, local, opDepth, svnpath.RelpathDirname(local), reposID, reposPath, rev, item.Kind.String(), propertyBytes(properties), depth, checksum, item.CreatedRev, date, item.LastAuthor)
	if err == nil && item.Kind == svn.NodeDir {
		err = db.SetChangelist(ctx, filepath.Join(db.wcRoot, filepath.FromSlash(local)), "")
	}
	return err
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
	stat, err := os.Lstat(destination)
	if err != nil {
		return err
	}
	if stat.IsDir() != (source.Kind == svn.NodeDir) || !stat.IsDir() && !stat.Mode().IsRegular() {
		return svn.ErrIncorrectParams
	}
	parent, err := db.Info(ctx, filepath.Dir(destination))
	if err != nil {
		return err
	}
	opDepth := relpathDepth(local)
	if parent.Copied && parent.CopyFromRevision == source.Revision && path.Join(parent.CopyFromPath, path.Base(local)) == source.Path {
		opDepth = parent.OperationDepth
	}
	if parent.Kind != svn.NodeDir || parent.Schedule == ScheduleDelete || parent.Presence != PresenceNormal || !validCopyName(path.Base(local)) {
		return svn.ErrWCNotDirectory
	}
	var checksum, depth any
	if source.Kind == svn.NodeFile {
		sum, installPristineBytesErr := db.installPristineBytes(ctx, contents)
		if installPristineBytesErr != nil {
			return installPristineBytesErr
		}
		checksum = sum.Serialize()
	} else {
		depth = "infinity"
	}
	if _, err := db.sql.ExecContext(ctx, "SAVEPOINT merge_copy"); err != nil {
		return err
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
	return err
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
			return err
		}
		info, err := db.Info(ctx, file)
		if err != nil && !errors.Is(err, svn.ErrWCPathNotFound) {
			return err
		}
		if current == dst {
			if info != nil && info.Presence == PresenceExcluded {
				return svn.NewError(svn.ErrWCObstructedUpdate, fmt.Sprintf("Path '%s' exists, but is excluded", file))
			}
			if stat == nil && info != nil && info.Kind == svn.NodeDir && info.Presence == PresenceNormal && info.Schedule != ScheduleDelete {
				return svn.NewError(svn.ErrWCNotDirectory, fmt.Sprintf("Path '%s' is not a directory", file))
			}
			if stat != nil || info != nil && info.Presence != PresenceNotPresent && info.Schedule != ScheduleDelete {
				return fmt.Errorf("%w: %s", svn.ErrEntryExists, file)
			}
			return nil
		}
		if stat != nil && !stat.IsDir() {
			return fmt.Errorf("%w: %s", svn.ErrWCNotDirectory, file)
		}
		if info != nil && info.Kind == svn.NodeDir && info.Presence == PresenceNormal && info.Schedule != ScheduleDelete && stat != nil {
			continue
		}
		if !parents || info != nil {
			return fmt.Errorf("%w: %s", svn.ErrWCPathNotFound, file)
		}
		if stat == nil {
			if err := os.Mkdir(file, 0o755); err != nil { //nolint:gosec // working-copy directory respects user umask
				return err
			}
		}
		if err := db.Add(ctx, file, AddOptions{Depth: svn.DepthEmpty, NoIgnore: true}); err != nil {
			return err
		}
		*events = append(*events, notify.Notify{Action: notify.ActionCommitAdded, Path: file, Kind: svn.NodeDir})
	}
	return nil
}

func (db *Database) fetchCopyFile(ctx context.Context, session ra.Session, name string, revision svn.Revnum) (svn.Props, string, error) {
	f, err := os.CreateTemp(filepath.Join(db.wcRoot, ".svn", "tmp"), "copy-")
	if err != nil {
		return nil, "", err
	}
	defer os.Remove(f.Name())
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
