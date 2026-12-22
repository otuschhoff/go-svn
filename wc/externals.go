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

	"github.com/otuschhoff/go-svn/svn"
)

type ExternalDefinition struct {
	Legacy            bool
	LocalPath         string
	URL               string
	OperativeRevision svn.Revision
	PegRevision       svn.Revision
}

func (database *Database) InstallFileExternal(ctx context.Context, targetPath, repositoryRoot, repositoryUUID, repositoryPath string, revision svn.Revnum, properties svn.Props, contents []byte, changedRevision svn.Revnum, changedDate time.Time, changedAuthor string, force bool) error {
	relpath, err := database.localRelpath(targetPath)
	if err != nil {
		return err
	}
	var modified *Info
	if info, err := database.Info(ctx, targetPath); err == nil {
		if !info.FileExternal {
			return fmt.Errorf("%w: The file external '%s' cannot overwrite a versioned node", svn.ErrWCObstructedUpdate, targetPath)
		}
		st, statusForInfoErr := database.statusForInfo(ctx, info)
		if statusForInfoErr != nil {
			return statusForInfoErr
		}
		if st.PropertyStatus == StatusModified || st.Conflicted {
			return svn.ErrWCLeftLocalMod
		}
		if st.TextStatus == StatusModified {
			if info.Checksum == nil || repositoryUUID != database.RepositoryUUID() || info.RepositoryUUID != repositoryUUID || !propsEqual(info.BaseProperties, properties) || len(properties["svn:special"]) != 0 {
				return svn.ErrWCLeftLocalMod
			}
			modified = info
		}
	} else if !errors.Is(err, svn.ErrWCPathNotFound) {
		return err
	} else if _, err := os.Lstat(targetPath); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return err
		}
		return svn.NewError(svn.ErrWCPathFound, fmt.Sprintf("The file external '%s' can not be created because the node exists.", targetPath))
	}
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
		return err
	}
	sha1Checksum, err := database.installPristineBytes(ctx, contents)
	if err != nil {
		return err
	}
	if _, err := database.sql.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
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
	parent := path.Dir(relpath)
	if parent == "." {
		parent = ""
	}
	changedMicros := int64(0)
	if !changedDate.IsZero() {
		changedMicros = changedDate.UnixMicro()
	}
	if _, err := database.sql.ExecContext(ctx, `INSERT OR IGNORE INTO REPOSITORY (root, uuid) VALUES (?, ?)`, strings.TrimSuffix(repositoryRoot, "/"), repositoryUUID); err != nil {
		return err
	}
	var repositoryID int64
	if err := database.sql.QueryRowContext(ctx, `SELECT id FROM REPOSITORY WHERE root=?`, strings.TrimSuffix(repositoryRoot, "/")).Scan(&repositoryID); err != nil {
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
		repositoryID, strings.TrimPrefix(repositoryPath, "/"), revision, propertyBytes(properties), sha1Checksum.Serialize(),
		changedRevision, changedMicros, changedAuthor)
	if err != nil {
		return err
	}
	if _, err := database.sql.ExecContext(ctx, `UPDATE EXTERNALS SET kind='file', repos_id=? WHERE wc_id=? AND local_relpath=?`, repositoryID, database.wcID, relpath); err != nil {
		return err
	}
	if modified == nil || source != "" {
		if _, err := database.Enqueue(ctx, FileInstallWork(relpath, false, source == "", source)); err != nil {
			return err
		}
		if source != "" {
			if _, err := database.Enqueue(ctx, FileRemoveWork(source)); err != nil {
				return err
			}
		}
	}
	if _, err := database.sql.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	committed = true
	return database.RunWorkQueue(ctx)
}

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
					return nil, svn.NewError(svn.ErrClientInvalidExternalsDescription, fmt.Sprintf("Invalid svn:externals property on '%s': %v", defining, err))
				}
				return nil, svn.NewError(svn.ErrClientInvalidExternalsDescription, fmt.Sprintf("Error parsing svn:externals property on '%s': '%s'", defining, line))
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
	var operative svn.Revision
	revIndex := -1
	for index := 0; index < len(fields) && index < 2; index++ {
		if fields[index] == "-r" {
			if index+1 >= len(fields) {
				return ExternalDefinition{}, fmt.Errorf("-r requires a revision")
			}
			revIndex = index
			operative, err = svn.ParseRevision(fields[index+1])
			fields = append(fields[:index], fields[index+2:]...)
			break
		}
		if strings.HasPrefix(fields[index], "-r") && len(fields[index]) > 2 {
			revIndex = index
			operative, err = svn.ParseRevision(fields[index][2:])
			fields = append(fields[:index], fields[index+1:]...)
			break
		}
	}
	if err != nil {
		return ExternalDefinition{}, err
	}
	if len(fields) != 2 {
		return ExternalDefinition{}, fmt.Errorf("expected URL and local path")
	}
	remote, local := fields[0], fields[1]
	// libsvn_wc/externals.c: -r position disambiguates legacy DIR URL.
	if strings.Contains(remote, "://") && strings.Contains(local, "://") {
		return ExternalDefinition{}, svn.NewError(svn.ErrClientInvalidExternalsDescription, fmt.Sprintf("cannot use two absolute URLs ('%s' and '%s') in an external; one must be a path where an absolute or relative URL is checked out to", remote, local))
	}
	legacy := revIndex == 1 || revIndex < 0 && strings.Contains(local, "://")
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
	for _, part := range strings.Split(local, "/") {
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
	return ExternalDefinition{LocalPath: local, URL: remote, OperativeRevision: operative, PegRevision: peg}, nil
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
		if escaped {
			field.WriteRune(character)
			escaped = false
			continue
		}
		if character == '\\' {
			escaped = true
			continue
		}
		if quote != 0 {
			if character == quote {
				quote = 0
			} else {
				field.WriteRune(character)
			}
			continue
		}
		if field.Len() == 0 && (character == '\'' || character == '"') {
			quote = character
			continue
		}
		if unicode.IsSpace(character) {
			flush()
			continue
		}
		field.WriteRune(character)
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

func (database *Database) Externals(ctx context.Context) ([]External, error) {
	rows, err := database.sql.QueryContext(ctx, `SELECT local_relpath, parent_relpath, COALESCE(repos_id, 0),
		presence, kind, def_local_relpath, def_repos_relpath,
		COALESCE(def_operational_revision, ''), COALESCE(def_revision, '')
		FROM EXTERNALS WHERE wc_id = ? ORDER BY local_relpath`, database.wcID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var result []External
	for rows.Next() {
		var external External
		var kind string
		var operative, peg string
		if err := rows.Scan(&external.LocalPath, &external.ParentPath, &external.RepositoryID, &external.Presence, &kind, &external.DefinitionPath, &external.DefinitionReposPath, &operative, &peg); err != nil {
			return nil, err
		}
		if operative != "" {
			external.Operative, err = svn.ParseRevision(operative)
			if err != nil {
				return nil, fmt.Errorf("%w: external operative revision: %w", svn.ErrWCCorrupt, err)
			}
			if external.Operative.Kind == svn.RevisionNumber {
				external.OperativeRevision = external.Operative.Number
			} else {
				external.OperativeRevision = svn.InvalidRevnum
			}
		} else {
			external.OperativeRevision = svn.InvalidRevnum
		}
		if peg != "" {
			external.Peg, err = svn.ParseRevision(peg)
			if err != nil {
				return nil, fmt.Errorf("%w: external peg revision: %w", svn.ErrWCCorrupt, err)
			}
			if external.Peg.Kind == svn.RevisionNumber {
				external.PegRevision = external.Peg.Number
			} else {
				external.PegRevision = svn.InvalidRevnum
			}
		} else {
			external.PegRevision = svn.InvalidRevnum
		}
		external.Kind, err = svn.ParseNodeKind(kind)
		if err != nil {
			return nil, fmt.Errorf("%w: external kind: %w", svn.ErrWCCorrupt, err)
		}
		result = append(result, external)
	}
	return result, rows.Err()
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
			return "", err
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
			return err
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
	var paths []*Status
	err = nested.Status(ctx, targetPath, StatusOptions{Depth: svn.DepthInfinity, Verbose: true}, func(s *Status) error {
		switch s.NodeStatus {
		case StatusUnversioned, StatusIgnored, StatusExternal:
			return nil
		case StatusNormal, StatusMissing:
			if !s.Conflicted && !s.Switched && s.TextStatus != StatusModified && s.PropertyStatus != StatusModified {
				paths = append(paths, s)
				return nil
			}
		}
		return fmt.Errorf("%w: %s has local modifications", svn.ErrClientModified, s.Path)
	})
	closeErr := nested.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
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
		return err
	}
	return removeDirectory(targetPath, false)
}

func (database *Database) RemoveExternal(ctx context.Context, external External, force bool) error {
	targetPath, err := database.ExternalPath(external.LocalPath)
	if err != nil {
		return err
	}
	_, statErr := os.Lstat(targetPath)
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}
	if external.Kind == svn.NodeFile {
		info, infoErr := database.Info(ctx, targetPath)
		if errors.Is(infoErr, svn.ErrWCPathNotFound) && errors.Is(statErr, os.ErrNotExist) {
			return nil
		}
		if infoErr != nil {
			return infoErr
		}
		if !info.FileExternal {
			if info.Presence == PresenceNotPresent {
				return nil
			}
			return svn.ErrWCObstructedUpdate
		}
		if !force {
			status, statusErr := database.statusForInfo(ctx, info)
			if statusErr != nil {
				return statusErr
			}
			if status.TextStatus == StatusModified || status.PropertyStatus == StatusModified || status.Conflicted {
				return fmt.Errorf("%w: modified file external %s", svn.ErrWCLeftLocalMod, targetPath)
			}
		}
		if _, err := database.sql.ExecContext(ctx, `DELETE FROM NODES WHERE wc_id=? AND local_relpath=? AND file_external=1`, database.wcID, external.LocalPath); err != nil {
			return err
		}
		if err := removeFile(targetPath); err != nil {
			return err
		}
	} else if statErr == nil {
		if removeDirectoryExternalErr := RemoveDirectoryExternal(ctx, targetPath); removeDirectoryExternalErr != nil {
			return removeDirectoryExternalErr
		}
	}
	_, err = database.sql.ExecContext(ctx, `DELETE FROM EXTERNALS WHERE wc_id=? AND local_relpath=?`, database.wcID, external.LocalPath)
	return err
}
