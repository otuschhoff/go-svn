package fsfs

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"strings"

	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/svn"
)

// Ported from subversion/libsvn_fs_fs/low_level.c (1.15.0): read_change.
// low_level.c:636-639: both change lists use the same format gates.
func (t *Transaction) writeChange(data *bytes.Buffer, id string, change fs.PathChange) {
	format := t.filesystem.format.Number
	fmt.Fprintf(data, "%s %s", id, change.Kind)
	if format >= 4 {
		fmt.Fprintf(data, "-%s", change.NodeKind.String())
	}
	fmt.Fprintf(data, " %t %t", change.TextModified, change.PropsModified)
	if format >= 7 {
		data.WriteString(" false")
	}
	fmt.Fprintf(data, " %s\n", change.Path)
	if change.CopyFromRev.IsValid() && change.CopyFromPath != "" {
		fmt.Fprintf(data, "%d %s", change.CopyFromRev, change.CopyFromPath)
	}
	data.WriteByte('\n')
}

// transaction.c:3423 writes the folded transaction IDs, including deleted nodes.
func (t *Transaction) rememberLegacyID(path, id string) {
	if t.filesystem.format.Number < 4 {
		if t.legacyIDs == nil {
			t.legacyIDs = make(map[string]string)
		}
		t.legacyIDs[path] = id
	}
}

func parseChanges(data []byte) (map[string]fs.PathChange, error) {
	return readChanges(data, nil)
}

func readChanges(data []byte, root *TxnRoot) (map[string]fs.PathChange, error) {
	return scanChanges(bytes.NewReader(data), root)
}

func scanChanges(reader io.Reader, root *TxnRoot) (map[string]fs.PathChange, error) {
	result := make(map[string]fs.PathChange)
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 4096), 16*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		// low_level.c:313: a blank first line terminates the changes item.
		if line == "" && root == nil {
			break
		}
		if line == "" {
			continue
		}
		fields := strings.SplitN(line, " ", 5)
		if len(fields) < 5 {
			return nil, fmt.Errorf("%w: invalid changed path %q", svn.ErrFSCorrupt, line)
		}
		action := fields[1]
		kind := svn.NodeUnknown
		if base, suffix, found := strings.Cut(action, "-"); found {
			action = base
			switch suffix {
			case "file":
				kind = svn.NodeFile
			case "dir":
				kind = svn.NodeDir
			default:
				return nil, fmt.Errorf("%w: invalid changed path kind %q", svn.ErrFSCorrupt, suffix)
			}
		}
		changeKind := fs.ChangeKind(action)
		if changeKind != fs.ChangeAdd && changeKind != fs.ChangeDelete && changeKind != fs.ChangeModify && changeKind != fs.ChangeReplace && changeKind != fs.ChangeReset {
			return nil, fmt.Errorf("%w: invalid change action %q", svn.ErrFSCorrupt, action)
		}
		name := fields[4]
		if !strings.HasPrefix(name, "/") {
			flag, rest, ok := strings.Cut(name, " ")
			if !ok || (flag != "true" && flag != "false") {
				return nil, fmt.Errorf("%w: invalid mergeinfo flag %q", svn.ErrFSCorrupt, line)
			}
			name = rest
		}
		if !canonicalAbsolutePath(name) || (fields[2] != "true" && fields[2] != "false") || (fields[3] != "true" && fields[3] != "false") {
			return nil, fmt.Errorf("%w: invalid changed path flags %q", svn.ErrFSCorrupt, line)
		}
		change := fs.PathChange{Path: name, Kind: changeKind, NodeKind: kind, TextModified: fields[2] == "true", PropsModified: fields[3] == "true", CopyFromRev: svn.InvalidRevnum}
		if !scanner.Scan() {
			return nil, fmt.Errorf("%w: changed path copyfrom line is missing", svn.ErrFSCorrupt)
		}
		copyfrom := scanner.Text()
		if copyfrom != "" {
			revision, path, err := parseRevisionPath(copyfrom)
			if err != nil {
				return nil, err
			}
			change.CopyFromRev, change.CopyFromPath = revision, path
		}
		switch {
		case root == nil:
			result[change.Path] = change
		case change.Kind == fs.ChangeReset:
			delete(root.transaction.changes, name)
			delete(root.deletions, name)
		default:
			root.transaction.rememberLegacyID(name, fields[0])
			root.recordChange(name, change.Kind, kind, change.TextModified, change.PropsModified, change.CopyFromPath, change.CopyFromRev)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return result, nil
}
