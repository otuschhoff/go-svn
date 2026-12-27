package wc

import (
	"bufio"
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"sync"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/diff"
	"github.com/otuschhoff/go-svn/internal/diff3"
	"github.com/otuschhoff/go-svn/internal/svnio"
	"github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	"github.com/otuschhoff/go-svn/svn/skel"
)

var (
	errInvalidTextDeltaWindow = errors.New("invalid text delta window")
	errTextDeltaAlreadyClosed = errors.New("text delta already closed")
)

func (file *updateFile) ApplyTextDelta(ctx context.Context, base *svn.Checksum) (delta.WindowHandler, error) {
	if err := file.resolveBaseChecksum(ctx, base); err != nil {
		return nil, err
	}
	if err := file.verifyBaseChecksum(ctx, base); err != nil {
		return nil, err
	}
	if err := file.openDeltaSource(ctx); err != nil {
		return nil, err
	}
	// Buffer small incoming files (<= inlineDeltaBaseLimit) in memory and spill
	// to .svn/tmp only when larger, skipping CreateTemp+Chmod+Rename on checkout.
	file.sha1Hash = sha1.New()
	file.md5Hash = md5.New()
	file.written = 0
	file.hasInline = true
	file.inlineData = nil
	return &updateWindows{file: file}, nil
}

func (file *updateFile) resolveBaseChecksum(ctx context.Context, base *svn.Checksum) error {
	if base == nil || file.baseChecksum != nil {
		return nil
	}
	query := `SELECT checksum FROM PRISTINE WHERE checksum=?`
	if base.Kind == svn.ChecksumMD5 {
		query = `SELECT checksum FROM PRISTINE WHERE md5_checksum=?`
	}
	var serialized string
	err := file.editor.database.sql.QueryRowContext(ctx, query, base.Serialize()).Scan(&serialized)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return sqlError("lookup pristine checksum", err)
	}
	checksum, parseErr := svn.ParseChecksum(serialized)
	if parseErr != nil {
		return fmt.Errorf("parse pristine checksum: %w", parseErr)
	}
	file.baseChecksum = &checksum
	return nil
}

func (file *updateFile) verifyBaseChecksum(ctx context.Context, base *svn.Checksum) error {
	if base == nil || file.baseChecksum == nil {
		return nil
	}
	pristine, err := file.editor.database.Pristine(ctx, *file.baseChecksum)
	if err != nil {
		return err
	}
	actual := pristine.MD5
	if base.Kind == svn.ChecksumSHA1 {
		actual = pristine.Checksum
	}
	if !actual.Equal(*base) {
		return svn.NewError(svn.ErrChecksumMismatch, "base text")
	}
	return nil
}

const inlineDeltaBaseLimit = 64 << 10

func (file *updateFile) openDeltaSource(ctx context.Context) error {
	if file.baseChecksum == nil {
		file.source = memoryBase{bytes.NewReader(nil)}
		return nil
	}
	reader, err := file.editor.database.openPristine(ctx, *file.baseChecksum)
	if err != nil {
		return err
	}
	// Buffer small pristine bases in memory during SHA-1 verification so
	// delta window application reads from memory without a Seek + ReadAt pass.
	prefix, err := io.ReadAll(io.LimitReader(reader, inlineDeltaBaseLimit+1))
	if err != nil {
		_ = reader.Close()
		return fmt.Errorf("read pristine base: %w", err)
	}
	if len(prefix) <= inlineDeltaBaseLimit {
		_ = reader.Close()
		sum := sha1.Sum(prefix)
		if !bytes.Equal(sum[:], file.baseChecksum.Digest) {
			file.editor.corruptPath = file.editor.relpath(file.path)
			return svn.NewError(svn.ErrWCCorruptTextBase, fmt.Sprintf("Checksum mismatch while updating '%s'", file.editor.localPath(file.path)))
		}
		file.source = memoryBase{bytes.NewReader(prefix)}
		return nil
	}
	file.source = reader
	hash := sha1.New()
	_, _ = hash.Write(prefix)
	if _, err = io.Copy(hash, file.source); err == nil && !bytes.Equal(hash.Sum(nil), file.baseChecksum.Digest) {
		file.editor.corruptPath = file.editor.relpath(file.path)
		err = svn.NewError(svn.ErrWCCorruptTextBase, fmt.Sprintf("Checksum mismatch while updating '%s'", file.editor.localPath(file.path)))
	}
	if err == nil {
		if _, seekErr := file.source.Seek(0, io.SeekStart); seekErr != nil {
			err = fmt.Errorf("seek pristine base: %w", seekErr)
		}
	}
	if err != nil {
		_ = file.source.Close()
		return err
	}
	return nil
}

func (windows *updateWindows) Window(window *delta.Window) error {
	if windows.closed || window == nil {
		return errInvalidTextDeltaWindow
	}
	if window.SourceLength < 0 || window.SourceLength > delta.MaxWindowSize {
		return svn.NewError(svn.ErrSvndiffCorruptWindow, fmt.Sprintf("invalid delta source view length %d", window.SourceLength))
	}
	var source []byte
	if window.SourceLength != 0 {
		if cap(windows.source) < window.SourceLength {
			windows.source = make([]byte, window.SourceLength)
		}
		source = windows.source[:window.SourceLength]
		if _, err := windows.file.source.ReadAt(source, window.SourceOffset); err != nil {
			return fmt.Errorf("read delta base: %w", err)
		}
	}
	target, err := delta.ApplyWindow(source, *window)
	if err != nil {
		return fmt.Errorf("apply delta window: %w", err)
	}
	if err = windows.writeTarget(target); err != nil {
		return err
	}
	if windows.file != nil {
		if windows.file.sha1Hash != nil {
			_, _ = windows.file.sha1Hash.Write(target)
		}
		if windows.file.md5Hash != nil {
			_, _ = windows.file.md5Hash.Write(target)
		}
		windows.file.written += int64(len(target))
	}
	return nil
}

func (windows *updateWindows) writeTarget(target []byte) error {
	if windows.buf != nil {
		if _, err := windows.buf.Write(target); err != nil {
			return fmt.Errorf("write delta target: %w", err)
		}
		return nil
	}
	if windows.inlineBuf.Len()+len(target) <= inlineDeltaBaseLimit {
		_, _ = windows.inlineBuf.Write(target)
		return nil
	}
	if windows.file == nil || windows.file.editor == nil || windows.file.editor.database == nil {
		return errInvalidTextDeltaWindow
	}
	tmp, err := os.CreateTemp(filepath.Join(windows.file.editor.database.wcRoot, ".svn", "tmp"), "update-")
	if err != nil {
		return svn.Wrap(svn.ErrFSGeneral, "Unable to create pristine install stream: "+err.Error(), err)
	}
	windows.file.temporary = tmp
	windows.file.hasInline = false
	windows.buf = bufio.NewWriter(tmp)
	if windows.inlineBuf.Len() > 0 {
		if _, err = windows.buf.Write(windows.inlineBuf.Bytes()); err != nil {
			return fmt.Errorf("write delta target: %w", err)
		}
		windows.inlineBuf.Reset()
	}
	if _, err = windows.buf.Write(target); err != nil {
		return fmt.Errorf("write delta target: %w", err)
	}
	return nil
}

func (windows *updateWindows) Close() error {
	if windows.closed {
		return errTextDeltaAlreadyClosed
	}
	windows.closed = true
	if windows.buf != nil {
		if err := windows.buf.Flush(); err != nil {
			return fmt.Errorf("flush delta target: %w", err)
		}
		return nil
	}
	if windows.file != nil && windows.file.hasInline {
		windows.file.inlineData = windows.inlineBuf.Bytes()
	}
	return nil
}

func (file *updateFile) ChangeProp(ctx context.Context, name string, value []byte) error {
	if name == "svn:entry:lock-token" && value == nil {
		reposPath := file.editor.repositoryPath(file.path)
		// Switching away from a lock does not invalidate the original lock.
		if old, ok := file.editor.original[file.path]; ok && old.reposPath != reposPath {
			return nil
		}
		file.lockBroken = true
		return file.editor.database.RemoveLock(ctx, reposPath)
	}
	return file.entry.changeProperty(file.props, name, value)
}

func (file *updateFile) Close(ctx context.Context, expected *svn.Checksum) error {
	if file.source != nil {
		_ = file.source.Close()
	}
	checksum, installSource, err := file.finalizeText(ctx, expected)
	if err != nil {
		return err
	}
	specialChange := file.isSpecialKindChange()
	if specialChange {
		if err = file.editor.database.preserveBase(ctx, file.editor.relpath(file.path)); err != nil {
			return err
		}
	}
	if err = file.writeNode(ctx, checksum); err != nil {
		return err
	}
	if file.isOnlyBrokenLock() {
		return file.finishBrokenLock(ctx)
	}
	edited := file.added || file.hasTextDelta() || !propsEqual(file.props, file.baseProps)
	if file.parent != nil && edited {
		if err = file.parent.markEdited(ctx); err != nil {
			return err
		}
	}
	if specialChange {
		return file.finishSpecialChange(ctx)
	}
	if file.shadowDepth != 0 {
		if !edited {
			return nil
		}
		return file.finishShadowed(ctx)
	}
	return file.finishLiveClose(ctx, installSource)
}

func (file *updateFile) finalizeText(ctx context.Context, expected *svn.Checksum) (*svn.Checksum, string, error) {
	if file.temporary != nil {
		return file.finalizeTemporaryText(ctx, expected)
	}
	if file.hasInline {
		return file.finalizeInlineText(ctx, expected)
	}
	if file.baseChecksum == nil {
		return nil, "", nil
	}
	pristine, err := file.editor.database.Pristine(ctx, *file.baseChecksum)
	if err != nil {
		return nil, "", err
	}
	if err = verifyExpectedChecksum(expected, *file.baseChecksum, pristine.MD5); err != nil {
		return nil, "", err
	}
	return file.baseChecksum, "", nil
}

func (file *updateFile) finalizeInlineText(ctx context.Context, expected *svn.Checksum) (*svn.Checksum, string, error) {
	sha1Value := svn.Checksum{Kind: svn.ChecksumSHA1, Digest: file.sha1Hash.Sum(nil)}
	md5Value := svn.Checksum{Kind: svn.ChecksumMD5, Digest: file.md5Hash.Sum(nil)}
	if err := verifyExpectedChecksum(expected, sha1Value, md5Value); err != nil {
		return nil, "", err
	}
	var installSource string
	if file.localModified && !file.conflicted && (file.baseChecksum != nil || file.adopted) {
		var err error
		if installSource, err = file.mergeLocalChanges(ctx, file.inlineData); err != nil {
			return nil, "", err
		}
	}
	if err := file.editor.database.installPristineInlineOn(ctx, file.editor.database.sql, file.inlineData, sha1Value, md5Value); err != nil {
		return nil, "", err
	}
	return &sha1Value, installSource, nil
}

func (file *updateFile) finalizeTemporaryText(ctx context.Context, expected *svn.Checksum) (*svn.Checksum, string, error) {
	if err := file.temporary.Close(); err != nil {
		return nil, "", fmt.Errorf("close temp file: %w", err)
	}
	name := file.temporary.Name()
	installed := false
	defer func() {
		if !installed {
			_ = os.Remove(name)
		}
	}()
	// SHA-1, MD5, and size were computed inline while streaming delta windows,
	// avoiding an extra open+read+close pass over every checked-out file.
	sha1Value := svn.Checksum{Kind: svn.ChecksumSHA1, Digest: file.sha1Hash.Sum(nil)}
	md5Value := svn.Checksum{Kind: svn.ChecksumMD5, Digest: file.md5Hash.Sum(nil)}
	fileSize := file.written
	if err := verifyExpectedChecksum(expected, sha1Value, md5Value); err != nil {
		return nil, "", err
	}
	installSource, err := file.maybeMergeIncoming(ctx, name)
	if err != nil {
		return nil, "", err
	}
	// Move the already-staged .svn/tmp file directly into .svn/pristine/ to avoid
	// a full file copy + unlink per checked-out file.
	if err = file.editor.database.installPristineOn(ctx, file.editor.database.sql, name, sha1Value, md5Value, fileSize, true); err != nil {
		return nil, "", err
	}
	installed = true
	return &sha1Value, installSource, nil
}

func verifyExpectedChecksum(expected *svn.Checksum, sha1Value, md5Value svn.Checksum) error {
	if expected == nil {
		return nil
	}
	actual := md5Value
	if expected.Kind == svn.ChecksumSHA1 {
		actual = sha1Value
	}
	if !actual.Equal(*expected) {
		return svn.NewError(svn.ErrChecksumMismatch, "result text")
	}
	return nil
}

const maxWCMergeFileBytes = 256 << 20

func readBoundedWCMergeStream(op string, r io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxWCMergeFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	if len(data) > maxWCMergeFileBytes {
		return nil, svn.NewError(svn.ErrMalformedFile, "working copy merge input exceeds maximum size")
	}
	return data, nil
}

func readBoundedWCMergeFile(op, path string) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // caller-validated working copy or .svn/pristine path
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	defer func() { _ = f.Close() }()
	return readBoundedWCMergeStream(op, f)
}

func (file *updateFile) maybeMergeIncoming(ctx context.Context, name string) (string, error) {
	if !file.localModified || file.conflicted || (file.baseChecksum == nil && !file.adopted) {
		return "", nil
	}
	incoming, err := readBoundedWCMergeFile("read incoming text", name)
	if err != nil {
		return "", err
	}
	return file.mergeLocalChanges(ctx, incoming)
}

func (file *updateFile) isSpecialKindChange() bool {
	if file.added || file.localDeleted || file.conflicted || file.shadowDepth != 0 {
		return false
	}
	specialToggled := (len(file.props[props.Special]) != 0) != (len(file.baseProps[props.Special]) != 0)
	return specialToggled && (file.localModified || !propsEqual(file.baseProps, file.workingProps))
}

func (file *updateFile) hasTextDelta() bool {
	return file.temporary != nil || file.hasInline
}

func (file *updateFile) isOnlyBrokenLock() bool {
	return file.lockBroken && !file.hasTextDelta() && !file.added && propsEqual(file.props, file.baseProps)
}

func (file *updateFile) finishBrokenLock(ctx context.Context) error {
	if !file.localDeleted && file.shadowDepth == 0 && len(file.props[props.NeedsLock]) > 0 {
		if _, err := file.editor.database.enqueueInTx(ctx, SyncFileFlagsWork(file.editor.relpath(file.path))); err != nil {
			return err
		}
	}
	if fn := file.editor.options.Notify; fn != nil {
		fn(notify.Notify{Action: notify.ActionUpdateBrokenLock, Path: file.editor.localPath(file.path), Kind: svn.NodeFile})
	}
	return nil
}

func (file *updateFile) finishSpecialChange(ctx context.Context) error {
	if err := file.editor.database.recordTreeConflict(ctx, file.editor, file.path, svn.NodeFile, "edited", "replaced"); err != nil {
		return err
	}
	file.editor.notifyChange(file.path, svn.NodeFile, false, false, true, false, 0, 0)
	return nil
}

func (file *updateFile) finishShadowed(ctx context.Context) error {
	action := byte('U')
	if file.added {
		action = 'A'
	}
	return file.editor.closeShadow(ctx, file.path, svn.NodeFile, action, file.shadowDepth)
}

func (file *updateFile) finishLiveClose(ctx context.Context, installSource string) error {
	var prop byte
	if !file.added || file.adopted {
		if err := file.editor.database.reconcileUpdateProperties(ctx, file.editor, file.path, svn.NodeFile, file.baseProps, file.workingProps, file.props, &prop); err != nil {
			return err
		}
	}
	retranslate := file.needsRetranslate(prop)
	if retranslate {
		installSource = file.editor.relpath(file.path)
	}
	if err := file.enqueueInstall(ctx, installSource, retranslate); err != nil {
		return err
	}
	if err := file.recordCloseConflicts(ctx, prop); err != nil {
		return err
	}
	if file.hasTextDelta() && file.textState == 0 {
		file.textState = 'U'
	}
	treeConflict := file.editedBelowDelete(prop) || file.localAdded && !file.localReplaced || file.obstructed
	file.editor.notifyChange(file.path, svn.NodeFile, file.added, file.localModified, treeConflict, file.shadowed || file.conflicted, file.textState, prop)
	return nil
}

func (file *updateFile) needsRetranslate(prop byte) bool {
	if !file.localModified || file.conflicted || file.hasTextDelta() || len(file.workingProps[props.Special]) != 0 {
		return false
	}
	eolChanged := prop == 'U' && len(file.props[props.EOLStyle]) > 0 && !bytes.Equal(file.props[props.EOLStyle], file.baseProps[props.EOLStyle])
	switchedKeywords := file.editor.options.SwitchURL != "" && len(file.props[props.Keywords]) != 0
	if !eolChanged && !switchedKeywords {
		return false
	}
	if eolChanged {
		file.textState = 'G'
	}
	return true
}

func (file *updateFile) enqueueInstall(ctx context.Context, installSource string, retranslate bool) error {
	if (file.localModified && installSource == "") || file.localDeleted || file.localAdded {
		return nil
	}
	arguments := []string{file.editor.relpath(file.path), boolString(file.editor.options.UseCommitTimes), "1"}
	if installSource != "" {
		arguments[2] = "0" // merged text must not populate the pristine stat cache
		arguments = append(arguments, installSource)
	}
	if _, err := file.editor.database.enqueueInTx(ctx, WorkItem(workFileInstall, arguments...)); err != nil {
		return err
	}
	if installSource != "" && !retranslate {
		if _, err := file.editor.database.enqueueInTx(ctx, WorkItem(workFileRemove, installSource)); err != nil {
			return err
		}
	}
	return nil
}

// editedBelowDelete tells whether the update changes a file that is locally deleted or replaced.
func (file *updateFile) editedBelowDelete(prop byte) bool {
	if file.localReplaced {
		return file.hasTextDelta() || !propsEqual(file.props, file.baseProps)
	}
	return file.localDeleted && (file.hasTextDelta() || prop != 0)
}

func (file *updateFile) recordCloseConflicts(ctx context.Context, prop byte) error {
	if file.editedBelowDelete(prop) && (file.localDeleted || !file.conflicted) {
		if err := file.editor.database.recordTreeConflict(ctx, file.editor, file.path, svn.NodeFile, "deleted", "edited"); err != nil {
			return err
		}
	}
	if file.localAdded && !file.localReplaced && !file.conflicted {
		if err := file.editor.database.recordTreeConflict(ctx, file.editor, file.path, svn.NodeFile, "added", "added"); err != nil {
			return err
		}
	}
	if !file.obstructed {
		return nil
	}
	if err := file.editor.database.insertDeleteLayer(ctx, file.editor.relpath(file.path)); err != nil {
		return err
	}
	if file.shadowed {
		return nil
	}
	return file.editor.database.recordTreeConflict(ctx, file.editor, file.path, svn.NodeFile, "unversioned", "added")
}

func (editor *updateEditor) notifyChange(name string, kind svn.NodeKind, added, existed, tree, shadowed bool, text, prop byte) {
	if editor.options.Notify == nil || shadowed && !added {
		return
	}
	n := notify.Notify{Path: editor.localPath(name), Kind: kind}
	switch {
	case shadowed:
		n.Action, n.ContentState = notify.ActionUpdateShadowed, 'A'
	case tree:
		n.Action = notify.ActionTreeConflict
	case added && existed:
		n.Action, n.ContentState, n.PropertyState = notify.ActionUpdateUpdate, 'E', prop
		if text == 'C' {
			n.ContentState = text
		}
	case added:
		n.Action = notify.ActionUpdateAdd
	case text != 0 || prop != 0:
		n.Action, n.ContentState, n.PropertyState = notify.ActionUpdateUpdate, text, prop
	default:
		return
	}
	editor.options.Notify(n)
}

func (file *updateFile) mergeLocalChanges(ctx context.Context, theirs []byte) (string, error) {
	base, mine, err := file.readMergeInputs(ctx)
	if err != nil {
		return "", err
	}
	local := file.editor.localPath(file.path)
	binary := props.IsBinaryMIMEType(string(file.workingProps[props.MIMEType])) || props.IsBinaryMIMEType(string(file.props[props.MIMEType]))
	ext := file.editor.database.ConflictExtension(local)
	oldLabel := ".r" + strconv.FormatInt(int64(file.baseRevision), 10) + ext
	newLabel := ".r" + strconv.FormatInt(int64(file.editor.target), 10) + ext
	mineLabel := ".mine" + ext

	result, err := file.computeMergeResult(ctx, binary, &base, &mine, &theirs, mineLabel, oldLabel, newLabel)
	if err != nil {
		return "", err
	}
	file.resolveMergeResult(&result, binary, local, base, mine, theirs)
	if result.Conflicted {
		if err = file.recordTextConflict(ctx, binary, base, mine, theirs, oldLabel, mineLabel, newLabel); err != nil {
			return "", err
		}
	}
	if binary && result.Conflicted {
		return "", nil
	}
	return file.writeMergedTempFile(result.Contents)
}

func (file *updateFile) readMergeInputs(ctx context.Context) ([]byte, []byte, error) {
	var base []byte
	if !file.adopted {
		baseReader, err := file.editor.database.OpenPristine(ctx, *file.baseChecksum)
		if err != nil {
			return nil, nil, err
		}
		base, err = readBoundedWCMergeStream("read pristine base", baseReader)
		_ = baseReader.Close()
		if err != nil {
			return nil, nil, err
		}
	}
	local := file.editor.localPath(file.path)
	if len(file.workingProps[props.Special]) != 0 {
		target, err := os.Readlink(local)
		if err != nil {
			return nil, nil, fmt.Errorf("read symlink %s: %w", local, err)
		}
		return base, props.EncodeSpecial(target), nil
	}
	mine, err := readBoundedWCMergeFile("read working file "+local, local)
	if err != nil {
		return nil, nil, err
	}
	return base, mine, nil
}

func (file *updateFile) computeMergeResult(ctx context.Context, binary bool, base, mine, theirs *[]byte, mineLabel, oldLabel, newLabel string) (diff3.Result, error) {
	if binary {
		return diff3.Result{Contents: *mine, Conflicted: !bytes.Equal(*base, *theirs) && !bytes.Equal(*mine, *theirs)}, nil
	}
	if err := file.translateMergeEOL(base, mine, theirs); err != nil {
		return diff3.Result{}, err
	}
	favor := mergeFavor(file.editor.options.Accept)
	var result diff3.Result
	if tool := file.editor.options.ExternalDiff3; tool != "" {
		var err error
		result, err = diff3.External(ctx, tool, *mine, *base, *theirs, mineLabel, oldLabel, newLabel)
		if err != nil {
			return diff3.Result{}, fmt.Errorf("external diff3: %w", err)
		}
	}
	if file.editor.options.ExternalDiff3 == "" || result.Conflicted && favor != diff3.Markers {
		var mergeErr error
		result, mergeErr = diff3.MergeWithFavorContext(ctx, *base, *mine, *theirs, mineLabel, oldLabel, newLabel, diff.Options{}, favor)
		if mergeErr != nil {
			return diff3.Result{}, fmt.Errorf("merge file contents: %w", mergeErr)
		}
	}
	return result, nil
}

func (file *updateFile) translateMergeEOL(base, mine, theirs *[]byte) error {
	if style := string(file.props[props.EOLStyle]); style != "" && !bytes.Equal(file.props[props.EOLStyle], file.baseProps[props.EOLStyle]) {
		if err := diff3.TranslateEOL(style, base, mine, theirs); err != nil {
			return fmt.Errorf("translate EOL: %w", err)
		}
		return nil
	}
	if err := diff3.TranslateEOL(string(file.workingProps[props.EOLStyle]), base, theirs); err != nil {
		return fmt.Errorf("translate working EOL: %w", err)
	}
	return nil
}

func mergeFavor(accept ConflictChoice) diff3.Favor {
	switch accept {
	case ConflictMineConflict:
		return diff3.Mine
	case ConflictTheirsConflict:
		return diff3.Theirs
	case ConflictPostpone, ConflictWorking, ConflictBase, ConflictMine, ConflictTheirs:
		return diff3.Markers
	}
	return diff3.Markers
}

func (file *updateFile) resolveMergeResult(result *diff3.Result, binary bool, local string, base, mine, theirs []byte) {
	file.textState = 'G'
	if !result.Conflicted {
		return
	}
	file.textState = 'C'
	switch file.editor.options.Accept {
	case ConflictWorking, ConflictMine:
		result.Contents, result.Conflicted = mine, false
	case ConflictBase:
		result.Contents, result.Conflicted = base, false
	case ConflictTheirs:
		result.Contents, result.Conflicted = theirs, false
	case ConflictMineConflict, ConflictTheirsConflict:
		result.Conflicted = binary
	case ConflictPostpone:
	}
	if !result.Conflicted && file.editor.options.Notify != nil {
		file.editor.options.Notify(notify.Notify{Action: notify.ActionResolvedText, Path: local})
	}
}

func (file *updateFile) recordTextConflict(ctx context.Context, binary bool, base, mine, theirs []byte, oldLabel, mineLabel, newLabel string) error {
	relpath := file.editor.relpath(file.path)
	oldMarker, err := file.editor.writeMarker(relpath, oldLabel, base)
	if err != nil {
		return err
	}
	newMarker, err := file.editor.writeMarker(relpath, newLabel, theirs)
	if err != nil {
		return err
	}
	minePath := ""
	if !binary {
		minePath, err = file.editor.writeMarker(relpath, mineLabel, mine)
		if err != nil {
			return err
		}
	}
	parent := path.Dir(relpath)
	if parent == "." {
		parent = ""
	}
	conflictData, err := file.textConflictSkel(oldMarker, minePath, newMarker).MarshalBinary()
	if err != nil {
		return fmt.Errorf("marshal conflict skel: %w", err)
	}
	_, err = file.editor.database.sql.ExecContext(ctx, `INSERT INTO ACTUAL_NODE
		(wc_id, local_relpath, parent_relpath, conflict_data) VALUES (?, ?, ?, ?)
		ON CONFLICT(wc_id, local_relpath) DO UPDATE SET conflict_data=excluded.conflict_data`,
		file.editor.database.wcID, relpath, parent, conflictData)
	if err != nil {
		return fmt.Errorf("record text conflict: %w", err)
	}
	return nil
}

func (file *updateFile) writeMergedTempFile(contents []byte) (string, error) {
	merged, err := os.CreateTemp(filepath.Join(file.editor.database.wcRoot, ".svn", "tmp"), "merge-")
	if err != nil {
		return "", fmt.Errorf("create merge temp file: %w", err)
	}
	if _, err = merged.Write(contents); err == nil {
		err = merged.Close()
	} else {
		_ = merged.Close()
	}
	if err != nil {
		_ = os.Remove(merged.Name())
		return "", fmt.Errorf("write merge temp file: %w", err)
	}
	return file.editor.database.localRelpath(merged.Name())
}

func (file *updateFile) textConflictSkel(oldMarker, mineMarker, newMarker string) *skel.Node {
	operation := file.editor.conflictHeader(file.path, file.baseRevision, svn.NodeFile, svn.NodeFile)
	mine := skel.NewList()
	if mineMarker != "" {
		mine = skel.NewString(mineMarker)
	}
	markers := skel.NewList(skel.NewString(oldMarker), mine, skel.NewString(newMarker))
	conflicts := skel.NewList(skel.NewList(skel.NewString("text"), markers))
	return skel.NewList(operation, conflicts)
}

// Reserve names exclusively: a conflict must not overwrite a user's file.
func (editor *updateEditor) writeMarker(base, suffix string, contents []byte) (string, error) {
	root, err := os.OpenRoot(editor.database.wcRoot)
	if err != nil {
		return "", fmt.Errorf("open wc root: %w", err)
	}
	defer root.Close()
	name := base + suffix
	for n := 2; ; n++ {
		local := filepath.FromSlash(name)
		f, openErr := root.OpenFile(local, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if errors.Is(openErr, os.ErrExist) {
			name = base + "." + strconv.Itoa(n) + suffix
			continue
		}
		if openErr != nil {
			return "", fmt.Errorf("create conflict marker %s: %w", name, openErr)
		}
		if _, err = f.Write(contents); err == nil {
			err = f.Close()
		} else {
			_ = f.Close()
		}
		if err != nil {
			_ = root.Remove(local)
			return "", fmt.Errorf("write conflict marker %s: %w", name, err)
		}
		return name, nil
	}
}

func (file *updateFile) writeNode(ctx context.Context, checksum *svn.Checksum) error {
	relpath := file.editor.relpath(file.path)
	parent := path.Dir(relpath)
	if parent == "." {
		parent = ""
	}
	var serialized any
	if checksum != nil {
		serialized = checksum.Serialize()
	}
	prepared, err := file.editor.database.prepare(ctx, stmtUpsertFileNode) //nolint:sqlclosecheck // statement cached in Database.statements
	if err != nil {
		return err
	}
	_, err = prepared.ExecContext(ctx, file.editor.database.wcID, relpath, parent,
		file.editor.database.repository.ID, file.editor.repositoryPath(file.path), file.editor.target, propertyBytes(file.props), serialized, file.entry.revision, file.editor.target, file.entry.date, file.entry.author, file.entry.revision)
	if err != nil {
		return fmt.Errorf("write file node %s: %w", relpath, err)
	}
	return nil
}

const (
	pristineDirMode  os.FileMode = 0o755
	pristineFileMode os.FileMode = 0o444
	wcCopyBufSize                = 32 << 10
)

//nolint:gochecknoglobals // process-wide sync.Pool for 32 KiB file copy buffers during checkout/install
var wcCopyBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, wcCopyBufSize)
		return &buf
	},
}

func acquireCopyBuf() *[]byte {
	if bufPtr, ok := wcCopyBufPool.Get().(*[]byte); ok && bufPtr != nil && len(*bufPtr) == wcCopyBufSize {
		return bufPtr
	}
	buf := make([]byte, wcCopyBufSize)
	return &buf
}

func releaseCopyBuf(bufPtr *[]byte) {
	if bufPtr != nil && len(*bufPtr) == wcCopyBufSize {
		wcCopyBufPool.Put(bufPtr)
	}
}

type sqlExecer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func (database *Database) installPristine(ctx context.Context, source string, sha1Checksum, md5Checksum svn.Checksum, size int64) error {
	return database.installPristineOn(ctx, database.sql, source, sha1Checksum, md5Checksum, size, false)
}

func (database *Database) installPristineOn(ctx context.Context, exec sqlExecer, source string, sha1Checksum, md5Checksum svn.Checksum, size int64, moveSource bool) error {
	hexValue := sha1Checksum.Hex()
	directory := filepath.Join(database.wcRoot, ".svn", "pristine", hexValue[:2])
	if err := os.MkdirAll(directory, pristineDirMode); err != nil {
		return fmt.Errorf("create pristine dir: %w", err)
	}
	destination := filepath.Join(directory, hexValue+".svn-base")
	if err := placePristineFile(source, destination, moveSource); err != nil {
		return err
	}
	var err error
	if exec == database.sql {
		var prepared *sql.Stmt
		if prepared, err = database.prepare(ctx, stmtInsertPristine); err == nil { //nolint:sqlclosecheck // statement cached in Database.statements
			_, err = prepared.ExecContext(ctx, sha1Checksum.Serialize(), size, md5Checksum.Serialize())
		}
	} else {
		_, err = exec.ExecContext(ctx, string(stmtInsertPristine), sha1Checksum.Serialize(), size, md5Checksum.Serialize())
	}
	if err == nil && database.optional {
		_, err = exec.ExecContext(ctx, "UPDATE PRISTINE SET hydrated=1 WHERE checksum=?", sha1Checksum.Serialize())
	}
	if err != nil {
		return fmt.Errorf("record pristine: %w", err)
	}
	return nil
}

// placePristineFile installs source at destination if missing, moving caller-owned
// temp files directly on the same filesystem and falling back to copyFile.
func placePristineFile(source, destination string, moveSource bool) error {
	if _, err := os.Stat(destination); !errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if moveSource {
		if err := os.Chmod(source, pristineFileMode); err == nil {
			if renameErr := svnio.Rename(source, destination); renameErr == nil {
				return nil
			}
		}
	}
	return copyFile(source, destination, pristineFileMode)
}

func checksumsForFile(name string) (svn.Checksum, svn.Checksum, int64, error) {
	file, err := os.Open(name) //nolint:gosec // callers pass validated WC/temp paths
	if err != nil {
		return svn.Checksum{}, svn.Checksum{}, 0, fmt.Errorf("open %s: %w", name, err)
	}
	defer file.Close()
	sha1Hash, md5Hash := sha1.New(), md5.New()
	bufPtr := acquireCopyBuf()
	size, err := io.CopyBuffer(io.MultiWriter(sha1Hash, md5Hash), file, *bufPtr)
	releaseCopyBuf(bufPtr)
	if err != nil {
		return svn.Checksum{}, svn.Checksum{}, 0, fmt.Errorf("checksum %s: %w", name, err)
	}
	return svn.Checksum{Kind: svn.ChecksumSHA1, Digest: sha1Hash.Sum(nil)}, svn.Checksum{Kind: svn.ChecksumMD5, Digest: md5Hash.Sum(nil)}, size, nil
}

func copyFile(source, destination string, mode os.FileMode) error {
	input, err := os.Open(source) //nolint:gosec // callers pass validated WC/temp paths
	if err != nil {
		return fmt.Errorf("open source %s: %w", source, err)
	}
	defer input.Close()
	output, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode) //nolint:gosec // destination is inside .svn/pristine or WC
	if err != nil {
		return fmt.Errorf("create destination %s: %w", destination, err)
	}
	bufPtr := acquireCopyBuf()
	_, copyErr := io.CopyBuffer(output, input, *bufPtr)
	releaseCopyBuf(bufPtr)
	closeErr := output.Close()
	if copyErr != nil {
		return fmt.Errorf("copy to %s: %w", destination, copyErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close %s: %w", destination, closeErr)
	}
	return nil
}

// Entry props describe the last change, not versioned properties or the update target.
func (entry *entryMetadata) changeProperty(properties svn.Props, name string, value []byte) error {
	if value == nil && svn.IsEntryProp(name) {
		return nil
	}
	switch name {
	case "svn:entry:committed-rev":
		number, err := strconv.ParseUint(string(value), 10, 63)
		if err != nil {
			return fmt.Errorf("parse committed-rev: %w", err)
		}
		rev := svn.Revnum(number)
		entry.revision = &rev
	case "svn:entry:committed-date":
		date, err := svn.ParseDate(string(value))
		if err != nil {
			return fmt.Errorf("parse committed-date: %w", err)
		}
		micros := date.UnixMicro()
		entry.date = &micros
	case "svn:entry:last-author":
		author := string(value)
		entry.author = &author
	default:
		if svn.IsRegularProp(name) {
			setPropertyValue(properties, name, value, value != nil)
		}
	}
	return nil
}

func nullableParent(relpath, parent string) any {
	if relpath == "" {
		return nil
	}
	return parent
}

func boolString(value bool) string {
	if value {
		return "1"
	}
	return "0"
}
