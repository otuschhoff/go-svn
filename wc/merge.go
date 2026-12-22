package wc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/skel"
)

// RecordPropertyConflict records conflicting property values relative to the working copy base.
func (database *Database) RecordPropertyConflict(ctx context.Context, targetPath string, propertyNames []string, mine, theirs svn.Props) error {
	return database.RecordPropertyMergeConflict(ctx, targetPath, propertyNames, nil, mine, theirs)
}

// RecordPropertyMergeConflict keeps the incoming left side distinct from WC BASE.
func (database *Database) RecordPropertyMergeConflict(ctx context.Context, targetPath string, propertyNames []string, original, mine, theirs svn.Props) error {
	return database.RecordPropertyConflictWithSources(ctx, targetPath, propertyNames, original, mine, theirs, ConflictVersion{}, ConflictVersion{})
}

// RecordPropertyConflictWithSources writes a reject file and records both merge endpoints.
func (database *Database) RecordPropertyConflictWithSources(ctx context.Context, targetPath string, propertyNames []string, original, mine, theirs svn.Props, left, right ConflictVersion) error {
	info, err := database.Info(ctx, targetPath)
	if err != nil {
		return err
	}
	if original == nil {
		original = info.BaseProperties
	}
	names := make(svn.Props)
	keys := skel.NewList()
	for _, name := range propertyNames {
		names[name] = nil
		keys.Children = append(keys.Children, skel.NewString(name))
	}
	reject := propertyRejectContents(names, info.BaseProperties, original, mine, theirs)
	return database.recordMergeMarkers(ctx, info, left, right, "prop", []string{filepath.Base(info.Path) + ".prej"}, [][]byte{reject}, keys, skel.PropsToProplist(original), skel.PropsToProplist(mine), skel.PropsToProplist(theirs))
}

// libsvn_wc/conflicts.c:345-496. Markers are WC-relative, never overwrite
// an unrelated file or follow an existing symlink at a suggested name.
func (database *Database) recordMergeMarkers(ctx context.Context, info *Info, left, right ConflictVersion, kind string, names []string, contents [][]byte, details ...*skel.Node) (err error) {
	if len(names) != len(contents) {
		return svn.NewError(svn.ErrIncorrectParams, "conflict marker names and contents length mismatch")
	}
	if left.Root == "" {
		left.Root, left.UUID, left.Path, left.Kind = info.RepositoryRoot, info.RepositoryUUID, info.RepositoryPath, info.Kind
		right.Root, right.UUID, right.Path, right.Kind = left.Root, left.UUID, left.Path, left.Kind
		if right.Revision == 0 && left.Revision == 0 {
			left.Revision, right.Revision = info.Revision, info.Revision
		}
	}
	var created []string
	defer func() {
		if err != nil {
			for _, name := range created {
				_ = os.Remove(name)
			}
		}
	}()
	markers, err := database.writeMergeMarkers(info, names, contents, &created)
	if err != nil {
		return err
	}
	conflict := conflictSkeleton("merge", left, right)
	if info.Conflict != nil && info.Conflict.Data != nil {
		conflict = info.Conflict.Data
	}
	record := skel.NewList(skel.NewString(kind), markers)
	record.Children = append(record.Children, details...)
	return database.storeConflict(ctx, info.RelativePath, conflict, record)
}

func (database *Database) writeMergeMarkers(info *Info, names []string, contents [][]byte, created *[]string) (*skel.Node, error) {
	markers := skel.NewList()
	dir := filepath.Dir(info.Path)
	if info.Kind == svn.NodeDir {
		dir = info.Path
	}
	for i, data := range contents {
		name := names[i]
		if i == 0 && info.Kind == svn.NodeDir && name != "" {
			name = "dir_conflicts.prej"
		}
		if name == "" {
			markers.Children = append(markers.Children, skel.NewList())
			continue
		}
		f, err := createMergeMarker(filepath.Join(dir, name))
		if err != nil {
			return nil, err
		}
		*created = append(*created, f.Name())
		_, writeErr := f.Write(data)
		closeErr := f.Close()
		if writeErr != nil {
			return nil, fmt.Errorf("write merge marker: %w", writeErr)
		}
		if closeErr != nil {
			return nil, fmt.Errorf("close merge marker: %w", closeErr)
		}
		rel, err := database.localRelpath(f.Name())
		if err != nil {
			return nil, err
		}
		markers.Children = append(markers.Children, skel.NewString(rel))
	}
	return markers, nil
}

func createMergeMarker(candidate string) (*os.File, error) {
	name := candidate
	for n := 1; ; n++ {
		f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, workingFileMode) //nolint:gosec // Working-copy conflict markers respect the user umask.
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("create merge marker: %w", err)
		}
		name = candidate + "." + strconv.Itoa(n)
	}
}

// ConflictVersion identifies one repository endpoint of a merge conflict.
type ConflictVersion struct {
	Root, UUID, Path string
	Revision         svn.Revnum
	Kind             svn.NodeKind
}

// RecordMergeTreeConflict stores both source locations, not the WC target's
// location (libsvn_wc/conflicts.c:conflict__prepend_location).
func (database *Database) RecordMergeTreeConflict(ctx context.Context, targetPath, reason, action string, left, right ConflictVersion) error {
	relpath, err := database.localRelpath(targetPath)
	if err != nil {
		return err
	}
	return database.storeConflict(ctx, relpath, conflictSkeleton("merge", left, right), skel.NewList(skel.NewString("tree"), skel.NewList(), skel.NewString(reason), skel.NewString(action)))
}

func conflictSkeleton(operation string, left, right ConflictVersion) *skel.Node {
	version := func(v ConflictVersion) *skel.Node {
		return skel.NewList(skel.NewString("subversion"), skel.NewString(v.Root), skel.NewString(v.UUID),
			skel.NewString(v.Path), skel.NewString(strconv.FormatInt(int64(v.Revision), 10)), skel.NewString(v.Kind.String()))
	}
	header := skel.NewList(skel.NewString(operation), skel.NewList(version(left), version(right)))
	return skel.NewList(header, skel.NewList())
}

// RecordTreeConflict records a tree conflict for an update to revision.
func (database *Database) RecordTreeConflict(ctx context.Context, targetPath string, kind svn.NodeKind, reason, action string, revision svn.Revnum) error {
	root, err := database.Info(ctx, database.wcRoot)
	if err != nil {
		return err
	}
	editor := &updateEditor{database: database, repositoryBase: root.RepositoryPath, target: revision}
	relpath, err := database.localRelpath(targetPath)
	if err != nil {
		return err
	}
	return database.recordTreeConflict(ctx, editor, relpath, kind, reason, action)
}

// ConflictExtension returns the configured extension to repeat after a marker label.
func (database *Database) ConflictExtension(name string) string {
	if database.callbacks == nil || database.callbacks.Config == nil {
		return ""
	}
	ext := filepath.Ext(name)
	for _, pattern := range database.callbacks.Config.GetList("miscellany", "preserved-conflict-file-exts", nil) {
		if match, _ := filepath.Match(pattern, strings.TrimPrefix(ext, ".")); match {
			return ext
		}
	}
	return ""
}

// RecordTextConflict records the working text and the two incoming revisions of a text conflict.
func (database *Database) RecordTextConflict(ctx context.Context, targetPath string, base, mine, theirs []byte, start, end svn.Revnum) error {
	return database.RecordTextConflictWithSources(ctx, targetPath, base, mine, theirs, ConflictVersion{Revision: start}, ConflictVersion{Revision: end})
}

// RecordTextConflictWithSources writes conflict markers and records their merge endpoints.
func (database *Database) RecordTextConflictWithSources(ctx context.Context, targetPath string, base, mine, theirs []byte, left, right ConflictVersion) error {
	start, end := left.Revision, right.Revision
	info, err := database.Info(ctx, targetPath)
	if err != nil {
		return err
	}
	baseName := filepath.Base(targetPath)
	ext := database.ConflictExtension(baseName)
	oldMarker := baseName + ".merge-left.r" + strconv.FormatInt(int64(start), 10) + ext
	mineMarker := baseName + ".working" + ext
	if props.IsBinaryMIMEType(string(info.WorkingProperties[props.MIMEType])) {
		mineMarker = ""
	}
	newMarker := baseName + ".merge-right.r" + strconv.FormatInt(int64(end), 10) + ext
	return database.recordMergeMarkers(ctx, info, left, right, "text", []string{oldMarker, mineMarker, newMarker}, [][]byte{base, mine, theirs})
}
