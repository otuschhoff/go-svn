package fsfs

import (
	"bufio"
	"bytes"
	"io"
	"strconv"
	"strings"
	"sync"

	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/svn"
)

func writeBoolWord(data *bytes.Buffer, v bool) {
	if v {
		data.WriteString(" true")
		return
	}
	data.WriteString(" false")
}

// Ported from subversion/libsvn_fs_fs/low_level.c (1.15.0): read_change.
// low_level.c:636-639: both change lists use the same format gates.
func (t *Transaction) writeChange(data *bytes.Buffer, id string, change fs.PathChange) {
	format := t.filesystem.format.Number
	data.WriteString(id)
	data.WriteByte(' ')
	data.WriteString(string(change.Kind))
	if format >= 4 {
		data.WriteByte('-')
		data.WriteString(change.NodeKind.String())
	}
	writeBoolWord(data, change.TextModified)
	writeBoolWord(data, change.PropsModified)
	if format >= 7 {
		writeBoolWord(data, change.MergeinfoModified)
	}
	data.WriteByte(' ')
	data.WriteString(change.Path)
	data.WriteByte('\n')
	if change.CopyFromRev.IsValid() && change.CopyFromPath != "" {
		data.Write(strconv.AppendInt(data.AvailableBuffer(), int64(change.CopyFromRev), 10))
		data.WriteByte(' ')
		data.WriteString(change.CopyFromPath)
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

const (
	changesScannerInitBuf = 4 << 10
	maxChangesLineBytes   = 16 << 20
)

//nolint:gochecknoglobals // process-wide sync.Pool reusing 4 KiB changed-paths scanner buffers
var changesScannerBufPool = sync.Pool{
	New: func() any { return new([changesScannerInitBuf]byte) },
}

func scanChanges(reader io.Reader, root *TxnRoot) (map[string]fs.PathChange, error) {
	var result map[string]fs.PathChange
	if root == nil {
		result = make(map[string]fs.PathChange)
	}
	bufPtr, ok := changesScannerBufPool.Get().(*[changesScannerInitBuf]byte)
	if !ok || bufPtr == nil {
		bufPtr = new([changesScannerInitBuf]byte)
	}
	defer changesScannerBufPool.Put(bufPtr)
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(bufPtr[:], maxChangesLineBytes)
	for scanner.Scan() {
		line := scanner.Text()
		// low_level.c:313: a blank first line terminates the changes item.
		if line == "" && root == nil {
			break
		}
		if line == "" {
			continue
		}
		id, change, err := readChange(scanner, line)
		if err != nil {
			return nil, err
		}
		switch {
		case root == nil:
			result[change.Path] = change
		case change.Kind == fs.ChangeReset:
			delete(root.transaction.changes, change.Path)
			delete(root.deletions, change.Path)
		default:
			root.transaction.rememberLegacyID(change.Path, id)
			root.recordChange(change)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, svn.Wrap(svn.ErrFSCorrupt, "scan changed paths: "+err.Error(), err)
	}
	return result, nil
}

// A change occupies two lines, even when the copy source is empty.
func readChange(scanner *bufio.Scanner, line string) (string, fs.PathChange, error) {
	id, rest, ok1 := strings.Cut(line, " ")
	actionField, rest, ok2 := strings.Cut(rest, " ")
	textField, rest, ok3 := strings.Cut(rest, " ")
	propField, name, ok4 := strings.Cut(rest, " ")
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return "", fs.PathChange{}, invalidField(svn.ErrFSCorrupt, "changed path", line)
	}
	action, kind, err := parseChangeAction(actionField)
	if err != nil {
		return "", fs.PathChange{}, err
	}
	mergeinfoField := "false"
	if !strings.HasPrefix(name, "/") {
		flag, remainder, ok := strings.Cut(name, " ")
		if !ok || !validChangeFlag(flag) {
			return "", fs.PathChange{}, invalidField(svn.ErrFSCorrupt, "mergeinfo flag", line)
		}
		mergeinfoField, name = flag, remainder
	}
	if !canonicalAbsolutePath(name) || !validChangeFlag(textField) || !validChangeFlag(propField) {
		return "", fs.PathChange{}, invalidField(svn.ErrFSCorrupt, "changed path flags", line)
	}
	change := fs.PathChange{Path: name, Kind: action, NodeKind: kind, TextModified: textField == "true", PropsModified: propField == "true", MergeinfoModified: mergeinfoField == "true", CopyFromRev: svn.InvalidRevnum}
	if !scanner.Scan() {
		return "", fs.PathChange{}, svn.NewError(svn.ErrFSCorrupt, svn.ErrFSCorrupt.Error()+": changed path copyfrom line is missing")
	}
	if copyfrom := scanner.Text(); copyfrom != "" {
		change.CopyFromRev, change.CopyFromPath, err = parseRevisionPath(copyfrom)
		if err != nil {
			return "", fs.PathChange{}, err
		}
	}
	return id, change, nil
}

func validChangeFlag(value string) bool {
	return value == "true" || value == "false"
}

func parseChangeAction(value string) (fs.ChangeKind, svn.NodeKind, error) {
	action, suffix, found := strings.Cut(value, "-")
	kind := svn.NodeUnknown
	if found {
		switch suffix {
		case "file":
			kind = svn.NodeFile
		case "dir":
			kind = svn.NodeDir
		default:
			return "", svn.NodeUnknown, invalidField(svn.ErrFSCorrupt, "changed path kind", suffix)
		}
	}
	switch change := fs.ChangeKind(action); change {
	case fs.ChangeAdd, fs.ChangeDelete, fs.ChangeModify, fs.ChangeReplace, fs.ChangeReset:
		return change, kind, nil
	default:
		return "", svn.NodeUnknown, invalidField(svn.ErrFSCorrupt, "change action", action)
	}
}
