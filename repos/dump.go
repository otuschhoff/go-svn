package repos

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/fs/fsfs"
	"github.com/otuschhoff/go-svn/internal/spillbuf"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	dumpFormatV1       = 1
	dumpFormatV2       = 2
	dumpFormatV3       = 3
	dumpPropsEnd       = "PROPS-END\n"
	dumpSpillPattern   = "gosvn-dump-*"
	dumpDeltaSvndiffV1 = 1
	maxReposTreeDepth  = 1024
	dumpWriterBufBytes = 32 << 10
	dumpPropOverhead   = 16
	stackDumpKeySlots  = 16
	dumpDecimalBase    = 10

	dumpHeaderFormatVersion  = "SVN-fs-dump-format-version"
	dumpHeaderUUID           = "UUID"
	dumpHeaderRevisionNumber = "Revision-number"
	dumpHeaderPropContentLen = "Prop-content-length"
	dumpHeaderTextContentLen = "Text-content-length"
	dumpHeaderContentLen     = "Content-length"
	dumpHeaderNodePath       = "Node-path"
	dumpHeaderNodeKind       = "Node-kind"
	dumpHeaderNodeAction     = "Node-action"
	dumpHeaderCopyfromRev    = "Node-copyfrom-rev"
	dumpHeaderCopyfromPath   = "Node-copyfrom-path"
	dumpHeaderPropDelta      = "Prop-delta"
	dumpHeaderTextDelta      = "Text-delta"
	dumpHeaderTextContentMD5 = "Text-content-md5"
	dumpHeaderTextContentSHA = "Text-content-sha1"
	dumpHeaderDeltaBaseMD5   = "Text-delta-base-md5"
	dumpHeaderDeltaBaseSHA   = "Text-delta-base-sha1"
	dumpHeaderCopySourceMD5  = "Text-copy-source-md5"
	dumpHeaderCopySourceSHA  = "Text-copy-source-sha1"

	dumpBoolTrue      = "true"
	dumpActionAdd     = "add"
	dumpActionDelete  = "delete"
	dumpActionChange  = "change"
	dumpActionReplace = "replace"
	dumpKindFile      = "file"
	dumpKindDir       = "dir"
)

//nolint:gochecknoglobals // process-wide sync.Pool for 32 KiB buffered dump writers
var dumpWriterPool = sync.Pool{
	New: func() any { return bufio.NewWriterSize(io.Discard, dumpWriterBufBytes) },
}

func acquireDumpWriter(w io.Writer) (io.Writer, *bufio.Writer, *bufio.Writer) {
	switch v := w.(type) {
	case *bytes.Buffer:
		return w, nil, nil
	case *bufio.Writer:
		return v, v, nil
	}
	if bw, ok := dumpWriterPool.Get().(*bufio.Writer); ok && bw != nil {
		bw.Reset(w)
		return bw, bw, bw
	}
	bw := bufio.NewWriterSize(w, dumpWriterBufBytes)
	return bw, bw, bw
}

func releaseDumpWriter(bw *bufio.Writer) {
	if bw == nil || bw.Size() != dumpWriterBufBytes {
		return
	}
	bw.Reset(io.Discard)
	dumpWriterPool.Put(bw)
}

// DumpOptions configures repository dump stream generation.
type DumpOptions struct {
	StartRevision svn.Revnum
	EndRevision   svn.Revnum
	Incremental   bool
	UseDeltas     bool
}

// Dump writes a Subversion dumpfile stream for repository to writer.
func Dump(ctx context.Context, repository *Repository, writer io.Writer, options DumpOptions) error {
	if repository == nil {
		return svn.ErrIncorrectParams
	}
	return repository.Dump(ctx, writer, options)
}

// Dump writes the requested revision range, starting with a complete snapshot
// for a non-incremental range that starts after revision zero.
func (repository *Repository) Dump(ctx context.Context, writer io.Writer, options DumpOptions) error {
	if repository == nil || repository.fs == nil || isNilReportArg(writer) {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	youngest, err := repository.Youngest(ctx)
	if err != nil {
		return err
	}
	start, end := options.StartRevision, options.EndRevision
	if start == 0 && end == 0 {
		end = youngest
	}
	start = max(start, 0)
	if end < 0 {
		end = youngest
	}
	if start > end || end > youngest {
		return svn.NewError(svn.ErrIncorrectParams, fmt.Sprintf("invalid dump revision range %d:%d", start, end))
	}
	version := dumpFormatV2
	if options.UseDeltas {
		version = dumpFormatV3
	}
	uuid, err := repository.UUID(ctx)
	if err != nil {
		return err
	}
	out, flushBuf, pooled := acquireDumpWriter(writer)
	defer releaseDumpWriter(pooled)
	if _, err := fmt.Fprintf(out, "%s: %d\n\n%s: %s\n\n", dumpHeaderFormatVersion, version, dumpHeaderUUID, uuid); err != nil {
		return err
	}
	for revision := start; ; revision++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := repository.dumpRevision(ctx, out, revision, revision == start && !options.Incremental, options.UseDeltas); err != nil {
			return err
		}
		if revision == end {
			break
		}
	}
	if flushBuf != nil {
		return flushBuf.Flush()
	}
	return nil
}

func (repository *Repository) dumpRevision(ctx context.Context, writer io.Writer, revision svn.Revnum, snapshot, useDeltas bool) error {
	properties, err := repository.RevisionProps(ctx, revision)
	if err != nil {
		return err
	}
	if writeErr := writeDumpRevisionHeader(writer, revision, encodeDumpProperties(properties)); writeErr != nil {
		return writeErr
	}
	if revision == 0 {
		return nil
	}
	root, err := repository.fs.RevisionRoot(ctx, revision)
	if err != nil {
		return err
	}
	var changes map[string]fs.PathChange
	if snapshot {
		changes = make(map[string]fs.PathChange)
		if snapshotErr := collectDumpSnapshot(ctx, root, "/", changes, 0); snapshotErr != nil {
			return snapshotErr
		}
	} else {
		changes, err = root.PathsChanged(ctx)
		if err != nil {
			return err
		}
	}
	var pathStack [stackDumpKeySlots]string
	nodePaths := pathStack[:0]
	if len(changes) > len(pathStack) {
		nodePaths = make([]string, 0, len(changes))
	}
	for nodePath := range changes {
		nodePaths = append(nodePaths, nodePath)
	}
	slices.Sort(nodePaths)
	for _, nodePath := range nodePaths {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := repository.dumpNode(ctx, writer, revision, root, changes[nodePath], useDeltas); err != nil {
			return err
		}
	}
	return nil
}

func writeDumpRevisionHeader(writer io.Writer, revision svn.Revnum, propertyData []byte) error {
	if _, err := fmt.Fprintf(writer, "%s: %d\n%s: %d\n%s: %d\n\n", dumpHeaderRevisionNumber, revision, dumpHeaderPropContentLen, len(propertyData), dumpHeaderContentLen, len(propertyData)); err != nil {
		return err
	}
	if _, err := writer.Write(propertyData); err != nil {
		return err
	}
	_, err := io.WriteString(writer, "\n")
	return err
}

func collectDumpSnapshot(ctx context.Context, root fs.Root, directoryPath string, changes map[string]fs.PathChange, depth int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if depth > maxReposTreeDepth {
		return svn.NewError(svn.ErrFSCorrupt, "dump snapshot directory nesting exceeds maximum depth")
	}
	entries, err := root.DirEntries(ctx, directoryPath)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		nodePath := path.Join(directoryPath, entry.Name)
		changes[nodePath] = fs.PathChange{Path: nodePath, Kind: fs.ChangeAdd, NodeKind: entry.Kind, TextModified: entry.Kind == svn.NodeFile, PropsModified: true, CopyFromRev: svn.InvalidRevnum}
		if entry.Kind == svn.NodeDir {
			if err := collectDumpSnapshot(ctx, root, nodePath, changes, depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

func (repository *Repository) dumpNode(ctx context.Context, writer io.Writer, revision svn.Revnum, root fs.Root, change fs.PathChange, useDeltas bool) error {
	nodePath := "/" + strings.TrimPrefix(change.Path, "/")
	if err := writeDumpNodeHeader(writer, nodePath, change); err != nil {
		return err
	}
	if change.Kind == fs.ChangeDelete {
		_, err := io.WriteString(writer, "\n\n")
		return err
	}
	isFreshAdd := (change.Kind == fs.ChangeAdd || change.Kind == fs.ChangeReplace) && !change.CopyFromRev.IsValid()
	includeProperties := change.PropsModified || isFreshAdd
	includeText := change.NodeKind == svn.NodeFile && (change.TextModified || isFreshAdd)
	var propertyData []byte
	if includeProperties {
		properties, readErr := root.NodeProps(ctx, nodePath)
		if readErr != nil {
			return readErr
		}
		propertyData = encodeDumpProperties(properties)
	}
	var textLen int64
	var writeText func(io.Writer) error
	var deltaBuf spillbuf.Buffer
	defer func() { _ = deltaBuf.Close() }()
	if change.NodeKind == svn.NodeFile {
		var err error
		if textLen, writeText, err = repository.dumpFilePayload(ctx, writer, revision, root, nodePath, change, includeText, useDeltas, &deltaBuf); err != nil {
			return err
		}
	}
	return writeDumpNodeStream(writer, includeProperties, includeText, propertyData, textLen, writeText)
}

func writeDumpNodeHeader(writer io.Writer, nodePath string, change fs.PathChange) error {
	if _, err := fmt.Fprintf(writer, "%s: %s\n", dumpHeaderNodePath, strings.TrimPrefix(nodePath, "/")); err != nil {
		return err
	}
	if change.Kind != fs.ChangeDelete {
		if _, err := fmt.Fprintf(writer, "%s: %s\n", dumpHeaderNodeKind, change.NodeKind); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(writer, "%s: %s\n", dumpHeaderNodeAction, dumpAction(change.Kind)); err != nil {
		return err
	}
	if change.CopyFromRev.IsValid() && change.CopyFromPath != "" {
		if _, err := fmt.Fprintf(writer, "%s: %d\n%s: %s\n", dumpHeaderCopyfromRev, change.CopyFromRev, dumpHeaderCopyfromPath, strings.TrimPrefix(change.CopyFromPath, "/")); err != nil {
			return err
		}
	}
	return nil
}

func (repository *Repository) dumpFilePayload(ctx context.Context, writer io.Writer, revision svn.Revnum, root fs.Root, nodePath string, change fs.PathChange, includeText, useDeltas bool, deltaBuf *spillbuf.Buffer) (int64, func(io.Writer) error, error) {
	if !includeText {
		if !change.CopyFromRev.IsValid() {
			return 0, nil, nil
		}
		md5Sum, sha1Sum, _, err := dumpFileMetadata(ctx, root, nodePath)
		if err != nil {
			return 0, nil, err
		}
		if _, err := fmt.Fprintf(writer, "%s: %s\n%s: %s\n", dumpHeaderCopySourceMD5, md5Sum.Hex(), dumpHeaderCopySourceSHA, sha1Sum.Hex()); err != nil {
			return 0, nil, err
		}
		return 0, nil, nil
	}
	textLen, writeText, md5Sum, sha1Sum, err := repository.prepareDumpFileText(ctx, writer, revision, root, nodePath, change, useDeltas, deltaBuf)
	if err != nil {
		return 0, nil, err
	}
	if _, err := fmt.Fprintf(writer, "%s: %s\n%s: %s\n", dumpHeaderTextContentMD5, md5Sum.Hex(), dumpHeaderTextContentSHA, sha1Sum.Hex()); err != nil {
		return 0, nil, err
	}
	if useDeltas {
		if _, err := fmt.Fprintf(writer, "%s: %s\n", dumpHeaderTextDelta, dumpBoolTrue); err != nil {
			return 0, nil, err
		}
	}
	return textLen, writeText, nil
}

func (repository *Repository) prepareDumpFileText(ctx context.Context, writer io.Writer, revision svn.Revnum, root fs.Root, nodePath string, change fs.PathChange, useDeltas bool, deltaBuf *spillbuf.Buffer) (int64, func(io.Writer) error, *svn.Checksum, *svn.Checksum, error) {
	md5Sum, sha1Sum, knownLen, err := dumpFileMetadata(ctx, root, nodePath)
	if err != nil {
		return 0, nil, nil, nil, err
	}
	if useDeltas {
		deltaBuf.Pattern = dumpSpillPattern
		if encodeErr := repository.encodeDumpDelta(ctx, writer, revision, root, nodePath, change, deltaBuf); encodeErr != nil {
			return 0, nil, nil, nil, encodeErr
		}
		reader, readerErr := deltaBuf.Reader()
		if readerErr != nil {
			return 0, nil, nil, nil, fmt.Errorf("open staged dump delta: %w", readerErr)
		}
		return deltaBuf.Size(), func(out io.Writer) error {
			_, copyErr := io.Copy(out, reader)
			return copyErr
		}, md5Sum, sha1Sum, nil
	}
	textLen := knownLen
	if textLen < 0 {
		textLen, err = root.FileLength(ctx, nodePath)
		if err != nil {
			return 0, nil, nil, nil, err
		}
		if textLen < 0 {
			return 0, nil, nil, nil, svn.NewError(svn.ErrFSCorrupt, "negative file length for "+nodePath)
		}
	}
	return textLen, func(out io.Writer) error {
		return root.FileContents(ctx, nodePath, out)
	}, md5Sum, sha1Sum, nil
}

// dumpFileMetadata resolves MD5, SHA-1, and (when stored on an FSFS node-rev)
// expanded size in a single tree lookup instead of three separate nodeAt walks.
func dumpFileMetadata(ctx context.Context, root fs.Root, nodePath string) (*svn.Checksum, *svn.Checksum, int64, error) {
	fsRoot, ok := root.(*fsfs.Root)
	if !ok {
		md5Sum, sha1Sum, err := fileChecksums(ctx, root, nodePath)
		return md5Sum, sha1Sum, -1, err
	}
	node, err := fsRoot.NodeRevisionAt(ctx, nodePath)
	if err != nil {
		return nil, nil, 0, err
	}
	if node.Kind != svn.NodeFile {
		return nil, nil, 0, svn.NewError(svn.ErrFSNotFile, nodePath+" is not a file")
	}
	if node.Text == nil {
		md5Empty, sha1Empty := svn.EmptyMD5, svn.EmptySHA1
		return &md5Empty, &sha1Empty, 0, nil
	}
	if node.Text.MD5 == "" || node.Text.SHA1 == "" {
		md5Sum, sha1Sum, sumErr := fileChecksums(ctx, root, nodePath)
		return md5Sum, sha1Sum, -1, sumErr
	}
	md5Sum, err := svn.ParseChecksumHex(svn.ChecksumMD5, node.Text.MD5)
	if err != nil {
		return nil, nil, 0, err
	}
	sha1Sum, err := svn.ParseChecksumHex(svn.ChecksumSHA1, node.Text.SHA1)
	if err != nil {
		return nil, nil, 0, err
	}
	return &md5Sum, &sha1Sum, node.Text.ExpandedSize, nil
}

func fileChecksums(ctx context.Context, root fs.Root, nodePath string) (*svn.Checksum, *svn.Checksum, error) {
	md5Sum, err := root.FileChecksum(ctx, nodePath, svn.ChecksumMD5)
	if err != nil {
		return nil, nil, err
	}
	sha1Sum, err := root.FileChecksum(ctx, nodePath, svn.ChecksumSHA1)
	if err != nil {
		return nil, nil, err
	}
	if md5Sum == nil || sha1Sum == nil {
		return nil, nil, svn.NewError(svn.ErrFSCorrupt, "missing file checksum for "+nodePath)
	}
	return md5Sum, sha1Sum, nil
}

func (repository *Repository) openDumpDeltaBase(ctx context.Context, writer io.Writer, revision svn.Revnum, nodePath string, change fs.PathChange) (fs.Root, string, error) {
	sourcePath := nodePath
	sourceRevision := revision - 1
	if change.CopyFromRev.IsValid() {
		sourceRevision, sourcePath = change.CopyFromRev, change.CopyFromPath
	}
	if change.Kind != fs.ChangeModify && !change.CopyFromRev.IsValid() {
		return nil, sourcePath, nil
	}
	sourceRoot, err := repository.fs.RevisionRoot(ctx, sourceRevision)
	if err != nil {
		return nil, "", err
	}
	baseMD5, baseSHA1, _, err := dumpFileMetadata(ctx, sourceRoot, sourcePath)
	if err != nil {
		return nil, "", err
	}
	if _, err := fmt.Fprintf(writer, "%s: %s\n%s: %s\n", dumpHeaderDeltaBaseMD5, baseMD5.Hex(), dumpHeaderDeltaBaseSHA, baseSHA1.Hex()); err != nil {
		return nil, "", err
	}
	return sourceRoot, sourcePath, nil
}

func (repository *Repository) encodeDumpDelta(ctx context.Context, writer io.Writer, revision svn.Revnum, root fs.Root, nodePath string, change fs.PathChange, dst io.Writer) error {
	sourceRoot, sourcePath, err := repository.openDumpDeltaBase(ctx, writer, revision, nodePath, change)
	if err != nil {
		return err
	}
	encoder, err := delta.NewEncoder(dst, dumpDeltaSvndiffV1)
	if err != nil {
		return err
	}
	windows, err := root.GetFileDelta(ctx, sourceRoot, sourcePath, nodePath)
	if err != nil {
		return err
	}
	if closer, ok := windows.(io.Closer); ok {
		defer func() { _ = closer.Close() }()
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		window, winErr := windows.NextWindow()
		if errors.Is(winErr, io.EOF) {
			break
		}
		if winErr != nil {
			return winErr
		}
		if window == nil {
			return svn.NewError(svn.ErrSvndiffCorruptWindow, "nil delta window for "+nodePath)
		}
		if err := encoder.WriteWindow(*window); err != nil {
			return err
		}
	}
	return encoder.Close()
}

func writeDumpNodeStream(writer io.Writer, includeProperties, includeText bool, propertyData []byte, textLen int64, writeText func(io.Writer) error) error {
	if includeProperties {
		if _, err := fmt.Fprintf(writer, "%s: %d\n", dumpHeaderPropContentLen, len(propertyData)); err != nil {
			return err
		}
	}
	if includeText {
		if _, err := fmt.Fprintf(writer, "%s: %d\n", dumpHeaderTextContentLen, textLen); err != nil {
			return err
		}
	}
	if total := int64(len(propertyData)) + textLen; total != 0 {
		if _, err := fmt.Fprintf(writer, "%s: %d\n", dumpHeaderContentLen, total); err != nil {
			return err
		}
	}
	if _, err := io.WriteString(writer, "\n"); err != nil {
		return err
	}
	if _, err := writer.Write(propertyData); err != nil {
		return err
	}
	if writeText != nil {
		if err := writeText(writer); err != nil {
			return err
		}
	}
	_, err := io.WriteString(writer, "\n\n")
	return err
}

func dumpAction(kind fs.ChangeKind) string {
	if kind == fs.ChangeModify {
		return dumpActionChange
	}
	return string(kind)
}

func encodeDumpProperties(properties svn.Props) []byte {
	if len(properties) == 0 {
		return []byte(dumpPropsEnd)
	}
	var data bytes.Buffer
	approx := len(dumpPropsEnd)
	for name, val := range properties {
		approx += len(name) + len(val) + dumpPropOverhead
	}
	data.Grow(approx)
	var keyStack [stackDumpKeySlots]string
	names := keyStack[:0]
	if len(properties) > len(keyStack) {
		names = make([]string, 0, len(properties))
	}
	for name := range properties {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		value := properties[name]
		hdr := data.AvailableBuffer()
		hdr = append(hdr, 'K', ' ')
		hdr = strconv.AppendInt(hdr, int64(len(name)), dumpDecimalBase)
		hdr = append(hdr, '\n')
		hdr = append(hdr, name...)
		hdr = append(hdr, '\n', 'V', ' ')
		hdr = strconv.AppendInt(hdr, int64(len(value)), dumpDecimalBase)
		hdr = append(hdr, '\n')
		data.Write(hdr)
		data.Write(value)
		data.WriteByte('\n')
	}
	data.WriteString(dumpPropsEnd)
	return data.Bytes()
}
