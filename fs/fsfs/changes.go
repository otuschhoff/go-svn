package fsfs

import (
	"bufio"
	"bytes"
	"io"
	"strconv"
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
	data.WriteString(id)
	t.writeChangeRest(data, change)
}

func (t *Transaction) writeChangeRest(data *bytes.Buffer, change fs.PathChange) {
	format := t.filesystem.format.Number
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
	hint := 0
	if root == nil && len(data) > 0 {
		hint = min(bytes.Count(data, []byte{'\n'})/2, maxInitialChangesMapCap)
	}
	return scanChangesWithHint(bytes.NewReader(data), root, hint)
}

const (
	changesScannerInitBuf   = 4 << 10
	maxChangesLineBytes     = 16 << 20
	maxInitialChangesMapCap = 256
)

//nolint:gochecknoglobals // process-wide sync.Pool reusing 4 KiB changed-paths scanner buffers
var changesScannerBufPool = sync.Pool{
	New: func() any { return new([changesScannerInitBuf]byte) },
}

func scanChanges(reader io.Reader, root *TxnRoot) (map[string]fs.PathChange, error) {
	return scanChangesWithHint(reader, root, 0)
}

func scanChangesWithHint(reader io.Reader, root *TxnRoot, mapCapHint int) (map[string]fs.PathChange, error) {
	var result map[string]fs.PathChange
	if root == nil {
		result = make(map[string]fs.PathChange, mapCapHint)
	}
	bufPtr, ok := changesScannerBufPool.Get().(*[changesScannerInitBuf]byte)
	if !ok || bufPtr == nil {
		bufPtr = new([changesScannerInitBuf]byte)
	}
	defer changesScannerBufPool.Put(bufPtr)
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(bufPtr[:], maxChangesLineBytes)
	recordLegacyID := root != nil && root.transaction.filesystem.format.Number < 4
	for scanner.Scan() {
		lineBytes := scanner.Bytes()
		// low_level.c:313: a blank first line terminates the changes item.
		if len(lineBytes) == 0 && root == nil {
			break
		}
		if len(lineBytes) == 0 {
			continue
		}
		id, change, err := readChangeBytes(scanner, lineBytes, recordLegacyID)
		if err != nil {
			return nil, err
		}
		if err = applyScannedChange(result, root, recordLegacyID, id, change); err != nil {
			return nil, err
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, svn.Wrap(svn.ErrFSCorrupt, "scan changed paths: "+err.Error(), err)
	}
	return result, nil
}

func applyScannedChange(result map[string]fs.PathChange, root *TxnRoot, recordLegacyID bool, id string, change fs.PathChange) error {
	if root == nil {
		if change.Kind == fs.ChangeReset {
			delete(result, change.Path)
		} else {
			result[change.Path] = change
		}
		return nil
	}
	if recordLegacyID && change.Kind != fs.ChangeReset {
		root.transaction.rememberLegacyID(change.Path, id)
	}
	return root.recordChange(change)
}

// A change occupies two lines, even when the copy source is empty.
func readChangeBytes(scanner *bufio.Scanner, line []byte, keepID bool) (string, fs.PathChange, error) {
	if bytes.IndexByte(line, 0) >= 0 {
		return "", fs.PathChange{}, invalidField(svn.ErrFSCorrupt, "changed path", string(line))
	}
	idBytes, rest, ok1 := bytes.Cut(line, []byte{' '})
	actionBytes, rest, ok2 := bytes.Cut(rest, []byte{' '})
	textBytes, rest, ok3 := bytes.Cut(rest, []byte{' '})
	propBytes, nameBytes, ok4 := bytes.Cut(rest, []byte{' '})
	if !ok1 || !ok2 || !ok3 || !ok4 || !validVisibleASCIIToken(idBytes) {
		return "", fs.PathChange{}, invalidField(svn.ErrFSCorrupt, "changed path", string(line))
	}
	action, kind, err := parseChangeActionBytes(actionBytes)
	if err != nil {
		return "", fs.PathChange{}, err
	}
	mergeinfoModified := false
	if len(nameBytes) == 0 || nameBytes[0] != '/' {
		flagBytes, remainder, ok := bytes.Cut(nameBytes, []byte{' '})
		if !ok || !validChangeFlagBytes(flagBytes) {
			return "", fs.PathChange{}, invalidField(svn.ErrFSCorrupt, "mergeinfo flag", string(line))
		}
		mergeinfoModified = string(flagBytes) == "true"
		nameBytes = remainder
	}
	if !validChangeFlagBytes(textBytes) || !validChangeFlagBytes(propBytes) {
		return "", fs.PathChange{}, invalidField(svn.ErrFSCorrupt, "changed path flags", string(line))
	}
	name := internCommonPathBytes(nameBytes)
	if !canonicalAbsolutePath(name) {
		return "", fs.PathChange{}, invalidField(svn.ErrFSCorrupt, "changed path flags", string(line))
	}
	var id string
	if keepID {
		id = string(idBytes)
	}
	change := fs.PathChange{
		Path:              name,
		Kind:              action,
		NodeKind:          kind,
		TextModified:      string(textBytes) == "true",
		PropsModified:     string(propBytes) == "true",
		MergeinfoModified: mergeinfoModified,
		CopyFromRev:       svn.InvalidRevnum,
	}
	if !scanner.Scan() {
		return "", fs.PathChange{}, svn.NewError(svn.ErrFSCorrupt, svn.ErrFSCorrupt.Error()+": changed path copyfrom line is missing")
	}
	if copyfrom := scanner.Bytes(); len(copyfrom) != 0 {
		change.CopyFromRev, change.CopyFromPath, err = readRevisionPathBytes(copyfrom, false, "")
		if err != nil {
			return "", fs.PathChange{}, err
		}
	}
	return id, change, nil
}

func validChangeFlagBytes(value []byte) bool {
	return string(value) == "true" || string(value) == "false"
}

func parseChangeActionBytes(value []byte) (fs.ChangeKind, svn.NodeKind, error) {
	actionBytes, suffixBytes, found := bytes.Cut(value, []byte{'-'})
	kind := svn.NodeUnknown
	if found {
		switch string(suffixBytes) {
		case "file":
			kind = svn.NodeFile
		case "dir":
			kind = svn.NodeDir
		default:
			return "", svn.NodeUnknown, invalidField(svn.ErrFSCorrupt, "changed path kind", string(suffixBytes))
		}
	}
	switch string(actionBytes) {
	case string(fs.ChangeAdd):
		return fs.ChangeAdd, kind, nil
	case string(fs.ChangeDelete):
		return fs.ChangeDelete, kind, nil
	case string(fs.ChangeModify):
		return fs.ChangeModify, kind, nil
	case string(fs.ChangeReplace):
		return fs.ChangeReplace, kind, nil
	case string(fs.ChangeReset):
		return fs.ChangeReset, kind, nil
	default:
		return "", svn.NodeUnknown, invalidField(svn.ErrFSCorrupt, "change action", string(actionBytes))
	}
}
