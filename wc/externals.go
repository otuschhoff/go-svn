package wc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/svn"
)

// ExternalDefinition is one svn:externals directive before resolving its URL.
type ExternalDefinition struct {
	Legacy            bool
	LocalPath         string
	URL               string
	OperativeRevision svn.Revision
	PegRevision       svn.Revision
}

// InstallFileExternal updates a file external, merging compatible local text edits.
// The force argument does not override obstructions or incompatible edits.
func (database *Database) InstallFileExternal(ctx context.Context, targetPath, repositoryRoot, repositoryUUID, repositoryPath string, revision svn.Revnum, properties svn.Props, contents []byte, changedRevision svn.Revnum, changedDate time.Time, changedAuthor string, _ bool) error {
	relpath, err := database.localRelpath(targetPath)
	if err != nil {
		return err
	}
	modified, err := database.modifiedFileExternal(ctx, targetPath, repositoryUUID, properties)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil { //nolint:gosec // Working-copy directories use the standard mode filtered by the user umask.
		return errctx.Wrap("create file external directory", err)
	}
	sha1Checksum, err := database.installPristineBytes(ctx, contents)
	if err != nil {
		return err
	}
	if _, err = database.sql.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return errctx.Wrap("begin file external installation", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = database.sql.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		}
	}()
	// A file external switches independently of its defining directory.
	var source string
	if modified != nil && !modified.Checksum.Equal(sha1Checksum) {
		editor := &updateEditor{database: database, target: revision, repositoryTarget: relpath, repositoryBase: strings.TrimPrefix(repositoryPath, "/"), original: map[string]nodeRow{relpath: {reposPath: modified.RepositoryPath, revision: modified.Revision}}}
		editor.options.SwitchURL = repositoryRoot + "/" + editor.repositoryBase
		file := updateFile{editor: editor, path: relpath, baseChecksum: modified.Checksum, baseRevision: modified.Revision, baseProps: modified.BaseProperties, workingProps: modified.WorkingProperties, props: properties}
		source, err = file.mergeLocalChanges(ctx, contents)
		if err != nil {
			return err
		}
	}
	info := Info{
		RelativePath: relpath, RepositoryRoot: repositoryRoot, RepositoryUUID: repositoryUUID,
		RepositoryPath: repositoryPath, Revision: revision, BaseProperties: properties, Checksum: &sha1Checksum,
		ChangedRevision: changedRevision, ChangedDate: changedDate, ChangedAuthor: changedAuthor,
	}
	if err := database.saveFileExternal(ctx, &info); err != nil {
		return err
	}
	if err := database.enqueueExternalInstall(ctx, relpath, source, modified != nil); err != nil {
		return err
	}
	if _, err := database.sql.ExecContext(ctx, "COMMIT"); err != nil {
		return errctx.Wrap("commit file external installation", err)
	}
	committed = true
	return database.RunWorkQueue(ctx)
}

func (database *Database) saveFileExternal(ctx context.Context, info *Info) error {
	relpath := info.RelativePath
	parent := path.Dir(relpath)
	if parent == "." {
		parent = ""
	}
	changedMicros := int64(0)
	if !info.ChangedDate.IsZero() {
		changedMicros = info.ChangedDate.UnixMicro()
	}
	repositoryID, err := database.externalRepositoryID(ctx, info.RepositoryRoot, info.RepositoryUUID)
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
		repositoryID, strings.TrimPrefix(info.RepositoryPath, "/"), info.Revision, propertyBytes(info.BaseProperties), info.Checksum.Serialize(),
		info.ChangedRevision, changedMicros, info.ChangedAuthor)
	if err != nil {
		return errctx.Wrap("save file external node", err)
	}
	if _, err = database.sql.ExecContext(ctx, `UPDATE EXTERNALS SET kind='file', repos_id=? WHERE wc_id=? AND local_relpath=?`, repositoryID, database.wcID, relpath); err != nil {
		return errctx.Wrap("update file external registration", err)
	}
	return nil
}

// modifiedFileExternal returns the existing file only when it has mergeable local text edits.
func (database *Database) modifiedFileExternal(ctx context.Context, targetPath, repositoryUUID string, properties svn.Props) (*Info, error) {
	info, err := database.Info(ctx, targetPath)
	if errors.Is(err, svn.ErrWCPathNotFound) {
		_, statErr := os.Lstat(targetPath)
		if errors.Is(statErr, os.ErrNotExist) {
			return nil, nil
		}
		if statErr != nil {
			return nil, errctx.Wrap("inspect file external target", statErr)
		}
		return nil, errctx.Wrap("validate file external target", svn.NewError(svn.ErrWCPathFound, fmt.Sprintf("The file external '%s' can not be created because the node exists.", targetPath)))
	}
	if err != nil {
		return nil, err
	}
	if !info.FileExternal {
		return nil, fmt.Errorf("%w: The file external '%s' cannot overwrite a versioned node", svn.ErrWCObstructedUpdate, targetPath)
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
	if info.Checksum == nil || repositoryUUID != database.RepositoryUUID() || info.RepositoryUUID != repositoryUUID || !propsEqual(info.BaseProperties, properties) || len(properties["svn:special"]) != 0 {
		return nil, svn.ErrWCLeftLocalMod
	}
	return info, nil
}

func (database *Database) externalRepositoryID(ctx context.Context, root, uuid string) (int64, error) {
	root = strings.TrimSuffix(root, "/")
	if _, err := database.sql.ExecContext(ctx, `INSERT OR IGNORE INTO REPOSITORY (root, uuid) VALUES (?, ?)`, root, uuid); err != nil {
		return 0, errctx.Wrap("register external repository", err)
	}
	var id int64
	err := database.sql.QueryRowContext(ctx, `SELECT id FROM REPOSITORY WHERE root=?`, root).Scan(&id)
	return id, errctx.Wrap("look up external repository", err)
}

func (database *Database) enqueueExternalInstall(ctx context.Context, relpath, source string, modified bool) error {
	if modified && source == "" {
		return nil
	}
	if _, err := database.Enqueue(ctx, FileInstallWork(relpath, false, source == "", source)); err != nil {
		return err
	}
	if source != "" {
		_, err := database.Enqueue(ctx, FileRemoveWork(source))
		return err
	}
	return nil
}

// ParseExternals parses both URL-first and legacy path-first svn:externals lines.
func ParseExternals(value string) ([]ExternalDefinition, error) {
	return parseExternals(value, "")
}

func parseExternals(value, defining string) ([]ExternalDefinition, error) {
	var definitions []ExternalDefinition
	for lineNumber, rawLine := range strings.Split(value, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		definition, err := parseExternalLine(line)
		if err != nil {
			if defining != "" {
				if errors.Is(err, svn.ErrClientInvalidExternalsDescription) {
					return nil, errctx.Wrap("parse svn:externals", svn.NewError(svn.ErrClientInvalidExternalsDescription, fmt.Sprintf("Invalid svn:externals property on '%s': %v", defining, err)))
				}
				return nil, errctx.Wrap("parse svn:externals", svn.NewError(svn.ErrClientInvalidExternalsDescription, fmt.Sprintf("Error parsing svn:externals property on '%s': '%s'", defining, line)))
			}
			return nil, fmt.Errorf("invalid svn:externals line %d: %w", lineNumber+1, err)
		}
		definitions = append(definitions, definition)
	}
	return definitions, nil
}

func parseExternalLine(line string) (ExternalDefinition, error) {
	fields, err := splitExternalFields(line)
	if err != nil {
		return ExternalDefinition{}, err
	}
	fields, operative, revIndex, err := externalRevisionOption(fields)
	if err != nil {
		return ExternalDefinition{}, err
	}
	if len(fields) != 2 {
		return ExternalDefinition{}, fmt.Errorf("expected URL and local path")
	}
	remote, local := fields[0], fields[1]
	// libsvn_wc/externals.c: -r position disambiguates legacy DIR URL.
	if strings.Contains(remote, "://") && strings.Contains(local, "://") {
		return ExternalDefinition{}, errctx.Wrap("parse svn:externals", svn.NewError(svn.ErrClientInvalidExternalsDescription, fmt.Sprintf("cannot use two absolute URLs ('%s' and '%s') in an external; one must be a path where an absolute or relative URL is checked out to", remote, local)))
	}
	legacy := revIndex == 1 || revIndex < 0 && strings.Contains(local, "://")
	if legacy {
		local, remote = remote, local
	}
	local, err = externalTarget(local)
	if err != nil {
		return ExternalDefinition{}, err
	}
	if legacy && strings.Contains(remote, "://") {
		return ExternalDefinition{Legacy: true, LocalPath: local, URL: remote, OperativeRevision: operative, PegRevision: operative}, nil
	}
	remote, peg, err := splitExternalPeg(remote)
	if err != nil {
		return ExternalDefinition{}, err
	}
	return ExternalDefinition{LocalPath: local, URL: remote, OperativeRevision: operative, PegRevision: peg}, nil
}

func externalRevisionOption(fields []string) ([]string, svn.Revision, int, error) {
	for index := 0; index < len(fields) && index < 2; index++ {
		value, ok := strings.CutPrefix(fields[index], "-r")
		if !ok {
			continue
		}
		next := index + 1
		if value == "" {
			if next >= len(fields) {
				return nil, svn.Revision{}, -1, fmt.Errorf("-r requires a revision")
			}
			value = fields[next]
			next++
		}
		rev, err := svn.ParseRevision(value)
		return append(fields[:index], fields[next:]...), rev, index, errctx.Wrap("parse external revision option", err)
	}
	return fields, svn.Revision{}, -1, nil
}

func externalTarget(local string) (string, error) {
	if strings.Contains(local, "://") {
		return "", errctx.Wrap("parse svn:externals", svn.NewError(svn.ErrClientInvalidExternalsDescription, fmt.Sprintf("cannot use a URL '%s' as the target directory for an external definition", local)))
	}
	if path.Clean(local) == "." && !strings.Contains(local, "..") {
		local = ""
	}
	if local == "" || path.IsAbs(local) || strings.Contains("/"+local+"/", "/../") {
		return "", errctx.Wrap("parse svn:externals", svn.NewError(svn.ErrClientInvalidExternalsDescription, fmt.Sprintf("target '%s' is an absolute path or involves '..'", local)))
	}
	local = path.Clean(local)
	for _, part := range strings.Split(local, "/") {
		if !validCopyName(part) {
			return "", fmt.Errorf("invalid local path %q", local)
		}
	}
	return local, nil
}

func splitExternalFields(line string) ([]string, error) {
	var fields []string
	var field strings.Builder
	var quote rune
	escaped := false
	flush := func() {
		if field.Len() != 0 {
			fields = append(fields, field.String())
			field.Reset()
		}
	}
	for _, character := range line {
		switch {
		case escaped:
			field.WriteRune(character)
			escaped = false
		case character == '\\':
			escaped = true
		case quote != 0 && character == quote:
			quote = 0
		case quote != 0:
			field.WriteRune(character)
		case field.Len() == 0 && (character == '\'' || character == '"'):
			quote = character
		case unicode.IsSpace(character):
			flush()
		default:
			field.WriteRune(character)
		}
	}
	if escaped || quote != 0 {
		return nil, fmt.Errorf("unterminated quote or escape")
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

// External is a registered external whose local paths are relative to the working copy root.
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
}

// Externals returns registrations in working copy path order.
func (database *Database) Externals(ctx context.Context) ([]External, error) {
	rows, err := database.sql.QueryContext(ctx, `SELECT local_relpath, parent_relpath, COALESCE(repos_id, 0),
		presence, kind, def_local_relpath, def_repos_relpath,
		COALESCE(def_operational_revision, ''), COALESCE(def_revision, '')
		FROM EXTERNALS WHERE wc_id = ? ORDER BY local_relpath`, database.wcID)
	if err != nil {
		return nil, errctx.Wrap("query external registrations", err)
	}
	defer func() { _ = rows.Close() }()
	var result []External
	for rows.Next() {
		var external External
		var kind string
		var operative, peg string
		if err = rows.Scan(&external.LocalPath, &external.ParentPath, &external.RepositoryID, &external.Presence, &kind, &external.DefinitionPath, &external.DefinitionReposPath, &operative, &peg); err != nil {
			return nil, errctx.Wrap("read external registration", err)
		}
		external.Operative, external.OperativeRevision, err = storedExternalRevision(operative)
		if err != nil {
			return nil, fmt.Errorf("%w: external operative revision: %w", svn.ErrWCCorrupt, err)
		}
		external.Peg, external.PegRevision, err = storedExternalRevision(peg)
		if err != nil {
			return nil, fmt.Errorf("%w: external peg revision: %w", svn.ErrWCCorrupt, err)
		}
		external.Kind, err = svn.ParseNodeKind(kind)
		if err != nil {
			return nil, fmt.Errorf("%w: external kind: %w", svn.ErrWCCorrupt, err)
		}
		result = append(result, external)
	}
	return result, errctx.Wrap("iterate external registrations", rows.Err())
}

func storedExternalRevision(value string) (svn.Revision, svn.Revnum, error) {
	if value == "" {
		return svn.Revision{}, svn.InvalidRevnum, nil
	}
	rev, err := svn.ParseRevision(value)
	if err != nil {
		return svn.Revision{}, svn.InvalidRevnum, errctx.Wrap("parse stored external revision", err)
	}
	if rev.Kind == svn.RevisionNumber {
		return rev, rev.Number, nil
	}
	return rev, svn.InvalidRevnum, nil
}

// ExternalPath rejects paths through symlinks and working copy metadata.
func (database *Database) ExternalPath(local string) (string, error) {
	name := database.wcRoot
	for _, part := range strings.Split(local, "/") {
		if !validCopyName(part) {
			return "", svn.ErrBadFilename
		}
		name = filepath.Join(name, part)
		stat, err := os.Lstat(name)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", errctx.Wrap("inspect external path component", err)
		}
		if err == nil && stat.Mode()&os.ModeSymlink != 0 {
			return "", svn.ErrWCObstructedUpdate
		}
	}
	return name, nil
}

// RemoveDirectoryExternal detaches a clean nested WC, leaving unversioned
// files and independently registered child externals in place.
func RemoveDirectoryExternal(ctx context.Context, targetPath string) error {
	for _, dir := range []string{targetPath, filepath.Join(targetPath, ".svn")} {
		st, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) || err == nil && !st.IsDir() {
			return svn.ErrWCObstructedUpdate
		}
		if err != nil {
			return errctx.Wrap("inspect directory external", err)
		}
	}
	nested, err := Open(ctx, targetPath, Options{})
	if err != nil {
		return err
	}
	if nested.RootPath() != targetPath {
		_ = nested.Close()
		return svn.ErrWCObstructedUpdate
	}
	paths, err := nested.cleanExternalPaths(ctx, targetPath)
	closeErr := nested.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return removeExternalPaths(targetPath, paths)
}

func removeExternalPaths(targetPath string, paths []*Status) error {
	for i := len(paths) - 1; i >= 0; i-- {
		s := paths[i]
		if s.Kind == svn.NodeDir {
			if s.Path != targetPath {
				_ = removeDirectory(s.Path, false)
			}
		} else if err := removeFile(s.Path); err != nil {
			return err
		}
	}
	if err := os.RemoveAll(filepath.Join(targetPath, ".svn")); err != nil {
		return errctx.Wrap("remove external administrative directory", err)
	}
	return removeDirectory(targetPath, false)
}

func (database *Database) cleanExternalPaths(ctx context.Context, targetPath string) ([]*Status, error) {
	var paths []*Status
	err := database.Status(ctx, targetPath, StatusOptions{Depth: svn.DepthInfinity, Verbose: true}, func(s *Status) error {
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
		return fmt.Errorf("%w: %s has local modifications", svn.ErrClientModified, s.Path)
	})
	return paths, err
}

// RemoveExternal removes an external and its registration, protecting local edits unless forced for a file.
func (database *Database) RemoveExternal(ctx context.Context, external External, force bool) error {
	targetPath, err := database.ExternalPath(external.LocalPath)
	if err != nil {
		return err
	}
	_, statErr := os.Lstat(targetPath)
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return errctx.Wrap("inspect external before removal", statErr)
	}
	switch {
	case external.Kind == svn.NodeFile:
		remove, checkErr := database.canRemoveFileExternal(ctx, targetPath, errors.Is(statErr, os.ErrNotExist), force)
		if checkErr != nil || !remove {
			return checkErr
		}
		if _, err = database.sql.ExecContext(ctx, `DELETE FROM NODES WHERE wc_id=? AND local_relpath=? AND file_external=1`, database.wcID, external.LocalPath); err != nil {
			return errctx.Wrap("delete file external node", err)
		}
		if err = removeFile(targetPath); err != nil {
			return err
		}
	case statErr == nil:
		if err = RemoveDirectoryExternal(ctx, targetPath); err != nil {
			return err
		}
	}
	_, err = database.sql.ExecContext(ctx, `DELETE FROM EXTERNALS WHERE wc_id=? AND local_relpath=?`, database.wcID, external.LocalPath)
	return errctx.Wrap("delete external registration", err)
}

func (database *Database) canRemoveFileExternal(ctx context.Context, targetPath string, missing, force bool) (bool, error) {
	info, infoErr := database.Info(ctx, targetPath)
	if errors.Is(infoErr, svn.ErrWCPathNotFound) && missing {
		return false, nil
	}
	if infoErr != nil {
		return false, infoErr
	}
	if !info.FileExternal {
		if info.Presence == PresenceNotPresent {
			return false, nil
		}
		return false, svn.ErrWCObstructedUpdate
	}
	if !force {
		status, statusErr := database.statusForInfo(ctx, info)
		if statusErr != nil {
			return false, statusErr
		}
		if status.TextStatus == StatusModified || status.PropertyStatus == StatusModified || status.Conflicted {
			return false, fmt.Errorf("%w: modified file external %s", svn.ErrWCLeftLocalMod, targetPath)
		}
	}
	return true, nil
}
