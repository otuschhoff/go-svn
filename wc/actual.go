package wc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/skel"
)

// WC-NG ACTUAL_NODE conflict_data skeleton tags (libsvn_wc/conflicts.c).
const (
	conflictSchemeSVN = "subversion"
	conflictKindText  = "text"
	conflictKindProp  = "prop"
	conflictKindTree  = "tree"
)

// Conflict describes the text, property and tree conflicts recorded for one node.
type Conflict struct {
	Data             *skel.Node
	OldPath          string
	NewPath          string
	WorkingPath      string
	PropertyPath     string
	PropertyNames    []string
	propertyBase     svn.Props
	propertyIncoming svn.Props
	Text             bool
	Property         bool
	Tree             bool
	Operation        string
	Left, Right      ConflictVersion
	TreeReason       string
	TreeAction       string
}

type actualRow struct {
	properties []byte
	changelist string
	conflict   *Conflict
}

func nodeRecordError(operation, relpath string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return fmt.Errorf("%s %q: %w", operation, relpath, err)
}

func (database *Database) readActual(ctx context.Context, relpath string) (*actualRow, error) {
	prepared, err := database.prepare(ctx, stmtActual) //nolint:sqlclosecheck // statement cached in Database.statements
	if err != nil {
		return nil, err
	}
	var properties, conflictData []byte
	var oldPath, newPath, workingPath, propertyPath, changelist, treeData sql.NullString
	err = prepared.QueryRowContext(ctx, database.wcID, relpath).Scan(
		&properties, &oldPath, &newPath, &workingPath, &propertyPath, &changelist, &treeData, &conflictData,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, nodeRecordError("read actual node", relpath, err)
	}
	return decodeActualColumns(properties, oldPath, newPath, workingPath, propertyPath, changelist, treeData, conflictData)
}

func decodeActualColumns(properties []byte, oldPath, newPath, workingPath, propertyPath, changelist, treeData sql.NullString, conflictData []byte) (*actualRow, error) {
	actual := &actualRow{properties: properties, changelist: changelist.String}
	if !oldPath.Valid && !newPath.Valid && !workingPath.Valid && !propertyPath.Valid && !treeData.Valid && len(conflictData) == 0 {
		return actual, nil
	}
	conflict := &Conflict{OldPath: oldPath.String, NewPath: newPath.String, WorkingPath: workingPath.String, PropertyPath: propertyPath.String, Tree: treeData.Valid}
	actual.conflict = conflict
	if len(conflictData) == 0 {
		return actual, nil
	}
	parsed, err := skel.Parse(conflictData)
	if err != nil {
		return nil, svn.Wrap(svn.ErrWCCorrupt, "conflict skeleton: "+err.Error(), err)
	}
	conflict.Data = parsed
	decodeConflictRecords(parsed, conflict)
	if len(parsed.Children) == 2 && parsed.Children[0] != nil {
		header := parsed.Children[0].Children
		if len(header) == 2 && header[1] != nil && len(header[1].Children) == 2 {
			conflict.Operation = skelAtom(header[0])
			conflict.Left = conflictVersion(header[1].Children[0])
			conflict.Right = conflictVersion(header[1].Children[1])
		}
	}
	return actual, nil
}

// skelAtom returns node's atom string, or "" when node is nil or a list.
func skelAtom(node *skel.Node) string {
	if node == nil || !node.IsAtom() {
		return ""
	}
	return string(node.Atom)
}

func conflictVersion(node *skel.Node) ConflictVersion {
	if node == nil {
		return ConflictVersion{}
	}
	fields := node.Children
	if len(fields) < 6 || skelAtom(fields[0]) != conflictSchemeSVN {
		return ConflictVersion{}
	}
	rev, err := strconv.ParseInt(skelAtom(fields[4]), 10, 64)
	if err != nil {
		return ConflictVersion{}
	}
	kind, _ := svn.ParseNodeKind(skelAtom(fields[len(fields)-1]))
	return ConflictVersion{Root: skelAtom(fields[1]), UUID: skelAtom(fields[2]), Path: skelAtom(fields[3]), Revision: svn.Revnum(rev), Kind: kind}
}

func decodeConflictRecords(node *skel.Node, conflict *Conflict) {
	if node == nil || !node.IsList() {
		return
	}
	if len(node.Children) == 0 || node.Children[0] == nil || !node.Children[0].IsAtom() {
		for _, child := range node.Children {
			decodeConflictRecords(child, conflict)
		}
		return
	}
	// Marker paths and property lists are data, not nested conflict records.
	switch string(node.Children[0].Atom) {
	case conflictKindText:
		conflict.Text = true
		if len(node.Children) > 1 && node.Children[1] != nil && node.Children[1].IsList() && len(node.Children[1].Children) >= 3 {
			markers := node.Children[1].Children
			conflict.OldPath = skelAtom(markers[0])
			conflict.WorkingPath = skelAtom(markers[1])
			conflict.NewPath = skelAtom(markers[2])
		}
	case conflictKindProp:
		decodePropertyConflict(node.Children, conflict)
	case conflictKindTree:
		conflict.Tree = true
		if len(node.Children) >= 4 {
			conflict.TreeReason = skelAtom(node.Children[2])
			conflict.TreeAction = skelAtom(node.Children[3])
		}
	}
}

func decodePropertyConflict(fields []*skel.Node, conflict *Conflict) {
	conflict.Property = true
	if len(fields) >= 6 && skel.IsValidProplist(fields[3]) && skel.IsValidProplist(fields[5]) {
		conflict.propertyBase, _ = skel.ProplistToProps(fields[3])
		conflict.propertyIncoming, _ = skel.ProplistToProps(fields[5])
	}
	if len(fields) > 2 && fields[2] != nil && fields[2].IsList() {
		names := fields[2].Children
		conflict.PropertyNames = slices.Grow(conflict.PropertyNames, len(names))
		for _, name := range names {
			conflict.PropertyNames = append(conflict.PropertyNames, skelAtom(name))
		}
	}
	if len(fields) > 1 && fields[1] != nil && fields[1].IsList() && len(fields[1].Children) > 0 {
		conflict.PropertyPath = skelAtom(fields[1].Children[0])
	}
}

func parseProperties(data []byte) (svn.Props, error) {
	if len(data) == 0 {
		return make(svn.Props), nil
	}
	parsed, err := skel.Parse(data)
	if err != nil {
		return nil, svn.Wrap(svn.ErrWCCorrupt, "properties skeleton: "+err.Error(), err)
	}
	properties, err := skel.ProplistToProps(parsed)
	if err != nil {
		return nil, svn.Wrap(svn.ErrWCCorrupt, "properties skeleton: "+err.Error(), err)
	}
	return properties, nil
}
