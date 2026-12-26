package repos

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/fs/fsfs"
	"github.com/otuschhoff/go-svn/internal/spillbuf"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	dumpFormatV2       = 2
	dumpFormatV3       = 3
	dumpPropsEnd       = "PROPS-END\n"
	dumpSpillPattern   = "gosvn-dump-*"
	dumpDeltaSvndiffV1 = 1
	maxReposTreeDepth  = 1024
)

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
	if repository == nil || repository.fs == nil || writer == nil {
		return svn.ErrIncorrectParams
	}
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
	if _, err := fmt.Fprintf(writer, "SVN-fs-dump-format-version: %d\n\nUUID: %s\n\n", version, uuid); err != nil {
		return err
	}
	for revision := start; revision <= end; revision++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := repository.dumpRevision(ctx, writer, revision, revision == start && !options.Incremental, options.UseDeltas); err != nil {
			return err
		}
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
	for _, nodePath := range slices.Sorted(maps.Keys(changes)) {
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
	if _, err := fmt.Fprintf(writer, "Revision-number: %d\nProp-content-length: %d\nContent-length: %d\n\n", revision, len(propertyData), len(propertyData)); err != nil {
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
		if _, err := io.WriteString(writer, "\n\n"); err != nil {
			return fmt.Errorf("write dump delete separator: %w", err)
		}
		return nil
	}
	isFreshAdd := (change.Kind == fs.ChangeAdd || change.Kind == fs.ChangeReplace) && !change.CopyFromRev.IsValid()
	includeProperties := change.PropsModified || isFreshAdd
	includeText := change.NodeKind == svn.NodeFile && (change.TextModified || isFreshAdd)
	var propertyData []byte
	if includeProperties {
		properties, readErr := root.NodeProps(ctx, nodePath)
		if readErr != nil {
			return fmt.Errorf("read dump node props %s: %w", nodePath, readErr)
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
	if _, err := fmt.Fprintf(writer, "Node-path: %s\n", strings.TrimPrefix(nodePath, "/")); err != nil {
		return fmt.Errorf("write Node-path: %w", err)
	}
	if change.Kind != fs.ChangeDelete {
		if _, err := fmt.Fprintf(writer, "Node-kind: %s\n", change.NodeKind); err != nil {
			return fmt.Errorf("write Node-kind: %w", err)
		}
	}
	if _, err := fmt.Fprintf(writer, "Node-action: %s\n", dumpAction(change.Kind)); err != nil {
		return fmt.Errorf("write Node-action: %w", err)
	}
	if change.CopyFromRev.IsValid() && change.CopyFromPath != "" {
		if _, err := fmt.Fprintf(writer, "Node-copyfrom-rev: %d\nNode-copyfrom-path: %s\n", change.CopyFromRev, strings.TrimPrefix(change.CopyFromPath, "/")); err != nil {
			return fmt.Errorf("write Node-copyfrom: %w", err)
		}
	}
	return nil
}

func (repository *Repository) dumpFilePayload(ctx context.Context, writer io.Writer, revision svn.Revnum, root fs.Root, nodePath string, change fs.PathChange, includeText, useDeltas bool, deltaBuf *spillbuf.Buffer) (int64, func(io.Writer) error, error) {
	if !includeText {
		if !change.CopyFromRev.IsValid() {
			return 0, nil, nil
		}
		md5Sum, sha1Sum, err := fileChecksums(ctx, root, nodePath)
		if err != nil {
			return 0, nil, err
		}
		if _, err := fmt.Fprintf(writer, "Text-copy-source-md5: %s\nText-copy-source-sha1: %s\n", md5Sum.Hex(), sha1Sum.Hex()); err != nil {
			return 0, nil, fmt.Errorf("write copy source checksums: %w", err)
		}
		return 0, nil, nil
	}
	textLen, writeText, md5Sum, sha1Sum, err := repository.prepareDumpFileText(ctx, writer, revision, root, nodePath, change, useDeltas, deltaBuf)
	if err != nil {
		return 0, nil, err
	}
	if _, err := fmt.Fprintf(writer, "Text-content-md5: %s\nText-content-sha1: %s\n", md5Sum.Hex(), sha1Sum.Hex()); err != nil {
		return 0, nil, fmt.Errorf("write text checksums: %w", err)
	}
	if useDeltas {
		if _, err := fmt.Fprintln(writer, "Text-delta: true"); err != nil {
			return 0, nil, fmt.Errorf("write Text-delta: %w", err)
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
			if _, copyErr := io.Copy(out, reader); copyErr != nil {
				return fmt.Errorf("write dump delta %s: %w", nodePath, copyErr)
			}
			return nil
		}, md5Sum, sha1Sum, nil
	}
	textLen := knownLen
	if textLen < 0 {
		textLen, err = root.FileLength(ctx, nodePath)
		if err != nil {
			return 0, nil, nil, nil, fmt.Errorf("stat dump file %s: %w", nodePath, err)
		}
	}
	return textLen, func(out io.Writer) error {
		if streamErr := root.FileContents(ctx, nodePath, out); streamErr != nil {
			return fmt.Errorf("stream dump file %s: %w", nodePath, streamErr)
		}
		return nil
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
		return nil, nil, fmt.Errorf("md5 checksum %s: %w", nodePath, err)
	}
	sha1Sum, err := root.FileChecksum(ctx, nodePath, svn.ChecksumSHA1)
	if err != nil {
		return nil, nil, fmt.Errorf("sha1 checksum %s: %w", nodePath, err)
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
		return nil, "", fmt.Errorf("open delta base rev %d: %w", sourceRevision, err)
	}
	baseMD5, baseSHA1, err := fileChecksums(ctx, sourceRoot, sourcePath)
	if err != nil {
		return nil, "", err
	}
	if _, err := fmt.Fprintf(writer, "Text-delta-base-md5: %s\nText-delta-base-sha1: %s\n", baseMD5.Hex(), baseSHA1.Hex()); err != nil {
		return nil, "", fmt.Errorf("write delta base checksums: %w", err)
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
		return fmt.Errorf("create delta encoder: %w", err)
	}
	windows, err := root.GetFileDelta(ctx, sourceRoot, sourcePath, nodePath)
	if err != nil {
		return fmt.Errorf("get file delta %s: %w", nodePath, err)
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
			return fmt.Errorf("read delta window %s: %w", nodePath, winErr)
		}
		if window == nil {
			return svn.NewError(svn.ErrSvndiffCorruptWindow, "nil delta window for "+nodePath)
		}
		if err := encoder.WriteWindow(*window); err != nil {
			return fmt.Errorf("encode delta window %s: %w", nodePath, err)
		}
	}
	if err := encoder.Close(); err != nil {
		return fmt.Errorf("close delta encoder: %w", err)
	}
	return nil
}

func writeDumpNodeStream(writer io.Writer, includeProperties, includeText bool, propertyData []byte, textLen int64, writeText func(io.Writer) error) error {
	if includeProperties {
		if _, err := fmt.Fprintf(writer, "Prop-content-length: %d\n", len(propertyData)); err != nil {
			return fmt.Errorf("write Prop-content-length: %w", err)
		}
	}
	if includeText {
		if _, err := fmt.Fprintf(writer, "Text-content-length: %d\n", textLen); err != nil {
			return fmt.Errorf("write Text-content-length: %w", err)
		}
	}
	if total := int64(len(propertyData)) + textLen; total != 0 {
		if _, err := fmt.Fprintf(writer, "Content-length: %d\n", total); err != nil {
			return fmt.Errorf("write Content-length: %w", err)
		}
	}
	if _, err := io.WriteString(writer, "\n"); err != nil {
		return fmt.Errorf("write dump header end: %w", err)
	}
	if _, err := writer.Write(propertyData); err != nil {
		return fmt.Errorf("write dump props: %w", err)
	}
	if writeText != nil {
		if err := writeText(writer); err != nil {
			return err
		}
	}
	if _, err := io.WriteString(writer, "\n\n"); err != nil {
		return fmt.Errorf("write dump record end: %w", err)
	}
	return nil
}

func dumpAction(kind fs.ChangeKind) string {
	if kind == fs.ChangeModify {
		return "change"
	}
	return string(kind)
}

func encodeDumpProperties(properties svn.Props) []byte {
	var data bytes.Buffer
	for _, name := range slices.Sorted(maps.Keys(properties)) {
		value := properties[name]
		fmt.Fprintf(&data, "K %d\n%s\nV %d\n", len(name), name, len(value))
		data.Write(value)
		data.WriteByte('\n')
	}
	data.WriteString(dumpPropsEnd)
	return data.Bytes()
}
