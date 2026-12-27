package wc

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

// ExternalDefinition describes one svn:externals entry before URL resolution.
type ExternalDefinition struct {
	Legacy            bool
	LocalPath         string
	URL               string
	OperativeRevision svn.Revision
	PegRevision       svn.Revision
}

// InstallFileExternal installs or updates a file external, merging compatible local edits.
// The force flag does not override obstructions or incompatible edits.
func (database *Database) InstallFileExternal(ctx context.Context, targetPath, repositoryRoot, repositoryUUID, repositoryPath string, revision svn.Revnum, properties svn.Props, contents []byte, changedRevision svn.Revnum, changedDate time.Time, changedAuthor string, force bool) error {
	return database.InstallFileExternalReader(ctx, targetPath, repositoryRoot, repositoryUUID, repositoryPath, revision, properties, bytes.NewReader(contents), changedRevision, changedDate, changedAuthor, force)
}

// InstallFileExternalReader installs or updates a file external by streaming contents directly
// to pristine storage, avoiding full-file buffering unless a 3-way local text merge is needed.
func (database *Database) InstallFileExternalReader(ctx context.Context, targetPath, repositoryRoot, repositoryUUID, repositoryPath string, revision svn.Revnum, properties svn.Props, contents io.Reader, changedRevision svn.Revnum, changedDate time.Time, changedAuthor string, _ bool) error {
	if database == nil || database.sql == nil {
		return svn.ErrIncorrectParams
	}
	if !database.writable {
		return svn.NewError(svn.ErrWCNotLocked, "database is read-only")
	}
	ctx = nonNilContext(ctx)
	if contents == nil {
		contents = bytes.NewReader(nil)
	}
	relpath, err := database.localRelpath(targetPath)
	if err != nil {
		return err
	}
	if err = database.verifyNoWorkForPath(ctx, relpath); err != nil {
		return err
	}
	modified, err := database.modifiedFileExternal(ctx, targetPath, repositoryUUID, properties)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(targetPath), workingDirectoryMode); err != nil {
		return fmt.Errorf("create file external parent: %w", err)
	}
	sha1Checksum, err := database.installPristineReader(ctx, contents)
	if err != nil {
		return err
	}
	if err = database.installFileExternalTx(ctx, relpath, repositoryRoot, repositoryUUID, repositoryPath, revision, properties, sha1Checksum, changedRevision, changedDate, changedAuthor, modified); err != nil {
		return err
	}
	return database.syncPristines(ctx)
}

func (database *Database) installFileExternalTx(ctx context.Context, relpath, repositoryRoot, repositoryUUID, repositoryPath string, revision svn.Revnum, properties svn.Props, sha1Checksum svn.Checksum, changedRevision svn.Revnum, changedDate time.Time, changedAuthor string, modified *Info) error {
	if err := database.beginImmediate(ctx); err != nil {
		return sqlTargetError("begin file external installation for", relpath, err)
	}
	editor := &updateEditor{
		database: database, target: revision, transactionOpen: true,
		repositoryTarget: relpath, repositoryBase: strings.TrimPrefix(repositoryPath, "/"),
	}
	defer editor.rollback(ctx)
	if err := database.verifyNoWorkForPathLocked(ctx, relpath); err != nil {
		return err
	}
	file := updateFile{editor: editor, path: relpath, props: properties, localModified: modified != nil}
	var source string
	if modified != nil && !modified.Checksum.Equal(sha1Checksum) {
		var err error
		source, err = database.mergeFileExternal(ctx, editor, &file, modified, repositoryRoot, sha1Checksum)
		if err != nil {
			return err
		}
	}
	parent := svnpath.RelpathDirname(relpath)
	changedMicros := int64(0)
	if !changedDate.IsZero() {
		changedMicros = changedDate.UnixMicro()
	}
	repositoryID, err := database.externalRepositoryID(ctx, repositoryRoot, repositoryUUID)
	if err != nil {
		return err
	}
	_, err = database.sql.ExecContext(ctx, `INSERT INTO NODES
		(wc_id, local_relpath, op_depth, parent_relpath, repos_id, repos_path, revision, presence, kind, properties,
		checksum, changed_revision, changed_date, changed_author, file_external)
		VALUES (?, ?, 0, ?, ?, ?, ?, 'normal', 'file', ?, ?, ?, NULLIF(?, 0), NULLIF(?, ''), 1)
		ON CONFLICT(wc_id, local_relpath, op_depth) DO UPDATE SET repos_id=excluded.repos_id, repos_path=excluded.repos_path,
		revision=excluded.revision, presence='normal', kind='file', properties=excluded.properties, checksum=excluded.checksum,
		changed_revision=excluded.changed_revision, changed_date=excluded.changed_date, changed_author=excluded.changed_author,
		file_external=1, translated_size=NULL, last_mod_time=NULL`, database.wcID, relpath, nullableParent(relpath, parent),
		repositoryID, editor.repositoryBase, revision, propertyBytes(properties), sha1Checksum.Serialize(),
		changedRevision, changedMicros, changedAuthor)
	if err != nil {
		return sqlTargetError("save file external node", relpath, err)
	}
	if _, err = database.sql.ExecContext(ctx, `UPDATE EXTERNALS SET kind='file', repos_id=? WHERE wc_id=? AND local_relpath=?`, repositoryID, database.wcID, relpath); err != nil {
		return sqlTargetError("update file external registration", relpath, err)
	}
	if err = file.enqueueInstall(ctx, source, false); err != nil {
		return err
	}
	if err = database.commitImmediate(ctx); err != nil {
		return sqlTargetError("commit file external installation for", relpath, err)
	}
	editor.transactionOpen = false
	return database.runWorkEntries(ctx, editor.workIDs)
}

func (database *Database) mergeFileExternal(ctx context.Context, editor *updateEditor, file *updateFile, modified *Info, repositoryRoot string, sha1Checksum svn.Checksum) (string, error) {
	// A file external switches independently of its defining directory.
	editor.original = map[string]nodeRow{file.path: {reposPath: modified.RepositoryPath, revision: modified.Revision}}
	editor.options.SwitchURL = repositoryRoot + "/" + editor.repositoryBase
	file.baseChecksum, file.baseRevision = modified.Checksum, modified.Revision
	file.baseProps, file.workingProps = modified.BaseProperties, modified.WorkingProperties
	theirs, err := readBoundedWCMergeFile("read file external pristine", database.pristinePath(sha1Checksum))
	if err != nil {
		return "", err
	}
	return file.mergeLocalChanges(ctx, theirs)
}

// modifiedFileExternal returns the existing file only for mergeable local text changes.
func (database *Database) modifiedFileExternal(ctx context.Context, targetPath, repositoryUUID string, properties svn.Props) (*Info, error) {
	info, err := database.Info(ctx, targetPath)
	if errors.Is(err, svn.ErrWCPathNotFound) {
		_, statErr := os.Lstat(targetPath)
		if errors.Is(statErr, os.ErrNotExist) {
			return nil, nil
		}
		if statErr != nil {
			return nil, fmt.Errorf("inspect file external target: %w", statErr)
		}
		return nil, svn.NewError(svn.ErrWCPathFound, fmt.Sprintf("The file external '%s' can not be created because the node exists.", targetPath))
	}
	if err != nil {
		return nil, err
	}
	if !info.FileExternal {
		return nil, svn.NewError(svn.ErrWCObstructedUpdate, fmt.Sprintf("The file external '%s' cannot overwrite a versioned node", targetPath))
	}
	st, err := database.statusForInfo(ctx, info)
	if err != nil {
		return nil, err
	}
	if st.PropertyStatus == StatusModified || st.Conflicted {
		return nil, svn.ErrWCLeftLocalMod
	}
	if st.TextStatus != StatusModified {
		return nil, nil
	}
	if info.Checksum == nil || repositoryUUID != database.RepositoryUUID() || info.RepositoryUUID != repositoryUUID || !propsEqual(info.BaseProperties, properties) || len(properties[props.Special]) != 0 {
		return nil, svn.ErrWCLeftLocalMod
	}
	return info, nil
}

func (database *Database) externalRepositoryID(ctx context.Context, root, uuid string) (int64, error) {
	root = strings.TrimSuffix(root, "/")
	if _, err := database.sql.ExecContext(ctx, `INSERT OR IGNORE INTO REPOSITORY (root, uuid) VALUES (?, ?)`, root, uuid); err != nil {
		return 0, sqlTargetError("register external repository for", database.wcRoot, err)
	}
	var id int64
	if err := database.sql.QueryRowContext(ctx, `SELECT id FROM REPOSITORY WHERE root=?`, root).Scan(&id); err != nil {
		return 0, sqlTargetError("look up external repository for", database.wcRoot, err)
	}
	return id, nil
}

// ParseExternals parses URL-first and legacy path-first svn:externals definitions.
func ParseExternals(value string) ([]ExternalDefinition, error) {
	return parseExternals(value, "")
}

func parseExternals(value, defining string) ([]ExternalDefinition, error) {
	var definitions []ExternalDefinition
	lineNumber := 0
	for rawLine := range strings.SplitSeq(value, "\n") {
		lineNumber++
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		definition, err := parseExternalLine(line)
		if err != nil {
			if defining != "" {
				if errors.Is(err, svn.ErrClientInvalidExternalsDescription) {
					return nil, svn.NewError(svn.ErrClientInvalidExternalsDescription, fmt.Sprintf("Invalid svn:externals property on '%s': %v", defining, err))
				}
				return nil, svn.NewError(svn.ErrClientInvalidExternalsDescription, fmt.Sprintf("Error parsing svn:externals property on '%s': '%s'", defining, line))
			}
			return nil, fmt.Errorf("invalid svn:externals line %d: %w", lineNumber, err)
		}
		definitions = append(definitions, definition)
	}
	return definitions, nil
}

var (
	errExternalMissingRevision  = errors.New("-r requires a revision")
	errExternalExpectedURLLocal = errors.New("expected URL and local path")
	errExternalUnterminated     = errors.New("unterminated quote or escape")
)

func parseExternalLine(line string) (ExternalDefinition, error) {
	fields, err := splitExternalFields(line)
	if err != nil {
		return ExternalDefinition{}, err
	}
	var operative svn.Revision
	revIndex := -1
	for index := range min(len(fields), 2) {
		value, ok := strings.CutPrefix(fields[index], "-r")
		if !ok {
			continue
		}
		next := index + 1
		if value == "" {
			if next == len(fields) {
				return ExternalDefinition{}, errExternalMissingRevision
			}
			value = fields[next]
			next++
		}
		revIndex = index
		operative, err = svn.ParseRevision(value)
		fields = append(fields[:index], fields[next:]...)
		break
	}
	if err != nil {
		return ExternalDefinition{}, err
	}
	if len(fields) != 2 {
		return ExternalDefinition{}, errExternalExpectedURLLocal
	}
	remote, local := fields[0], fields[1]
	// libsvn_wc/externals.c: -r position disambiguates legacy DIR URL.
	if strings.Contains(remote, "://") && strings.Contains(local, "://") {
		return ExternalDefinition{}, svn.NewError(svn.ErrClientInvalidExternalsDescription, fmt.Sprintf("cannot use two absolute URLs ('%s' and '%s') in an external; one must be a path where an absolute or relative URL is checked out to", remote, local))
	}
	legacy := revIndex == 1 || revIndex < 0 && strings.Contains(local, "://")
	return buildExternalDefinition(remote, local, operative, legacy)
}

func buildExternalDefinition(remote, local string, operative svn.Revision, legacy bool) (ExternalDefinition, error) {
	if legacy {
		local, remote = remote, local
	}
	if strings.Contains(local, "://") {
		return ExternalDefinition{}, svn.NewError(svn.ErrClientInvalidExternalsDescription, fmt.Sprintf("cannot use a URL '%s' as the target directory for an external definition", local))
	}
	if path.Clean(local) == "." && !strings.Contains(local, "..") {
		local = ""
	}
	if local == "" || path.IsAbs(local) || strings.Contains("/"+local+"/", "/../") {
		return ExternalDefinition{}, svn.NewError(svn.ErrClientInvalidExternalsDescription, fmt.Sprintf("target '%s' is an absolute path or involves '..'", local))
	}
	local = path.Clean(local)
	for part := range strings.SplitSeq(local, "/") {
		if !validCopyName(part) {
			return ExternalDefinition{}, fmt.Errorf("invalid local path %q", local)
		}
	}
	if legacy && strings.Contains(remote, "://") {
		return ExternalDefinition{Legacy: true, LocalPath: local, URL: remote, OperativeRevision: operative, PegRevision: operative}, nil
	}
	remote, peg, err := splitExternalPeg(remote)
	if err != nil {
		return ExternalDefinition{}, err
	}
	if remote == "" {
		return ExternalDefinition{}, errExternalExpectedURLLocal
	}
	return ExternalDefinition{LocalPath: local, URL: remote, OperativeRevision: operative, PegRevision: peg}, nil
}

func splitExternalFields(line string) ([]string, error) {
	var fields []string
	var field strings.Builder
	var quote rune
	escaped := false
	inField := false
	flush := func() {
		if inField {
			fields = append(fields, field.String())
			field.Reset()
			inField = false
		}
	}
	for _, character := range line {
		switch {
		case escaped:
			field.WriteRune(character)
			inField = true
			escaped = false
		case character == '\\':
			inField = true
			escaped = true
		case quote != 0 && character == quote:
			quote = 0
		case quote != 0:
			field.WriteRune(character)
		case field.Len() == 0 && (character == '\'' || character == '"'):
			quote = character
			inField = true
		case unicode.IsSpace(character):
			flush()
		default:
			field.WriteRune(character)
			inField = true
		}
	}
	if escaped || quote != 0 {
		return nil, errExternalUnterminated
	}
	flush()
	return fields, nil
}

func splitExternalPeg(remote string) (string, svn.Revision, error) {
	index := strings.LastIndex(remote, "@")
	if index < 0 {
		return remote, svn.Revision{}, nil
	}
	if index == len(remote)-1 {
		return remote[:index], svn.Revision{}, nil
	}
	peg, err := svn.ParseRevision(remote[index+1:])
	if err != nil {
		return "", svn.Revision{}, fmt.Errorf("invalid peg revision: %w", err)
	}
	return remote[:index], peg, nil
}

// External describes an external registered in the working copy database.
type External struct {
	LocalPath           string
	ParentPath          string
	RepositoryID        int64
	Presence            Presence
	Kind                svn.NodeKind
	DefinitionPath      string
	DefinitionReposPath string
	OperativeRevision   svn.Revnum
	PegRevision         svn.Revnum
	Operative           svn.Revision
	Peg                 svn.Revision
	// OperativeURL optionally carries the exact operative repository URL
	// resolved through peg history by the caller (in-memory only; not persisted
	// in WC-NG's EXTERNALS schema).
	OperativeURL string
}

// Externals lists registrations in local path order.
func (database *Database) Externals(ctx context.Context) ([]External, error) {
	rows, err := database.sql.QueryContext(ctx, `SELECT local_relpath, parent_relpath, COALESCE(repos_id, 0),
		presence, kind, def_local_relpath, def_repos_relpath,
		COALESCE(def_operational_revision, ''), COALESCE(def_revision, '')
		FROM EXTERNALS WHERE wc_id = ? ORDER BY local_relpath`, database.wcID)
	if err != nil {
		return nil, sqlTargetError("query externals in", database.wcRoot, err)
	}
	defer func() { _ = rows.Close() }()
	var result []External
	for rows.Next() {
		var external External
		var kind string
		var operative, peg string
		if err = rows.Scan(&external.LocalPath, &external.ParentPath, &external.RepositoryID, &external.Presence, &kind, &external.DefinitionPath, &external.DefinitionReposPath, &operative, &peg); err != nil {
			return nil, sqlTargetError("read external in", database.wcRoot, err)
		}
		external.Operative, external.OperativeRevision, err = storedExternalRevision(operative)
		if err != nil {
			return nil, svn.Wrap(svn.ErrWCCorrupt, "external operative revision: "+err.Error(), err)
		}
		external.Peg, external.PegRevision, err = storedExternalRevision(peg)
		if err != nil {
			return nil, svn.Wrap(svn.ErrWCCorrupt, "external peg revision: "+err.Error(), err)
		}
		external.Kind, err = svn.ParseNodeKind(kind)
		if err != nil {
			return nil, svn.Wrap(svn.ErrWCCorrupt, "external kind: "+err.Error(), err)
		}
		result = append(result, external)
	}
	return result, sqlTargetError("iterate externals in", database.wcRoot, rows.Err())
}

func storedExternalRevision(value string) (svn.Revision, svn.Revnum, error) {
	if value == "" {
		return svn.Revision{}, svn.InvalidRevnum, nil
	}
	revision, err := svn.ParseRevision(value)
	if revision.Kind == svn.RevisionNumber {
		return revision, revision.Number, err
	}
	return revision, svn.InvalidRevnum, err
}

type externalPathState uint8

const (
	externalPathExists externalPathState = iota
	externalPathMissing
	externalPathBlockedByFile
)

type externalPathWalk struct {
	fullPath   string
	deepestDir string
	state      externalPathState
}

// walkExternalPath validates every path component of local with validCopyName
// before touching the filesystem, then walks component-by-component from wcRoot
// while rejecting symlinks. It returns the full resolved path, the deepest
// existing non-symlink directory relpath prefix, and whether the walk reached
// local, stopped at a missing entry, or hit a non-directory ancestor.
func (database *Database) walkExternalPath(local string) (externalPathWalk, error) {
	parts := strings.Split(local, "/")
	for _, part := range parts {
		if !validCopyName(part) {
			return externalPathWalk{}, svn.ErrBadFilename
		}
	}
	res := externalPathWalk{
		fullPath: filepath.Join(database.wcRoot, filepath.FromSlash(local)),
		state:    externalPathExists,
	}
	name := database.wcRoot
	for i, part := range parts {
		name = filepath.Join(name, part)
		stat, err := os.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			res.state = externalPathMissing
			return res, nil
		}
		if err != nil {
			return externalPathWalk{}, fmt.Errorf("inspect external path component: %w", err)
		}
		if stat.Mode()&os.ModeSymlink != 0 {
			return externalPathWalk{}, svn.ErrWCObstructedUpdate
		}
		if stat.IsDir() {
			if res.deepestDir == "" {
				res.deepestDir = part
			} else {
				res.deepestDir += "/" + part
			}
			continue
		}
		if i < len(parts)-1 {
			res.state = externalPathBlockedByFile
			return res, nil
		}
	}
	return res, nil
}

// ExternalPath resolves and validates an external's WC-relative path, rejecting
// symlinks, working-copy metadata segments, and invalid filenames. Regular-file
// ancestors still return the validated full path; probing callers (status,
// copy, relocate, upgrade, include-externals commit) treat os.ErrNotExist and
// syscall.ENOTDIR as absent externals instead of aborting, while creation and
// update callers enforce directory-ancestor checks when materializing it.
func (database *Database) ExternalPath(local string) (string, error) {
	if database == nil {
		return "", svn.ErrIncorrectParams
	}
	walk, err := database.walkExternalPath(local)
	if err != nil {
		return "", err
	}
	return walk.fullPath, nil
}

func openDirectoryExternal(ctx context.Context, targetPath string) (*Database, error) {
	for _, dir := range []string{targetPath, filepath.Join(targetPath, adminDirName)} {
		st, err := os.Lstat(dir)
		switch {
		case errors.Is(err, os.ErrNotExist), err == nil && !st.IsDir():
			return nil, svn.ErrWCObstructedUpdate
		case err != nil:
			return nil, fmt.Errorf("inspect directory external: %w", err)
		}
	}
	dbStat, err := os.Lstat(filepath.Join(targetPath, adminDirName, wcDBFileName))
	switch {
	case errors.Is(err, os.ErrNotExist), err == nil && !dbStat.Mode().IsRegular():
		return nil, svn.ErrWCObstructedUpdate
	case err != nil:
		return nil, fmt.Errorf("inspect directory external database: %w", err)
	}
	nested, err := Open(ctx, targetPath, Options{Writable: true})
	if err != nil {
		return nil, err
	}
	if nested.RootPath() != targetPath {
		_ = nested.Close()
		return nil, svn.ErrWCObstructedUpdate
	}
	return nested, nil
}

// removeUnmodified removes the versioned files of the working copy, or nothing if one has local modifications.
func (database *Database) removeUnmodified(ctx context.Context) error {
	var paths []*Status
	err := database.Status(ctx, database.wcRoot, StatusOptions{Depth: svn.DepthInfinity, Verbose: true}, func(s *Status) error {
		switch s.NodeStatus {
		case StatusUnversioned, StatusIgnored, StatusExternal:
			return nil
		case StatusNormal, StatusMissing:
			if !s.Conflicted && !s.Switched && s.TextStatus != StatusModified && s.PropertyStatus != StatusModified {
				paths = append(paths, s)
				return nil
			}
		case StatusNone, StatusModified, StatusAdded, StatusDeleted, StatusReplaced, StatusObstructed, StatusConflicted, StatusIncomplete:
		}
		return svn.NewError(svn.ErrClientModified, s.Path+" has local modifications")
	})
	if err != nil {
		return err
	}
	for _, s := range slices.Backward(paths) {
		if s.Kind == svn.NodeDir {
			if s.Path != database.wcRoot {
				_ = removeDirectory(s.Path, false)
			}
		} else if err = removeFile(s.Path); err != nil {
			return err
		}
	}
	return nil
}

// RemoveDirectoryExternal detaches a clean nested WC, leaving unversioned
// files and independently registered child externals in place. It returns
// svn.ErrWCLeftLocalMod if the directory stays because of them.
func RemoveDirectoryExternal(ctx context.Context, targetPath string) error {
	nested, err := openDirectoryExternal(ctx, targetPath)
	if err != nil {
		return err
	}
	lock, err := nested.AcquireLock(ctx, targetPath, -1)
	if err != nil {
		_ = nested.Close()
		return err
	}
	if err = nested.removeUnmodified(ctx); err != nil {
		_ = lock.Release(context.WithoutCancel(ctx))
		_ = nested.Close()
		return err
	}
	// Windows cannot remove an open database. The lock is not released: it goes with the database.
	if err = nested.Close(); err != nil {
		return err
	}
	adminDir := filepath.Join(targetPath, adminDirName)
	if err = os.RemoveAll(adminDir); err != nil {
		removeErr := fmt.Errorf("remove external administrative directory: %w", err)
		if _, statErr := os.Lstat(filepath.Join(adminDir, wcDBFileName)); errors.Is(statErr, os.ErrNotExist) {
			return errors.Join(ErrExternalDetached, removeErr)
		}
		return removeErr
	}
	if err = removeDirectory(targetPath, false); err != nil {
		return errors.Join(ErrExternalDetached, err)
	}
	if _, err = os.Lstat(targetPath); err == nil {
		return svn.NewError(svn.ErrWCLeftLocalMod, fmt.Sprintf("'%s' still has unversioned files", targetPath))
	}
	return nil
}

// ErrExternalDetached marks an error returned after an external has already
// been detached from version control — either a directory external whose nested
// .svn administrative directory was already removed (before root-directory
// removal or EXTERNALS unregistering failed), or a file external whose metadata
// detachment already committed (before WORK_QUEUE replay failed). Callers must
// not re-register the external in EXTERNALS, or a later retry could delete an
// independent replacement working copy.
var ErrExternalDetached = errors.New("external already detached")

// ErrExternalRestore marks a failure to re-register a retriable (locked or
// obstructed file) external in EXTERNALS after removal did not complete, so
// callers do not swallow the underlying obstruction/lock error and can retry
// restoration during abort recovery.
var ErrExternalRestore = errors.New("restore external registration failed")

// ErrExternalParentCleanup marks an error returned by RemoveExternal after the
// external itself was already removed and unregistered, during empty-parent
// cleanup, so callers know not to restore the detached registration.
var ErrExternalParentCleanup = errors.New("external parent cleanup failed")

// RemoveExternal removes a registered external and the directories above it that it leaves empty.
// Unless forced it keeps an edited file as an unversioned one and returns svn.ErrWCLeftLocalMod.
// A locked external stays registered, so that the next update removes it.
func (database *Database) RemoveExternal(ctx context.Context, external External, force bool) error {
	return database.RemoveExternalWithEnclosing(ctx, external, force, nil)
}

// RemoveExternalWithEnclosing behaves like RemoveExternal, additionally
// treating any path in enclosing (a pre-update or pre-exclusion snapshot of
// directory externals registered in database) as a candidate enclosing
// external even if its EXTERNALS row was already cleared during refresh.
func (database *Database) RemoveExternalWithEnclosing(ctx context.Context, external External, force bool, enclosing map[string]External) error {
	if database == nil || database.sql == nil {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	targetPath, missing, err := database.externalRemovalPath(external.LocalPath)
	if err != nil {
		if external.Kind != svn.NodeFile && errors.Is(err, svn.ErrWCObstructedUpdate) {
			return database.retireObstructedDirExternal(ctx, external, err)
		}
		return database.restoreRetriableExternal(ctx, external, err)
	}
	if external.Kind == svn.NodeFile {
		removed, left := database.removeFileExternal(ctx, external, targetPath, missing, force)
		left = database.restoreRetriableExternal(ctx, external, left)
		if !removed || left != nil {
			return left
		}
		if err = database.removeEmptyParents(withoutCancel(ctx), external, enclosing); err != nil {
			return errors.Join(ErrExternalParentCleanup, err)
		}
		return nil
	}
	return database.removeDirectoryExternalEntry(ctx, external, targetPath, missing, enclosing)
}

func (database *Database) retireObstructedDirExternal(ctx context.Context, external External, obstructionErr error) error {
	// Retire directory external registration on symlink obstruction under
	// txGate without following the symlink so callers like --set-depth exclude
	// do not leave a stale EXTERNALS row behind and the DELETE cannot join
	// another goroutine's transaction.
	if err := database.acquireTxGate(ctx); err != nil {
		return err
	}
	_, delErr := database.sql.ExecContext(ctx, `DELETE FROM EXTERNALS WHERE wc_id=? AND local_relpath=?`, database.wcID, external.LocalPath)
	database.releaseTxGate()
	if delErr != nil {
		return sqlTargetError("delete external registration", external.LocalPath, delErr)
	}
	return obstructionErr
}

func (database *Database) removeDirectoryExternalEntry(ctx context.Context, external External, targetPath string, missing bool, enclosing map[string]External) error {
	// Before detaching a directory external on disk, verify no ancestor below
	// the outer WC root belongs to an independent replacement WC (an enclosing
	// .svn that is not a validated enclosing directory external of this WC,
	// unless targetPath itself matches the recorded external on retry after a
	// detached edited enclosing external).
	independent := false
	if !missing {
		var boundaryErr error
		if independent, boundaryErr = database.inIndependentEnclosingWC(ctx, external, targetPath, enclosing); boundaryErr != nil {
			return boundaryErr
		}
	}
	// Hold txGate across EXTERNALS retirement, nested .svn detachment, and any
	// pre-detachment restoration so the DELETE cannot join another goroutine's
	// transaction on this handle and be rolled back after nested .svn is gone.
	// WC-NG format 31/32 has no separate pending-removal table, so
	// pre-detachment retirement is the fail-safe ordering across the
	// SQLite/filesystem boundary (a mid-removal crash leaves an unversioned
	// directory on disk rather than a stale row that could later destroy a
	// replacement WC).
	if err := database.acquireTxGate(ctx); err != nil {
		return err
	}
	left, detachErr := database.detachDirectoryExternalLocked(ctx, external, targetPath, missing, independent)
	database.releaseTxGate()
	if detachErr != nil {
		return detachErr
	}
	if left != nil {
		return left
	}
	if err := database.removeEmptyParents(withoutCancel(ctx), external, enclosing); err != nil {
		return errors.Join(ErrExternalParentCleanup, err)
	}
	return nil
}

// detachDirectoryExternalLocked removes the EXTERNALS row and, when the target
// is neither missing nor inside an independent replacement parent WC, removes
// the target directory external via RemoveDirectoryExternal.
//
// Apache svn 1.15.0 parity note: matching libsvn_client/externals.c
// (handle_external_item_removal -> svn_wc_remove_from_revision_control2), we
// intentionally do NOT reject a URL mismatch on the target WC itself. Locally
// switched clean directory externals (e.g. `svn switch` inside an external
// followed by dropping it) and clean replacement WCs are removed cleanly,
// whereas any WC with local modifications or unversioned files is preserved on
// disk via ErrClientModified / ErrWCLeftLocalMod. By contrast, ancestor WCs
// above the target are verified by validateRegisteredEnclosingWC so removal
// never descends into or prunes an unrelated enclosing working copy.
func (database *Database) detachDirectoryExternalLocked(ctx context.Context, external External, targetPath string, missing, independent bool) (left, fatal error) { //nolint:nonamedreturns // distinguishes soft detachment state from fatal error
	if _, err := database.sql.ExecContext(ctx, `DELETE FROM EXTERNALS WHERE wc_id=? AND local_relpath=?`, database.wcID, external.LocalPath); err != nil {
		return nil, sqlTargetError("delete external registration", external.LocalPath, err)
	}
	if independent {
		return svn.ErrWCObstructedUpdate, nil
	}
	if !missing {
		left = RemoveDirectoryExternal(ctx, targetPath)
	}
	if left != nil && shouldRestoreDirExternalError(left) {
		if restoreErr := database.restoreExternalLocked(withoutCancel(ctx), external); restoreErr != nil {
			return nil, errors.Join(ErrExternalRestore, left, restoreErr)
		}
	}
	return left, nil
}

// lookupRegisteredDirExternals returns all candidate recorded External entries
// for dir: both the live EXTERNALS row (reflecting any switch completed during
// processExternals) and the pre-update/pre-exclusion snapshot entry if distinct.
func (database *Database) lookupRegisteredDirExternals(ctx context.Context, dir string, enclosing map[string]External) ([]External, error) {
	var candidates []External
	var defReposPath, opRev, pegRev string
	err := database.sql.QueryRowContext(ctx,
		`SELECT COALESCE(def_repos_relpath,''),COALESCE(def_operational_revision,''),COALESCE(def_revision,'') FROM EXTERNALS WHERE wc_id=? AND local_relpath=? AND kind='dir'`,
		database.wcID, dir).Scan(&defReposPath, &opRev, &pegRev)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, sqlTargetError("check enclosing external registration", dir, err)
	}
	if err == nil {
		live := External{
			LocalPath:           dir,
			Kind:                svn.NodeDir,
			DefinitionReposPath: defReposPath,
		}
		if live.Operative, live.OperativeRevision, err = storedExternalRevision(opRev); err != nil {
			return nil, err
		}
		if live.Peg, live.PegRevision, err = storedExternalRevision(pegRev); err != nil {
			return nil, err
		}
		candidates = append(candidates, live)
	}
	if snap, ok := enclosing[dir]; ok && snap.Kind == svn.NodeDir {
		switch {
		case len(candidates) == 0:
			candidates = append(candidates, snap)
		case candidates[0].DefinitionReposPath == snap.DefinitionReposPath && candidates[0].Operative == snap.Operative && candidates[0].Peg == snap.Peg:
			candidates[0].OperativeURL = snap.OperativeURL
		default:
			candidates = append(candidates, snap)
		}
	}
	return candidates, nil
}

type wcIdentity struct {
	url string
}

func expectedExternalURL(repositoryRoot, location string) (string, bool) {
	if location == "" {
		return "", false
	}
	root, err := url.Parse(repositoryRoot)
	if err != nil {
		return "", false
	}
	switch {
	case strings.Contains(location, "://"):
		return svnpath.URICanonicalize(location), true
	case strings.HasPrefix(location, "//"):
		return svnpath.URICanonicalize(root.Scheme + ":" + location), true
	case strings.HasPrefix(location, "/"):
		return svnpath.URICanonicalize(root.Scheme + "://" + root.Host + path.Clean(location)), true
	default:
		joined, joinErr := url.JoinPath(svnpath.URICanonicalize(strings.TrimSuffix(repositoryRoot, "/") + "/" + location))
		if joinErr != nil {
			return "", false
		}
		return svnpath.URICanonicalize(joined), true
	}
}

func inspectWCIdentityReadOnly(ctx context.Context, root string, adminStat os.FileInfo) (wcIdentity, error) {
	if !adminStat.IsDir() {
		return wcIdentity{}, svn.ErrWCObstructedUpdate
	}
	dbStat, dbErr := os.Lstat(filepath.Join(root, adminDirName, wcDBFileName))
	if dbErr != nil && !errors.Is(dbErr, os.ErrNotExist) {
		return wcIdentity{}, fmt.Errorf("inspect wc database: %w", dbErr)
	}
	if dbErr == nil && !dbStat.Mode().IsRegular() {
		return wcIdentity{}, svn.ErrWCObstructedUpdate
	}
	child, err := Open(ctx, root, Options{})
	if err != nil {
		return wcIdentity{}, err
	}
	defer func() { _ = child.Close() }()
	if child.RootPath() != root {
		return wcIdentity{}, svn.ErrWCObstructedUpdate
	}
	info, err := child.Info(ctx, root)
	if err != nil {
		return wcIdentity{}, err
	}
	return wcIdentity{
		url: svnpath.URICanonicalize(info.URL),
	}, nil
}

// matchesExternalIdentity checks whether an on-disk WC matches a recorded
// External. When OperativeURL has been resolved through peg history by the
// caller (e.g. "-r1 ^/renamed@2" -> "^/orig"), compare against that verified
// operative URL; otherwise compare strictly against expectedExternalURL so an
// unrelated WC from the same repository at the same revision is never trusted.
func (database *Database) matchesExternalIdentity(actual wcIdentity, recorded External) bool {
	if recorded.OperativeURL != "" {
		return actual.url == svnpath.URICanonicalize(recorded.OperativeURL)
	}
	wantURL, ok := expectedExternalURL(database.RepositoryRoot(), recorded.DefinitionReposPath)
	if !ok {
		return false
	}
	return actual.url == wantURL
}

// validateRegisteredEnclosingWC checks that the on-disk WC at dir matches at
// least one candidate recorded External (live registration or pre-update
// snapshot), read-only after symlink checks, so an enclosing external replaced
// by an independent WC is never trusted while switched externals succeed.
func (database *Database) validateRegisteredEnclosingWC(ctx context.Context, dir string, adminStat os.FileInfo, candidates []External) (bool, error) {
	actual, err := inspectWCIdentityReadOnly(ctx, database.absolutePath(dir), adminStat)
	if err != nil {
		return false, err
	}
	for _, recorded := range candidates {
		if database.matchesExternalIdentity(actual, recorded) {
			return true, nil
		}
	}
	return false, nil
}

// matchesDetachedChildExternalRetry checks whether targetPath is a locked child
// directory external retrying after an edited enclosing directory external at
// ancestorDir was already detached on an earlier update (matching Apache
// svn 1.15.0 within standard WC-NG format 31/32 schema, which stores no
// separate detached-parent history table):
//   - ancestorDir is not a deleted versioned node in database;
//   - targetPath is a real WC matching external's operative identity;
//   - ancestorDir does not own targetPath in its own NODES_CURRENT or EXTERNALS.
//
// Apache svn 1.15.0 parity note: because standard WC-NG format 31/32 has no
// detached-parent history table, an earlier update that drops both an edited
// enclosing external (detached per Apache svn, left on disk) and a locked child
// external (kept in EXTERNALS for retry) leaves ancestorDir unregistered when
// the retry runs after cleanup. Removing this fallback would break that retry
// workflow; RemoveDirectoryExternal still preserves targetPath if it contains
// any local modifications or unversioned files.
func (database *Database) matchesDetachedChildExternalRetry(ctx context.Context, external External, targetPath, ancestorDir string, ancestorStat os.FileInfo) bool {
	if outerNode, err := database.readNode(ctx, "NODES_CURRENT", ancestorDir); err == nil && outerNode.presence != string(PresenceNotPresent) {
		return false
	}
	targetStat, err := os.Lstat(filepath.Join(targetPath, adminDirName))
	if err != nil {
		return false
	}
	actual, err := inspectWCIdentityReadOnly(ctx, targetPath, targetStat)
	if err != nil {
		return false
	}
	if !database.matchesExternalIdentity(actual, external) || !ancestorStat.IsDir() {
		return false
	}
	ancestorRoot := database.absolutePath(ancestorDir)
	dbStat, dbErr := os.Lstat(filepath.Join(ancestorRoot, adminDirName, wcDBFileName))
	if dbErr != nil || !dbStat.Mode().IsRegular() {
		return false
	}
	ancestorDB, openErr := Open(ctx, ancestorRoot, Options{})
	if openErr != nil {
		return false
	}
	defer func() { _ = ancestorDB.Close() }()
	if ancestorDB.RootPath() != ancestorRoot {
		return false
	}
	childRel, relErr := ancestorDB.localRelpath(targetPath)
	if relErr != nil {
		return false
	}
	if node, nodeErr := ancestorDB.readNode(ctx, "NODES_CURRENT", childRel); nodeErr == nil &&
		(node.presence == string(PresenceNormal) || node.presence == string(PresenceIncomplete)) {
		return false
	}
	for rel := childRel; rel != ""; rel = svnpath.RelpathDirname(rel) {
		var ownedByAncestor bool
		if extErr := ancestorDB.sql.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM EXTERNALS WHERE wc_id=? AND local_relpath=?)`, ancestorDB.wcID, rel).Scan(&ownedByAncestor); extErr != nil || ownedByAncestor {
			return false
		}
	}
	return true
}

// inIndependentEnclosingWC reports whether any ancestor directory below the
// outer WC root contains an .svn entry belonging to an independent replacement
// working copy rather than a validated enclosing external of database.
func (database *Database) inIndependentEnclosingWC(ctx context.Context, external External, targetPath string, enclosing map[string]External) (bool, error) {
	parent := svnpath.RelpathDirname(external.LocalPath)
	for dir := parent; dir != ""; dir = svnpath.RelpathDirname(dir) {
		stat, err := os.Lstat(filepath.Join(database.absolutePath(dir), adminDirName))
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("inspect ancestor working-copy boundary %q: %w", dir, err)
		}
		allowed, checkErr := database.enclosingBoundaryAllowsRemoval(ctx, external, targetPath, dir, stat, enclosing)
		if checkErr != nil || !allowed {
			return !allowed, checkErr
		}
	}
	return false, nil
}

func (database *Database) enclosingBoundaryAllowsRemoval(ctx context.Context, external External, targetPath, dir string, stat os.FileInfo, enclosing map[string]External) (bool, error) {
	candidates, err := database.lookupRegisteredDirExternals(ctx, dir, enclosing)
	if err != nil {
		return false, err
	}
	if len(candidates) == 0 {
		return database.matchesDetachedChildExternalRetry(ctx, external, targetPath, dir, stat), nil
	}
	matches, valErr := database.validateRegisteredEnclosingWC(ctx, dir, stat, candidates)
	if valErr != nil {
		if errors.Is(valErr, svn.ErrWCObstructedUpdate) {
			return false, nil
		}
		return false, valErr
	}
	return matches, nil
}

// shouldRestoreDirExternalError reports whether a directory external removal
// failed before nested .svn detachment and should stay registered for retry.
//
// Apache svn 1.15.0 parity note: ErrClientModified (a dropped directory
// external with local edits) and ErrWCObstructedUpdate (replaced by a plain
// file or directory without .svn) are intentionally NOT re-registered — there
// is no parent NODES row to detach, and Apache svn leaves them unversioned
// ('?') without repeated removal warnings on subsequent updates.
func shouldRestoreDirExternalError(err error) bool {
	return !errors.Is(err, ErrExternalDetached) &&
		!errors.Is(err, svn.ErrWCLeftLocalMod) &&
		!errors.Is(err, svn.ErrClientModified) &&
		!errors.Is(err, svn.ErrWCObstructedUpdate)
}

// restoreRetriableExternal re-registers obstructed file externals (whose parent
// NODES metadata was not detached) so a later update retries once unobstructed.
func (database *Database) restoreRetriableExternal(ctx context.Context, external External, err error) error {
	if errors.Is(err, ErrExternalDetached) || external.Kind != svn.NodeFile || !errors.Is(err, svn.ErrWCObstructedUpdate) {
		return err
	}
	if restoreErr := database.RestoreExternal(withoutCancel(ctx), external); restoreErr != nil {
		return errors.Join(ErrExternalRestore, err, restoreErr)
	}
	return err
}

// externalRemovalPath delegates to walkExternalPath, treating missing
// components and regular-file ancestors as an already-absent external.
func (database *Database) externalRemovalPath(local string) (string, bool, error) {
	walk, err := database.walkExternalPath(local)
	if err != nil {
		return "", false, err
	}
	return walk.fullPath, walk.state != externalPathExists, nil
}

// RegisterExternal inserts external into EXTERNALS if it is not already present.
func (database *Database) RegisterExternal(ctx context.Context, external External) error {
	if database == nil || database.sql == nil {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	if err := database.acquireTxGate(ctx); err != nil {
		return err
	}
	defer database.releaseTxGate()
	_, err := database.sql.ExecContext(ctx, `INSERT OR IGNORE INTO EXTERNALS
 (wc_id,local_relpath,parent_relpath,repos_id,presence,kind,def_local_relpath,def_repos_relpath,def_operational_revision,def_revision)
 VALUES (?,?,?,?,?,?,?,?,NULLIF(?,''),NULLIF(?,''))`, database.wcID, external.LocalPath, external.ParentPath, external.RepositoryID,
		external.Presence, external.Kind.String(), external.DefinitionPath, external.DefinitionReposPath,
		externalRevisionValue(external.Operative), externalRevisionValue(external.Peg))
	return sqlTargetError("register external", external.LocalPath, err)
}

// RestoreExternal re-registers external into EXTERNALS only when it still
// represents a tracked pending removal, preventing resurrection of retired
// incoming-file externals or file externals detached by another operation:
//   - For file externals, insertion requires an existing file_external=1 row in NODES.
//   - For directory externals, insertion requires no normal or incomplete
//     non-external node at the same path in NODES_CURRENT.
func (database *Database) RestoreExternal(ctx context.Context, external External) error {
	if database == nil || database.sql == nil {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	if err := database.acquireTxGate(ctx); err != nil {
		return err
	}
	defer database.releaseTxGate()
	return database.restoreExternalLocked(ctx, external)
}

func (database *Database) restoreExternalLocked(ctx context.Context, external External) error {
	if external.Kind == svn.NodeFile {
		_, err := database.sql.ExecContext(ctx, `INSERT OR IGNORE INTO EXTERNALS
 (wc_id,local_relpath,parent_relpath,repos_id,presence,kind,def_local_relpath,def_repos_relpath,def_operational_revision,def_revision)
 SELECT ?,?,?,?,?,?,?,?,NULLIF(?,''),NULLIF(?,'')
 WHERE EXISTS (SELECT 1 FROM NODES WHERE wc_id=? AND local_relpath=? AND file_external=1)`,
			database.wcID, external.LocalPath, external.ParentPath, external.RepositoryID,
			external.Presence, external.Kind.String(), external.DefinitionPath, external.DefinitionReposPath,
			externalRevisionValue(external.Operative), externalRevisionValue(external.Peg),
			database.wcID, external.LocalPath)
		return sqlTargetError("restore external", external.LocalPath, err)
	}
	_, err := database.sql.ExecContext(ctx, `INSERT OR IGNORE INTO EXTERNALS
 (wc_id,local_relpath,parent_relpath,repos_id,presence,kind,def_local_relpath,def_repos_relpath,def_operational_revision,def_revision)
 SELECT ?,?,?,?,?,?,?,?,NULLIF(?,''),NULLIF(?,'')
 WHERE NOT EXISTS (SELECT 1 FROM NODES_CURRENT WHERE wc_id=? AND local_relpath=? AND presence IN ('normal','incomplete') AND COALESCE(file_external,0)=0)`,
		database.wcID, external.LocalPath, external.ParentPath, external.RepositoryID,
		external.Presence, external.Kind.String(), external.DefinitionPath, external.DefinitionReposPath,
		externalRevisionValue(external.Operative), externalRevisionValue(external.Peg),
		database.wcID, external.LocalPath)
	return sqlTargetError("restore external", external.LocalPath, err)
}

// removeFileExternal atomically detaches a file external's ACTUAL_NODE, NODES,
// and EXTERNALS metadata in a single write-locked SQLite savepoint. When the
// working file should be deleted (left == nil && !missing), it enqueues
// standard Apache WC-NG WORK_QUEUE items — (file-remove <relpath>) followed by
// non-recursive (dir-remove <parent>) items for eligible empty parent
// directories owned by this WC — and immediately replays them inside the same
// savepoint with withoutCancel(ctx) (matching updateEditor.commitUpdate in
// wc/update_editor.go). Using standard WC-NG work items avoids cross-device
// EXDEV issues, symlinked .svn/tmp staging risks, and non-standard schema or
// opcodes that would break Apache `svn cleanup` interoperability.
//
// Directory obstructions are rejected with svn.ErrWCObstructedUpdate before
// mutating SQLite (even with force=true), and ACTUAL_NODE/NODES rows are only
// deleted when a tracked file_external=1 node exists so clearing a stale
// EXTERNALS row never erases unrelated tree conflicts.
func (database *Database) removeFileExternal(ctx context.Context, external External, targetPath string, missing, force bool) (bool, error) {
	remove, left := database.canRemoveFileExternal(ctx, targetPath, missing, force)
	if !remove && !errors.Is(left, svn.ErrWCLeftLocalMod) {
		return false, left
	}
	var workItems [][]byte
	if left == nil && !missing {
		var err error
		if workItems, err = database.prepareFileExternalRemovalWork(ctx, external, targetPath); err != nil {
			return false, err
		}
	}
	if err := database.detachAndReplayFileExternal(ctx, external, workItems); err != nil {
		return false, err
	}
	return true, left
}

// detachAndReplayFileExternal detaches metadata, inserts standard WC-NG
// WORK_QUEUE items, and immediately replays those exact items inside one
// BEGIN IMMEDIATE transaction under txGate -> workQueueMu (matching
// updateEditor.commitUpdate):
//   - when workItems is non-empty (working file will be unlinked), a guarded
//     RestoreExternal runs BEFORE BEGIN IMMEDIATE so even if collectExternals
//     already cleared EXTERNALS and the process crashes after unlink before
//     COMMIT, SQLite rolls back BEGIN IMMEDIATE leaving both file_external=1
//     in NODES and EXTERNALS intact for retry;
//   - BEGIN IMMEDIATE acquires SQLite's RESERVED write lock before reading
//     NODES (honoring busy_timeout under concurrent disjoint-subtree handles),
//     and ROLLBACK always fully aborts the transaction even under
//     journal_mode=DELETE with concurrent readers;
//   - because Apache WC-NG format 31/32 WORK_QUEUE has only (id, work) with no
//     lock-scope column, keeping replay inside the transaction prevents
//     concurrent RunWorkQueue/Cleanup calls on disjoint subtrees from seeing or
//     executing these rows without owning this external's WC lock;
//   - when completed == 0 (including both pre-unlink errors and the narrow
//     edge case where unlink succeeded before DELETE FROM WORK_QUEUE failed),
//     rolling back restores NODES (file_external=1) and leaves WORK_QUEUE empty
//     without setting ErrExternalDetached: EXTERNALS stays durably registered,
//     so the next retry sees missing == true, cleanly detaches NODES and
//     EXTERNALS, and prunes empty parents;
//   - when completed > 0 (e.g. file-remove completed and a later parent
//     dir-remove failed), COMMIT commits the detached metadata plus the
//     remaining WORK_QUEUE items and returns ErrExternalDetached so callers do
//     not resurrect EXTERNALS while cleanup drains the remaining work item
//     (if COMMIT itself fails and rolls back, ErrExternalDetached is omitted so
//     reconciliation restores EXTERNALS for retry).
func (database *Database) detachAndReplayFileExternal(ctx context.Context, external External, workItems [][]byte) error {
	localPath := external.LocalPath
	if len(workItems) > 0 {
		if err := database.RestoreExternal(ctx, external); err != nil {
			return err
		}
	}
	deleteStmt, err := database.prepare(ctx, stmtWorkQueueDelete)
	if err != nil {
		return err
	}
	if err = database.beginImmediate(ctx); err != nil {
		return sqlTargetError("begin file external removal", localPath, err)
	}
	committed := false
	defer func() {
		if !committed {
			database.rollbackImmediate(ctx)
		}
	}()
	database.workQueueMu.Lock()
	workIDs, err := database.detachFileExternalMetadataLocked(ctx, localPath, workItems)
	if err != nil {
		database.workQueueMu.Unlock()
		return err
	}
	var completed int
	var runErr error
	if len(workIDs) > 0 {
		completed, runErr = database.runWorkEntriesLocked(withoutCancel(ctx), deleteStmt, workIDs)
	}
	database.workQueueMu.Unlock()
	if runErr != nil && completed == 0 {
		return runErr
	}
	if commitErr := database.commitImmediate(withoutCancel(ctx)); commitErr != nil {
		if runErr != nil {
			return errors.Join(runErr, sqlTargetError("commit partial file external removal", localPath, commitErr))
		}
		return sqlTargetError("commit file external removal", localPath, commitErr)
	}
	committed = true
	if runErr != nil {
		return errors.Join(ErrExternalDetached, runErr)
	}
	return nil
}

func (database *Database) prepareFileExternalRemovalWork(ctx context.Context, external External, targetPath string) ([][]byte, error) {
	stat, err := os.Lstat(targetPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect file external before removal: %w", err)
	}
	if stat.IsDir() {
		return nil, svn.ErrWCObstructedUpdate
	}
	return database.buildFileExternalRemovalWork(ctx, external)
}

// buildFileExternalRemovalWork builds standard Apache WC-NG work items for
// removing external.LocalPath plus any prunable parent directories owned by
// database up through external.DefinitionPath.
func (database *Database) buildFileExternalRemovalWork(ctx context.Context, external External) ([][]byte, error) {
	fileWork, err := FileRemoveWork(external.LocalPath).MarshalBinary()
	if err != nil {
		return nil, fmt.Errorf("encode file external removal work item: %w", err)
	}
	items := [][]byte{fileWork}
	parent := svnpath.RelpathDirname(external.LocalPath)
	if parent != "" {
		walk, walkErr := database.walkExternalPath(parent)
		if walkErr != nil {
			return nil, walkErr
		}
		parent = walk.deepestDir
	}
	if parent == "" || !svnpath.RelpathIsAncestor(external.DefinitionPath, parent) {
		return items, nil
	}
	inNested, nestedErr := database.hasNestedWCBoundary(parent)
	if nestedErr != nil {
		return nil, nestedErr
	}
	if inNested {
		return items, nil
	}
	for dir := parent; dir != ""; dir = svnpath.RelpathDirname(dir) {
		node, nodeErr := database.readNode(ctx, "NODES_CURRENT", dir)
		if nodeErr != nil && !errors.Is(nodeErr, svn.ErrWCPathNotFound) {
			return nil, nodeErr
		}
		if nodeErr == nil && (node.presence == string(PresenceNormal) || node.presence == string(PresenceIncomplete)) {
			break
		}
		dirWork, encErr := DirectoryRemoveWork(dir, false).MarshalBinary()
		if encErr != nil {
			return nil, fmt.Errorf("encode parent directory removal work item: %w", encErr)
		}
		items = append(items, dirWork)
		if dir == external.DefinitionPath {
			break
		}
	}
	return items, nil
}

func (database *Database) detachFileExternalMetadata(ctx context.Context, localPath string, workItems [][]byte) ([]int64, error) {
	if err := database.beginImmediate(ctx); err != nil {
		return nil, sqlTargetError("begin file external removal", localPath, err)
	}
	committed := false
	defer func() {
		if !committed {
			database.rollbackImmediate(ctx)
		}
	}()
	database.workQueueMu.Lock()
	workIDs, err := database.detachFileExternalMetadataLocked(ctx, localPath, workItems)
	database.workQueueMu.Unlock()
	if err != nil {
		return nil, err
	}
	if err = database.commitImmediate(ctx); err != nil {
		return nil, sqlTargetError("commit file external removal", localPath, err)
	}
	committed = true
	return workIDs, nil
}

func (database *Database) detachFileExternalMetadataLocked(ctx context.Context, localPath string, workItems [][]byte) ([]int64, error) {
	var hasFileExternal bool
	if err := database.sql.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM NODES WHERE wc_id=? AND local_relpath=? AND file_external=1)`, database.wcID, localPath).Scan(&hasFileExternal); err != nil {
		return nil, sqlTargetError("check file external node", localPath, err)
	}
	if hasFileExternal {
		if _, err := database.sql.ExecContext(ctx, `DELETE FROM ACTUAL_NODE WHERE wc_id=? AND local_relpath=?`, database.wcID, localPath); err != nil {
			return nil, sqlTargetError("delete changes of file external", localPath, err)
		}
		if _, err := database.sql.ExecContext(ctx, `DELETE FROM NODES WHERE wc_id=? AND local_relpath=? AND (file_external=1 OR (op_depth>0 AND presence='base-deleted'))`, database.wcID, localPath); err != nil {
			return nil, sqlTargetError("delete file external node", localPath, err)
		}
	}
	if _, err := database.sql.ExecContext(ctx, `DELETE FROM EXTERNALS WHERE wc_id=? AND local_relpath=?`, database.wcID, localPath); err != nil {
		return nil, sqlTargetError("delete external registration", localPath, err)
	}
	workIDs := make([]int64, 0, len(workItems))
	for _, workData := range workItems {
		res, execErr := database.sql.ExecContext(ctx, `INSERT INTO WORK_QUEUE (work) VALUES (?)`, workData)
		if execErr != nil {
			return nil, sqlTargetError("enqueue file external removal", localPath, execErr)
		}
		id, idErr := res.LastInsertId()
		if idErr != nil {
			return nil, sqlTargetError("read file external removal work id", localPath, idErr)
		}
		workIDs = append(workIDs, id)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	return workIDs, nil
}

// removeEmptyParents prunes empty parent directories from the external up
// through external.DefinitionPath, stopping at any normal/incomplete versioned
// node (regardless of kind), regular file, non-empty directory, or ancestor
// above external.DefinitionPath. This cleans up both unversioned intermediate
// directories and versioned-but-non-normal directories (excluded, not-present,
// or scheduled-for-deletion) left empty after the external is removed.
// Like libsvn_client/externals.c: handle_external_item_removal.
func (database *Database) removeEmptyParents(ctx context.Context, external External, enclosing map[string]External) error {
	parent := svnpath.RelpathDirname(external.LocalPath)
	if parent != "" {
		walk, err := database.walkExternalPath(parent)
		if err != nil {
			return err
		}
		parent = walk.deepestDir
	}
	// Never prune ancestors above external.DefinitionPath (e.g. when the
	// defining directory itself is already absent on disk).
	if parent == "" || !svnpath.RelpathIsAncestor(external.DefinitionPath, parent) {
		return nil
	}
	owner, top, ownerRoot, err := database.enclosingParentOwner(ctx, parent, external.DefinitionPath, enclosing)
	if err != nil || owner == nil {
		return err
	}
	if owner != database {
		defer func() { _ = owner.Close() }()
	}
	prune := func() error {
		for dir := parent; dir != ""; dir = svnpath.RelpathDirname(dir) {
			stop, pruneErr := removeEmptyParentDir(ctx, owner, database.absolutePath(dir))
			if stop || pruneErr != nil || dir == top {
				return pruneErr
			}
		}
		return nil
	}
	if owner == database {
		return prune()
	}
	if lockErr := owner.WithLock(ctx, ownerRoot, false, prune); lockErr != nil && !errors.Is(lockErr, svn.ErrWCLocked) {
		return lockErr
	}
	return nil
}

func (database *Database) enclosingParentOwner(ctx context.Context, parent, defPath string, enclosing map[string]External) (*Database, string, string, error) {
	// Scan ALL ancestors below the outer WC root (including above defPath and
	// above any registered enclosing external):
	//  - If ANY ancestor has .svn that is not a validated enclosing directory
	//    external of database (unregistered or URL-mismatched replacement WC),
	//    stop pruning completely (return nil owner) so even --keep-local
	//    deleted directories inside that replacement WC are never touched.
	//  - Otherwise, open the deepest validated enclosing directory external
	//    writable (rejecting symlinks/corrupt .svn) and bound pruning at the
	//    deeper of ownerDir and defPath.
	var ownerDir string
	var ownerStat os.FileInfo
	for dir := parent; dir != ""; dir = svnpath.RelpathDirname(dir) {
		root := database.absolutePath(dir)
		stat, err := os.Lstat(filepath.Join(root, adminDirName))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, "", "", fmt.Errorf("inspect directory above external: %w", err)
		}
		candidates, regErr := database.lookupRegisteredDirExternals(ctx, dir, enclosing)
		if regErr != nil {
			return nil, "", "", regErr
		}
		if len(candidates) == 0 {
			return nil, "", "", nil
		}
		matches, valErr := database.validateRegisteredEnclosingWC(ctx, dir, stat, candidates)
		if valErr != nil {
			return nil, "", "", valErr
		}
		if !matches {
			return nil, "", "", nil
		}
		if ownerDir == "" {
			ownerDir = dir
			ownerStat = stat
		}
	}
	if ownerDir == "" {
		return database, defPath, "", nil
	}
	root := database.absolutePath(ownerDir)
	owner, openErr := openValidatedEnclosingWC(ctx, root, ownerStat)
	if openErr != nil {
		return nil, "", "", openErr
	}
	top := defPath
	if svnpath.RelpathIsAncestor(defPath, ownerDir) {
		top = ownerDir
	}
	return owner, top, root, nil
}

func openValidatedEnclosingWC(ctx context.Context, root string, adminStat os.FileInfo) (*Database, error) {
	if !adminStat.IsDir() {
		return nil, svn.ErrWCObstructedUpdate
	}
	// Reject a symlinked or non-regular wc.db inside a real .svn directory
	// before Open follows it into another working copy's database.
	dbStat, dbErr := os.Lstat(filepath.Join(root, adminDirName, wcDBFileName))
	if dbErr != nil && !errors.Is(dbErr, os.ErrNotExist) {
		return nil, fmt.Errorf("inspect enclosing wc database: %w", dbErr)
	}
	if dbErr == nil && !dbStat.Mode().IsRegular() {
		return nil, svn.ErrWCObstructedUpdate
	}
	owner, err := Open(ctx, root, Options{Writable: true})
	if err != nil {
		return nil, err
	}
	if owner.RootPath() != root {
		_ = owner.Close()
		return nil, svn.ErrWCObstructedUpdate
	}
	return owner, nil
}

func removeEmptyParentDir(ctx context.Context, owner *Database, name string) (bool, error) {
	relpath, err := owner.localRelpath(name)
	if err != nil {
		return true, err
	}
	node, err := owner.readNode(ctx, "NODES_CURRENT", relpath)
	if err != nil && !errors.Is(err, svn.ErrWCPathNotFound) {
		return true, err
	}
	// Protect any normal/incomplete versioned node regardless of kind so
	// stale external cleanup never removes an empty directory obstructing
	// a normal versioned file (turning an obstruction into a missing file).
	if err == nil && (node.presence == string(PresenceNormal) || node.presence == string(PresenceIncomplete)) {
		return true, nil
	}
	stat, statErr := os.Lstat(name)
	if errors.Is(statErr, os.ErrNotExist) {
		return false, nil
	}
	if statErr != nil {
		return true, fmt.Errorf("inspect parent directory before removal: %w", statErr)
	}
	if !stat.IsDir() {
		return true, nil
	}
	if err = os.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
		return true, nil // Not empty: the directory stays.
	}
	return false, nil
}

func (database *Database) canRemoveFileExternal(ctx context.Context, targetPath string, missing, force bool) (bool, error) {
	info, err := database.Info(ctx, targetPath)
	if missing && errors.Is(err, svn.ErrWCPathNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if !info.FileExternal {
		if info.Presence == PresenceNotPresent && missing {
			return true, nil
		}
		return false, svn.ErrWCObstructedUpdate
	}
	if force || missing {
		return true, nil
	}
	if info.Schedule == ScheduleDelete {
		// Under `svn delete --keep-local`, statusForInfo skips property and
		// filesystem comparison; probe against base pristine content anyway so
		// locally edited file externals are preserved (matching svn 1.15.0).
		probe := *info
		probe.Schedule = ScheduleNormal
		probe.Presence = PresenceNormal
		info = &probe
	}
	status, err := database.statusForInfo(ctx, info)
	if err != nil {
		return false, err
	}
	if status.NodeStatus == StatusObstructed || status.TextStatus == StatusObstructed {
		// An empty directory (or other kind mismatch) replacing a file external
		// must not be unlinked or silently detached when force is false.
		return false, svn.ErrWCObstructedUpdate
	}
	if status.TextStatus == StatusModified || status.PropertyStatus == StatusModified || status.Conflicted {
		return false, svn.NewError(svn.ErrWCLeftLocalMod, "modified file external "+targetPath)
	}
	return true, nil
}
