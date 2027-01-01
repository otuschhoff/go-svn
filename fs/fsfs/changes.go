package fsfs

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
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
	return readChanges(context.Background(), data, nil)
}

func initialChangesMap(data []byte, root *TxnRoot) map[string]fs.PathChange {
	if root != nil {
		return nil
	}
	hint := 0
	if len(data) > 0 {
		sample := data[:min(len(data), 32<<10)]
		hint = min(bytes.Count(sample, []byte{'\n'})/2, maxInitialChangesMapCap)
	}
	return make(map[string]fs.PathChange, hint)
}

func readChanges(ctx context.Context, data []byte, root *TxnRoot) (map[string]fs.PathChange, error) {
	return readChangesWithMaxLine(ctx, data, root, maxChangesLineBytes)
}

func readChangesWithMaxLine(ctx context.Context, data []byte, root *TxnRoot, maxLineBytes int) (map[string]fs.PathChange, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	result := initialChangesMap(data, root)
	recordLegacyID := root != nil && root.transaction.filesystem.format.Number < 4
	cursor := sliceChangeCursor{rest: data, maxLine: maxLineBytes}
	for {
		lineBytes, copyfromBytes, ok, err := cursor.nextRecord(ctx, root == nil)
		if err != nil || !ok {
			return result, err
		}
		id, change, err := decodeChangeRecordBytes(lineBytes, copyfromBytes, recordLegacyID)
		if err != nil {
			return nil, err
		}
		if err = applyScannedChange(result, root, recordLegacyID, id, change); err != nil {
			return nil, err
		}
	}
}

type sliceChangeCursor struct {
	rest    []byte
	step    int
	maxLine int
}

func (c *sliceChangeCursor) nextRecord(ctx context.Context, stopAtBlank bool) ([]byte, []byte, bool, error) {
	for {
		c.step++
		if c.step&63 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, nil, false, err
			}
		}
		lineBytes, ok, err := c.nextLine()
		if err != nil || !ok {
			return nil, nil, false, err
		}
		// low_level.c:313: a blank first line terminates a committed changes item;
		// transaction changes skip blank lines while checking ctx periodically above.
		if len(lineBytes) == 0 {
			if stopAtBlank {
				return nil, nil, false, nil
			}
			continue
		}
		copyfromBytes, hasCopyfrom, copyErr := c.nextLine()
		if copyErr != nil {
			return nil, nil, false, copyErr
		}
		if !hasCopyfrom {
			return nil, nil, false, svn.NewError(svn.ErrFSCorrupt, svn.ErrFSCorrupt.Error()+": changed path copyfrom line is missing")
		}
		return lineBytes, copyfromBytes, true, nil
	}
}

func (c *sliceChangeCursor) nextLine() ([]byte, bool, error) {
	if len(c.rest) == 0 {
		return nil, false, nil
	}
	line, after, hasNL := bytes.Cut(c.rest, []byte{'\n'})
	if hasNL {
		c.rest = after
	} else {
		c.rest = nil
	}
	// Check untrimmed length before stripping '\r' so CRLF lines match
	// bufio.Scanner's buffer limit byte-for-byte.
	if len(line) >= c.maxLine {
		return nil, false, svn.Wrap(svn.ErrFSCorrupt, "scan changed paths: "+bufio.ErrTooLong.Error(), bufio.ErrTooLong)
	}
	return bytes.TrimSuffix(line, []byte{'\r'}), true, nil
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

func wrapChangesScanError(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if _, ok := errors.AsType[*svn.Error](err); ok {
		return err
	}
	if errors.Is(err, bufio.ErrTooLong) || errors.Is(err, io.ErrUnexpectedEOF) {
		return svn.Wrap(svn.ErrFSCorrupt, "scan changed paths: "+err.Error(), err)
	}
	return fmt.Errorf("scan changed paths: %w", err)
}

// scanTerminatedLines splits strictly on '\n' (trimming an optional preceding
// '\r') and reports io.ErrUnexpectedEOF on any non-empty trailing bytes without
// a terminating '\n', preventing a lone trailing '\r' at EOF from scanning as
// a blank terminating line.
func scanTerminatedLines(data []byte, atEOF bool) (int, []byte, error) {
	if i := bytes.IndexByte(data, '\n'); i >= 0 {
		return i + 1, bytes.TrimSuffix(data[:i], []byte{'\r'}), nil
	}
	if atEOF && len(data) > 0 {
		return 0, nil, io.ErrUnexpectedEOF
	}
	return 0, nil, nil
}

func scanChanges(ctx context.Context, reader io.Reader) (map[string]fs.PathChange, error) {
	return scanChangesWithMaxLine(ctx, reader, maxChangesLineBytes)
}

func scanChangesWithMaxLine(ctx context.Context, reader io.Reader, maxLineBytes int) (map[string]fs.PathChange, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if maxLineBytes <= 0 {
		return nil, svn.ErrIncorrectParams
	}
	result := make(map[string]fs.PathChange)
	bufPtr, ok := changesScannerBufPool.Get().(*[changesScannerInitBuf]byte)
	if !ok || bufPtr == nil {
		bufPtr = new([changesScannerInitBuf]byte)
	}
	defer changesScannerBufPool.Put(bufPtr)
	scanner := bufio.NewScanner(reader)
	scanner.Split(scanTerminatedLines)
	initBuf := bufPtr[:]
	if maxLineBytes < len(initBuf) {
		initBuf = initBuf[:maxLineBytes:maxLineBytes]
	}
	scanner.Buffer(initBuf, maxLineBytes)
	terminated := false
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if scanErr := scanner.Err(); scanErr != nil {
			return nil, wrapChangesScanError(scanErr)
		}
		lineBytes := scanner.Bytes()
		// low_level.c:313: a blank first line terminates a committed changes item.
		if len(lineBytes) == 0 {
			terminated = true
			break
		}
		_, change, err := readChangeBytes(scanner, lineBytes, false)
		if err != nil {
			return nil, err
		}
		if change.Kind == fs.ChangeReset {
			delete(result, change.Path)
		} else {
			result[change.Path] = change
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, wrapChangesScanError(err)
	}
	if !terminated {
		return nil, svn.NewError(svn.ErrFSCorrupt, svn.ErrFSCorrupt.Error()+": unterminated changed paths list")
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
	// Parse line before advancing scanner onto the copyfrom line, which reuses
	// scanner's internal buffer.
	id, change, err := parseChangeFirstLineBytes(line, keepID)
	if err != nil {
		return "", fs.PathChange{}, err
	}
	if !scanner.Scan() {
		if scanErr := scanner.Err(); scanErr != nil {
			return "", fs.PathChange{}, wrapChangesScanError(scanErr)
		}
		return "", fs.PathChange{}, svn.NewError(svn.ErrFSCorrupt, svn.ErrFSCorrupt.Error()+": changed path copyfrom line is missing")
	}
	if scanErr := scanner.Err(); scanErr != nil {
		return "", fs.PathChange{}, wrapChangesScanError(scanErr)
	}
	if copyfrom := scanner.Bytes(); len(copyfrom) != 0 {
		change.CopyFromRev, change.CopyFromPath, err = readRevisionPathBytes(copyfrom, false, "")
		if err != nil {
			return "", fs.PathChange{}, err
		}
	}
	return id, change, nil
}

func decodeChangeRecordBytes(line, copyfrom []byte, keepID bool) (string, fs.PathChange, error) {
	id, change, err := parseChangeFirstLineBytes(line, keepID)
	if err != nil {
		return "", fs.PathChange{}, err
	}
	if len(copyfrom) != 0 {
		change.CopyFromRev, change.CopyFromPath, err = readRevisionPathBytes(copyfrom, false, "")
		if err != nil {
			return "", fs.PathChange{}, err
		}
	}
	return id, change, nil
}

func parseChangeFirstLineBytes(line []byte, keepID bool) (string, fs.PathChange, error) {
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
	return id, fs.PathChange{
		Path:              name,
		Kind:              action,
		NodeKind:          kind,
		TextModified:      string(textBytes) == "true",
		PropsModified:     string(propBytes) == "true",
		MergeinfoModified: mergeinfoModified,
		CopyFromRev:       svn.InvalidRevnum,
	}, nil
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
