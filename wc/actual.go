package wc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"

	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/skel"
)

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
		return nil, err
	}
	return decodeActualColumns(properties, oldPath, newPath, workingPath, propertyPath, changelist, treeData, conflictData)
}

func decodeActualColumns(properties []byte, oldPath, newPath, workingPath, propertyPath, changelist, treeData sql.NullString, conflictData []byte) (*actualRow, error) {
	actual := &actualRow{properties: properties, changelist: changelist.String}
	if oldPath.Valid || newPath.Valid || workingPath.Valid || propertyPath.Valid || treeData.Valid || len(conflictData) != 0 {
		conflict := &Conflict{OldPath: oldPath.String, NewPath: newPath.String, WorkingPath: workingPath.String, PropertyPath: propertyPath.String, Tree: treeData.Valid}
		if len(conflictData) != 0 {
			parsed, err := skel.Parse(conflictData)
			if err != nil {
				return nil, fmt.Errorf("%w: conflict skeleton: %w", svn.ErrWCCorrupt, err)
			}
			conflict.Data = parsed
			decodeConflictRecords(parsed, conflict)
			if len(parsed.Children) == 2 {
				header := parsed.Children[0].Children
				if len(header) == 2 && len(header[1].Children) == 2 {
					conflict.Operation = string(header[0].Atom)
					conflict.Left = conflictVersion(header[1].Children[0])
					conflict.Right = conflictVersion(header[1].Children[1])
				}
			}
		}
		actual.conflict = conflict
	}
	return actual, nil
}

func conflictVersion(node *skel.Node) ConflictVersion {
	fields := node.Children
	if len(fields) < 6 || string(fields[0].Atom) != "subversion" {
		return ConflictVersion{}
	}
	rev, err := strconv.ParseInt(string(fields[4].Atom), 10, 64)
	if err != nil {
		return ConflictVersion{}
	}
	kind, _ := svn.ParseNodeKind(string(fields[len(fields)-1].Atom))
	return ConflictVersion{Root: string(fields[1].Atom), UUID: string(fields[2].Atom), Path: string(fields[3].Atom), Revision: svn.Revnum(rev), Kind: kind}
}

func decodeConflictRecords(node *skel.Node, conflict *Conflict) {
	if node == nil || !node.IsList() {
		return
	}
	if len(node.Children) > 0 && node.Children[0].IsAtom() {
		switch string(node.Children[0].Atom) {
		case "text":
			conflict.Text = true
			if len(node.Children) > 1 && node.Children[1].IsList() && len(node.Children[1].Children) >= 3 {
				markers := node.Children[1].Children
				conflict.OldPath = string(markers[0].Atom)
				conflict.WorkingPath = string(markers[1].Atom)
				conflict.NewPath = string(markers[2].Atom)
			}
		case "prop":
			conflict.Property = true
			if len(node.Children) >= 6 {
				if skel.IsValidProplist(node.Children[3]) && skel.IsValidProplist(node.Children[5]) {
					conflict.propertyBase, _ = skel.ProplistToProps(node.Children[3])
					conflict.propertyIncoming, _ = skel.ProplistToProps(node.Children[5])
				}
			}
			if len(node.Children) > 2 {
				for _, name := range node.Children[2].Children {
					conflict.PropertyNames = append(conflict.PropertyNames, string(name.Atom))
				}
			}
			if len(node.Children) > 1 && node.Children[1].IsList() && len(node.Children[1].Children) > 0 {
				conflict.PropertyPath = string(node.Children[1].Children[0].Atom)
			}
		case "tree":
			conflict.Tree = true
			if len(node.Children) >= 4 {
				conflict.TreeReason = string(node.Children[2].Atom)
				conflict.TreeAction = string(node.Children[3].Atom)
			}
		}
		// Marker paths and property lists are data, not nested conflict records.
		return
	}
	for _, child := range node.Children {
		decodeConflictRecords(child, conflict)
	}
}

func parseProperties(data []byte) (svn.Props, error) {
	if len(data) == 0 {
		return make(svn.Props), nil
	}
	parsed, err := skel.Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%w: properties skeleton: %w", svn.ErrWCCorrupt, err)
	}
	properties, err := skel.ProplistToProps(parsed)
	if err != nil {
		return nil, svn.Wrap(svn.ErrWCCorrupt, fmt.Sprintf("%s: %s", svn.ErrWCCorrupt, err), err)
	}
	return properties, nil
}
