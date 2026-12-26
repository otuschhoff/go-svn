package wc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/skel"
)

// PropertyLayer selects which version of a node's properties to read.
type PropertyLayer uint8

// PropertiesWorking includes local edits; PropertiesBase excludes them.
const (
	PropertiesWorking PropertyLayer = iota
	PropertiesBase
)

// InheritedProperties holds the properties supplied by one repository ancestor.
type InheritedProperties struct {
	RepositoryPath string
	Properties     svn.Props
}

// PropList returns a copy of the node's explicit properties at the requested layer.
func (database *Database) PropList(ctx context.Context, targetPath string, layer PropertyLayer) (svn.Props, error) {
	info, err := database.Info(ctx, targetPath)
	if err != nil {
		return nil, err
	}
	if layer == PropertiesBase {
		return info.BaseProperties.Clone(), nil
	}
	if info.absent() {
		return nil, svn.NewError(svn.ErrUnversionedResource, fmt.Sprintf("'%s' is not under version control", info.Path))
	}
	if info.Schedule == ScheduleDelete {
		return nil, svn.ErrUnversionedResource
	}
	return info.WorkingProperties.Clone(), nil
}

// PropGet returns a property value and reports whether the property is set.
func (database *Database) PropGet(ctx context.Context, targetPath, name string, layer PropertyLayer) ([]byte, bool, error) {
	properties, err := database.PropList(ctx, targetPath, layer)
	if err != nil {
		return nil, false, err
	}
	value, ok := properties[name]
	return append([]byte(nil), value...), ok, nil
}

// InheritedPropList reads the inherited properties cached for targetPath.
func (database *Database) InheritedPropList(ctx context.Context, targetPath string) ([]InheritedProperties, error) {
	relpath, err := database.localRelpath(targetPath)
	if err != nil {
		return nil, err
	}
	database.mu.Lock()
	if cached, ok := database.inherited[relpath]; ok {
		result := cloneInherited(cached)
		database.mu.Unlock()
		return result, nil
	}
	database.mu.Unlock()
	var data []byte
	err = database.sql.QueryRowContext(ctx, `SELECT inherited_props FROM NODES_CURRENT WHERE wc_id = ? AND local_relpath = ?`, database.wcID, relpath).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, svn.NewError(svn.ErrWCPathNotFound, targetPath)
	}
	if err != nil {
		return nil, sqlTargetError("read inherited properties for", relpath, err)
	}
	result, err := decodeInheritedProperties(data)
	if err != nil {
		return nil, err
	}
	database.mu.Lock()
	database.inherited[relpath] = cloneInherited(result)
	database.mu.Unlock()
	return result, nil
}

// CacheInheritedProps stores the repository ancestors above a WC boundary.
func (database *Database) CacheInheritedProps(ctx context.Context, targetPath string, items []ra.InheritedProps) error {
	rel, err := database.localRelpath(targetPath)
	if err != nil {
		return err
	}
	list := skel.NewList()
	for _, item := range items {
		list.Children = append(list.Children, skel.NewString(strings.TrimPrefix(item.Path, "/")), skel.PropsToProplist(item.Props))
	}
	data, err := list.MarshalBinary()
	if err != nil {
		return err
	}
	if _, err = database.sql.ExecContext(ctx, `UPDATE NODES SET inherited_props=? WHERE wc_id=? AND local_relpath=? AND op_depth=0`, data, database.wcID, rel); err != nil {
		return sqlTargetError("cache inherited properties for", rel, err)
	}
	database.mu.Lock()
	delete(database.inherited, rel)
	database.mu.Unlock()
	return nil
}

func decodeInheritedProperties(data []byte) ([]InheritedProperties, error) {
	if len(data) == 0 {
		return nil, nil
	}
	parsed, err := skel.Parse(data)
	if err != nil {
		return nil, svn.Wrap(svn.ErrWCCorrupt, fmt.Sprintf("%s: inherited properties skeleton: %s", svn.ErrWCCorrupt, err), err)
	}
	if !parsed.IsList() {
		return nil, svn.NewError(svn.ErrWCCorrupt, "inherited properties are not a list")
	}
	if len(parsed.Children)%2 != 0 {
		return nil, svn.NewError(svn.ErrWCCorrupt, "invalid inherited property list")
	}
	result := make([]InheritedProperties, 0, len(parsed.Children)/2)
	for index := 0; index < len(parsed.Children); index += 2 {
		if !parsed.Children[index].IsAtom() {
			return nil, svn.NewError(svn.ErrWCCorrupt, "invalid inherited property path")
		}
		properties, err := skel.ProplistToProps(parsed.Children[index+1])
		if err != nil {
			return nil, svn.Wrap(svn.ErrWCCorrupt, fmt.Sprintf("%s: inherited property entry: %s", svn.ErrWCCorrupt, err), err)
		}
		result = append(result, InheritedProperties{RepositoryPath: string(parsed.Children[index].Atom), Properties: properties})
	}
	return result, nil
}

func cloneInherited(source []InheritedProperties) []InheritedProperties {
	result := make([]InheritedProperties, len(source))
	for index, item := range source {
		result[index] = InheritedProperties{RepositoryPath: item.RepositoryPath, Properties: item.Properties.Clone()}
	}
	return result
}

func (database *Database) propWalk(ctx context.Context, targetPath string, depth svn.Depth, layer PropertyLayer, callback func(string, svn.Props) error) error {
	relpath, err := database.localRelpath(targetPath)
	if err != nil {
		return err
	}
	paths, err := database.versionedPaths(ctx, relpath, depth)
	if err != nil {
		return err
	}
	for _, name := range paths {
		properties, err := database.PropList(ctx, filepath.Join(database.wcRoot, filepath.FromSlash(name)), layer)
		if errors.Is(err, svn.ErrUnversionedResource) {
			continue
		}
		if err != nil {
			return err
		}
		if err := callback(name, properties); err != nil {
			return err
		}
	}
	return nil
}

// WalkProperties visits versioned paths and their properties using working-copy-relative names.
func (database *Database) WalkProperties(ctx context.Context, targetPath string, depth svn.Depth, layer PropertyLayer, callback func(string, svn.Props) error) error {
	return database.propWalk(ctx, targetPath, depth, layer, callback)
}
