package repos

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/svn"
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
	return repository.Dump(ctx, writer, options)
}

// Dump writes the requested revision range, starting with a complete snapshot
// for a non-incremental range that starts after revision zero.
func (repository *Repository) Dump(ctx context.Context, writer io.Writer, options DumpOptions) error {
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
		return fmt.Errorf("%w: invalid dump revision range %d:%d", svn.ErrIncorrectParams, start, end)
	}
	version := 2
	if options.UseDeltas {
		version = 3
	}
	uuid, err := repository.UUID(ctx)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(writer, "SVN-fs-dump-format-version: %d\n\nUUID: %s\n\n", version, uuid); err != nil {
		return errctx.Wrap("write dump header", err)
	}
	for revision := start; revision <= end; revision++ {
		if err := ctx.Err(); err != nil {
			return errctx.Wrap("dump revision", err)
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
		return errctx.Wrap("open dump revision root", err)
	}
	var changes map[string]fs.PathChange
	if snapshot {
		changes = make(map[string]fs.PathChange)
		if snapshotErr := collectDumpSnapshot(ctx, root, "/", changes); snapshotErr != nil {
			return snapshotErr
		}
	} else {
		changes, err = root.PathsChanged(ctx)
		if err != nil {
			return errctx.Wrap("read changed paths for dump", err)
		}
	}
	paths := make([]string, 0, len(changes))
	for nodePath := range changes {
		paths = append(paths, nodePath)
	}
	sort.Strings(paths)
	for _, nodePath := range paths {
		if err := repository.dumpNode(ctx, writer, revision, root, changes[nodePath], useDeltas); err != nil {
			return err
		}
	}
	return nil
}

func writeDumpRevisionHeader(writer io.Writer, revision svn.Revnum, propertyData []byte) error {
	if _, err := fmt.Fprintf(writer, "Revision-number: %d\nProp-content-length: %d\nContent-length: %d\n\n", revision, len(propertyData), len(propertyData)); err != nil {
		return errctx.Wrap("write dump revision header", err)
	}
	if _, err := writer.Write(propertyData); err != nil {
		return errctx.Wrap("write dump revision properties", err)
	}
	_, err := io.WriteString(writer, "\n")
	return errctx.Wrap("write dump revision separator", err)
}

func collectDumpSnapshot(ctx context.Context, root fs.Root, directoryPath string, changes map[string]fs.PathChange) error {
	entries, err := root.DirEntries(ctx, directoryPath)
	if err != nil {
		return errctx.Wrap("list dump snapshot directory", err)
	}
	for _, entry := range entries {
		nodePath := path.Join(directoryPath, entry.Name)
		changes[nodePath] = fs.PathChange{Path: nodePath, Kind: fs.ChangeAdd, NodeKind: entry.Kind, TextModified: entry.Kind == svn.NodeFile, PropsModified: true, CopyFromRev: svn.InvalidRevnum}
		if entry.Kind == svn.NodeDir {
			if err := collectDumpSnapshot(ctx, root, nodePath, changes); err != nil {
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
	var textData []byte
	if change.NodeKind == svn.NodeFile {
		var err error
		if textData, err = repository.dumpFilePayload(ctx, writer, revision, root, nodePath, change, includeText, useDeltas); err != nil {
			return err
		}
	}
	return writeDumpNodeBody(writer, includeProperties, includeText, propertyData, textData)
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

func (repository *Repository) dumpFilePayload(ctx context.Context, writer io.Writer, revision svn.Revnum, root fs.Root, nodePath string, change fs.PathChange, includeText, useDeltas bool) ([]byte, error) {
	if !includeText {
		if !change.CopyFromRev.IsValid() {
			return nil, nil
		}
		md5Sum, sha1Sum, err := fileChecksums(ctx, root, nodePath)
		if err != nil {
			return nil, err
		}
		if _, err := fmt.Fprintf(writer, "Text-copy-source-md5: %s\nText-copy-source-sha1: %s\n", md5Sum.Hex(), sha1Sum.Hex()); err != nil {
			return nil, fmt.Errorf("write copy source checksums: %w", err)
		}
		return nil, nil
	}
	textData, md5Sum, sha1Sum, err := repository.prepareDumpFileText(ctx, writer, revision, root, nodePath, change, useDeltas)
	if err != nil {
		return nil, err
	}
	if _, err := fmt.Fprintf(writer, "Text-content-md5: %s\nText-content-sha1: %s\n", md5Sum.Hex(), sha1Sum.Hex()); err != nil {
		return nil, fmt.Errorf("write text checksums: %w", err)
	}
	if useDeltas {
		if _, err := fmt.Fprintln(writer, "Text-delta: true"); err != nil {
			return nil, fmt.Errorf("write Text-delta: %w", err)
		}
	}
	return textData, nil
}

func (repository *Repository) prepareDumpFileText(ctx context.Context, writer io.Writer, revision svn.Revnum, root fs.Root, nodePath string, change fs.PathChange, useDeltas bool) ([]byte, *svn.Checksum, *svn.Checksum, error) {
	if useDeltas {
		textData, err := repository.encodeDumpDelta(ctx, writer, revision, root, nodePath, change)
		if err != nil {
			return nil, nil, nil, err
		}
		md5Sum, sha1Sum, err := fileChecksums(ctx, root, nodePath)
		if err != nil {
			return nil, nil, nil, err
		}
		return textData, md5Sum, sha1Sum, nil
	}
	var content bytes.Buffer
	if err := root.FileContents(ctx, nodePath, &content); err != nil {
		return nil, nil, nil, fmt.Errorf("read dump file %s: %w", nodePath, err)
	}
	textData := content.Bytes()
	m, s := svn.Sum(svn.ChecksumMD5, textData), svn.Sum(svn.ChecksumSHA1, textData)
	return textData, &m, &s, nil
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

func (repository *Repository) encodeDumpDelta(ctx context.Context, writer io.Writer, revision svn.Revnum, root fs.Root, nodePath string, change fs.PathChange) ([]byte, error) {
	sourceRoot, sourcePath, err := repository.openDumpDeltaBase(ctx, writer, revision, nodePath, change)
	if err != nil {
		return nil, err
	}
	var encoded bytes.Buffer
	encoder, err := delta.NewEncoder(&encoded, 1)
	if err != nil {
		return nil, fmt.Errorf("create delta encoder: %w", err)
	}
	windows, err := root.GetFileDelta(ctx, sourceRoot, sourcePath, nodePath)
	if err != nil {
		return nil, fmt.Errorf("get file delta %s: %w", nodePath, err)
	}
	for {
		window, winErr := windows.NextWindow()
		if errors.Is(winErr, io.EOF) {
			break
		}
		if winErr != nil {
			return nil, fmt.Errorf("read delta window %s: %w", nodePath, winErr)
		}
		if err := encoder.WriteWindow(*window); err != nil {
			return nil, fmt.Errorf("encode delta window %s: %w", nodePath, err)
		}
	}
	if err := encoder.Close(); err != nil {
		return nil, fmt.Errorf("close delta encoder: %w", err)
	}
	return encoded.Bytes(), nil
}

func writeDumpNodeBody(writer io.Writer, includeProperties, includeText bool, propertyData, textData []byte) error {
	if includeProperties {
		if _, err := fmt.Fprintf(writer, "Prop-content-length: %d\n", len(propertyData)); err != nil {
			return fmt.Errorf("write Prop-content-length: %w", err)
		}
	}
	if includeText {
		if _, err := fmt.Fprintf(writer, "Text-content-length: %d\n", len(textData)); err != nil {
			return fmt.Errorf("write Text-content-length: %w", err)
		}
	}
	if total := len(propertyData) + len(textData); total != 0 {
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
	if _, err := writer.Write(textData); err != nil {
		return fmt.Errorf("write dump text: %w", err)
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
	keys := make([]string, 0, len(properties))
	for name := range properties {
		keys = append(keys, name)
	}
	sort.Strings(keys)
	for _, name := range keys {
		value := properties[name]
		fmt.Fprintf(&data, "K %d\n%s\nV %d\n", len(name), name, len(value))
		data.Write(value)
		data.WriteByte('\n')
	}
	data.WriteString("PROPS-END\n")
	return data.Bytes()
}
