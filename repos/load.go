package repos

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/hashfile"
)

const (
	maxDumpRecordBytes = 256 << 20
	maxDumpHeaders     = 64
)

// UUIDAction controls how Load handles a UUID header in a dump stream.
type UUIDAction string

// UUIDDefault adopts the dump UUID only in an empty repository. UUIDIgnore
// keeps the existing UUID, and UUIDForce always adopts the dump UUID.
const (
	UUIDDefault UUIDAction = "default"
	UUIDIgnore  UUIDAction = "ignore"
	UUIDForce   UUIDAction = "force"
)

// LoadOptions configures Subversion dumpfile loading.
type LoadOptions struct {
	ParentDir string
	UUID      UUIDAction
}

type dumpRecord struct {
	headers map[string]string
	content []byte
}

type loadRevision struct {
	number      svn.Revnum
	properties  svn.Props
	transaction fs.Txn
	root        fs.TxnRoot
}

// Load applies a Subversion dumpfile stream from reader into repository.
func Load(ctx context.Context, repository *Repository, reader io.Reader, options LoadOptions) error {
	return repository.Load(ctx, reader, options)
}

func (repository *Repository) validateLoadOptions(ctx context.Context, options *LoadOptions) (string, svn.Revnum, error) {
	parentDir := cleanCommitPath(options.ParentDir)
	if options.ParentDir == "" {
		parentDir = "/"
	}
	if options.UUID == "" {
		options.UUID = UUIDDefault
	}
	if options.UUID != UUIDDefault && options.UUID != UUIDIgnore && options.UUID != UUIDForce {
		return "", svn.InvalidRevnum, fmt.Errorf("%w: invalid UUID action %q", svn.ErrIncorrectParams, options.UUID)
	}
	youngest, err := repository.Youngest(ctx)
	if err != nil {
		return "", svn.InvalidRevnum, err
	}
	if parentDir == "/" {
		return parentDir, youngest, nil
	}
	root, _, err := repository.Root(ctx, youngest)
	if err != nil {
		return "", svn.InvalidRevnum, err
	}
	kind, err := root.CheckPath(ctx, parentDir)
	if err != nil {
		return "", svn.InvalidRevnum, fmt.Errorf("check load parent %s: %w", parentDir, err)
	}
	if kind != svn.NodeDir {
		return "", svn.InvalidRevnum, fmt.Errorf("%w: load parent %s", svn.ErrFSNotDirectory, parentDir)
	}
	return parentDir, youngest, nil
}

// Load reads a Subversion dumpfile stream from input and commits its revisions.
func (repository *Repository) Load(ctx context.Context, input io.Reader, options LoadOptions) error {
	parentDir, youngest, err := repository.validateLoadOptions(ctx, &options)
	if err != nil {
		return err
	}
	state := loadState{
		repo:        repository,
		parentDir:   parentDir,
		uuidAction:  options.UUID,
		youngest:    youngest,
		revisionMap: make(map[svn.Revnum]svn.Revnum),
	}
	buffered := bufio.NewReader(input)
	for {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return abortLoad(ctx, state.current, fmt.Errorf("load canceled: %w", ctxErr))
		}
		record, readErr := readDumpRecord(buffered)
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return abortLoad(ctx, state.current, readErr)
		}
		if handleErr := state.handleRecord(ctx, record); handleErr != nil {
			return abortLoad(ctx, state.current, handleErr)
		}
	}
	if state.current != nil && state.current.transaction != nil {
		return repository.finishLoadRevision(ctx, state.current, state.revisionMap)
	}
	return nil
}

type loadState struct {
	repo        *Repository
	parentDir   string
	uuidAction  UUIDAction
	youngest    svn.Revnum
	version     int
	current     *loadRevision
	revisionMap map[svn.Revnum]svn.Revnum
}

func (s *loadState) handleRecord(ctx context.Context, record dumpRecord) error {
	switch {
	case record.headers["SVN-fs-dump-format-version"] != "":
		value := record.headers["SVN-fs-dump-format-version"]
		version, err := strconv.Atoi(value)
		if err != nil || version < 2 || version > 3 {
			return fmt.Errorf("%w: unsupported dump format %q", svn.ErrMalformedFile, value)
		}
		s.version = version
		return nil
	case record.headers["UUID"] != "":
		return s.repo.applyLoadUUID(ctx, record.headers["UUID"], s.uuidAction, s.youngest)
	case record.headers["Revision-number"] != "":
		return s.beginRevision(ctx, record)
	case record.headers["Node-path"] != "":
		if s.version == 0 || s.current == nil || s.current.transaction == nil {
			return fmt.Errorf("%w: node record outside a revision", svn.ErrMalformedFile)
		}
		return s.repo.applyLoadNode(ctx, s.current, record, s.parentDir, s.revisionMap)
	default:
		return fmt.Errorf("%w: unknown dump record", svn.ErrMalformedFile)
	}
}

func (s *loadState) beginRevision(ctx context.Context, record dumpRecord) error {
	if s.current != nil {
		if err := s.repo.finishLoadRevision(ctx, s.current, s.revisionMap); err != nil {
			return err
		}
		var err error
		if s.youngest, err = s.repo.Youngest(ctx); err != nil {
			return err
		}
	}
	value := record.headers["Revision-number"]
	number, parseErr := strconv.ParseInt(value, 10, 64)
	if parseErr != nil || number < 0 {
		return fmt.Errorf("%w: invalid revision number %q", svn.ErrMalformedFile, value)
	}
	properties, err := parseDumpProperties(record.content, false, nil)
	if err != nil {
		return err
	}
	s.current = &loadRevision{number: svn.Revnum(number), properties: properties}
	if number == 0 {
		if propErr := s.repo.replaceRevisionProperties(ctx, 0, properties); propErr != nil {
			return propErr
		}
		s.revisionMap[0] = 0
		return nil
	}
	return s.openLoadTransaction(ctx, properties)
}

func (s *loadState) openLoadTransaction(ctx context.Context, properties svn.Props) error {
	transaction, err := s.repo.fs.BeginTxn(ctx, s.youngest)
	if err != nil {
		return fmt.Errorf("begin load txn: %w", err)
	}
	root, err := transaction.Root(ctx)
	if err != nil {
		_ = transaction.Abort(ctx)
		return fmt.Errorf("open load txn root: %w", err)
	}
	s.current.transaction, s.current.root = transaction, root
	for name, propVal := range properties {
		if propErr := transaction.ChangeProperty(ctx, name, propVal); propErr != nil {
			return fmt.Errorf("set load txn prop %s: %w", name, propErr)
		}
	}
	return nil
}

func (repository *Repository) replaceRevisionProperties(ctx context.Context, revision svn.Revnum, properties svn.Props) error {
	current, err := repository.fs.RevisionProps(ctx, revision)
	if err != nil {
		return fmt.Errorf("read rev %d props: %w", revision, err)
	}
	for name := range current {
		if _, exists := properties[name]; !exists {
			if err := repository.fs.ChangeRevisionProp(ctx, revision, name, nil, nil, true); err != nil {
				return fmt.Errorf("delete rev %d prop %s: %w", revision, name, err)
			}
		}
	}
	for name, value := range properties {
		if !bytes.Equal(current[name], value) {
			if err := repository.fs.ChangeRevisionProp(ctx, revision, name, value, nil, true); err != nil {
				return fmt.Errorf("set rev %d prop %s: %w", revision, name, err)
			}
		}
	}
	return nil
}

func (repository *Repository) applyLoadNode(ctx context.Context, revision *loadRevision, record dumpRecord, parentDir string, revisions map[svn.Revnum]svn.Revnum) error {
	nodePath, err := joinLoadPath(parentDir, record.headers["Node-path"])
	if err != nil {
		return err
	}
	action := record.headers["Node-action"]
	if actionErr := applyLoadAction(ctx, revision, nodePath, action, record.headers, parentDir, revisions); actionErr != nil {
		return actionErr
	}
	if action == "delete" {
		return nil
	}
	propertyLength, err := dumpLength(record.headers, "Prop-content-length")
	if err != nil {
		return err
	}
	textLength, err := dumpLength(record.headers, "Text-content-length")
	if err != nil {
		return err
	}
	if propertyLength > len(record.content) || textLength > len(record.content)-propertyLength {
		return &svn.Error{Code: svn.ErrIncompleteData, Message: "node content is truncated"}
	}
	if propertyLength+textLength != len(record.content) {
		return fmt.Errorf("%w: node content lengths do not match Content-length", svn.ErrMalformedFile)
	}
	if propertyLength != 0 {
		if err := applyLoadProps(ctx, revision.root, nodePath, record.content[:propertyLength], record.headers["Prop-delta"] == "true"); err != nil {
			return err
		}
	}
	if textLength != 0 || record.headers["Text-content-length"] != "" {
		return applyLoadText(ctx, revision.root, nodePath, record.content[propertyLength:propertyLength+textLength], record.headers)
	}
	return nil
}

func applyLoadAction(ctx context.Context, revision *loadRevision, nodePath, action string, headers map[string]string, parentDir string, revisions map[svn.Revnum]svn.Revnum) error {
	switch action {
	case "":
		return fmt.Errorf("%w: node action is missing", svn.ErrMalformedFile)
	case "delete":
		if err := revision.root.Delete(ctx, nodePath); err != nil {
			return fmt.Errorf("delete %s: %w", nodePath, err)
		}
		return nil
	case "change":
		return nil
	case "replace":
		if err := revision.root.Delete(ctx, nodePath); err != nil {
			return fmt.Errorf("delete %s for replace: %w", nodePath, err)
		}
		return applyLoadAdd(ctx, revision, nodePath, headers, parentDir, revisions)
	case "add":
		return applyLoadAdd(ctx, revision, nodePath, headers, parentDir, revisions)
	default:
		return fmt.Errorf("%w: invalid node action %q", svn.ErrMalformedFile, action)
	}
}

func applyLoadAdd(ctx context.Context, revision *loadRevision, nodePath string, headers map[string]string, parentDir string, revisions map[svn.Revnum]svn.Revnum) error {
	copyRevision, copyPathValue, err := parseCopyFromHeaders(headers, revisions)
	if err != nil {
		return err
	}
	if copyRevision.IsValid() {
		copyPath, err := joinLoadPath(parentDir, copyPathValue)
		if err != nil {
			return err
		}
		if err := revision.root.Copy(ctx, copyRevision, copyPath, nodePath); err != nil {
			return fmt.Errorf("copy %s@%d to %s: %w", copyPath, copyRevision, nodePath, err)
		}
		return nil
	}
	switch parseDumpNodeKind(headers["Node-kind"]) {
	case svn.NodeDir:
		if err := revision.root.MakeDir(ctx, nodePath); err != nil {
			return fmt.Errorf("mkdir %s: %w", nodePath, err)
		}
	case svn.NodeFile:
		if err := revision.root.MakeFile(ctx, nodePath); err != nil {
			return fmt.Errorf("mkfile %s: %w", nodePath, err)
		}
	case svn.NodeNone, svn.NodeUnknown, svn.NodeSymlink:
		return fmt.Errorf("%w: node kind is missing", svn.ErrMalformedFile)
	}
	return nil
}

func parseCopyFromHeaders(headers map[string]string, revisions map[svn.Revnum]svn.Revnum) (svn.Revnum, string, error) {
	copyPathValue := headers["Node-copyfrom-path"]
	revValue := headers["Node-copyfrom-rev"]
	if revValue == "" {
		if copyPathValue != "" {
			return svn.InvalidRevnum, "", fmt.Errorf("%w: copyfrom revision is missing", svn.ErrMalformedFile)
		}
		return svn.InvalidRevnum, "", nil
	}
	if copyPathValue == "" {
		return svn.InvalidRevnum, "", fmt.Errorf("%w: copyfrom path is missing", svn.ErrMalformedFile)
	}
	parsed, err := strconv.ParseInt(revValue, 10, 64)
	if err != nil || parsed < 0 {
		return svn.InvalidRevnum, "", fmt.Errorf("%w: invalid copyfrom revision %q", svn.ErrMalformedFile, revValue)
	}
	copyRevision := svn.Revnum(parsed)
	if mapped, found := revisions[copyRevision]; found {
		copyRevision = mapped
	}
	return copyRevision, copyPathValue, nil
}

func applyLoadProps(ctx context.Context, root fs.TxnRoot, nodePath string, raw []byte, deltaProps bool) error {
	current, err := root.NodeProps(ctx, nodePath)
	if err != nil {
		return fmt.Errorf("read props %s: %w", nodePath, err)
	}
	desired, err := parseDumpProperties(raw, deltaProps, current)
	if err != nil {
		return err
	}
	for name := range current {
		if _, exists := desired[name]; !exists {
			if err := root.ChangeNodeProp(ctx, nodePath, name, nil); err != nil {
				return fmt.Errorf("delete prop %s on %s: %w", name, nodePath, err)
			}
		}
	}
	for name, value := range desired {
		if !bytes.Equal(current[name], value) {
			if err := root.ChangeNodeProp(ctx, nodePath, name, value); err != nil {
				return fmt.Errorf("set prop %s on %s: %w", name, nodePath, err)
			}
		}
	}
	return nil
}

func applyLoadText(ctx context.Context, root fs.TxnRoot, nodePath string, text []byte, headers map[string]string) error {
	if headers["Text-delta"] == "true" {
		if err := applyLoadDelta(ctx, root, nodePath, text, headers); err != nil {
			return err
		}
	} else if err := root.ApplyText(ctx, nodePath, bytes.NewReader(text)); err != nil {
		return fmt.Errorf("apply text %s: %w", nodePath, err)
	}
	return verifyLoadChecksums(ctx, root, nodePath, headers)
}

func applyLoadDelta(ctx context.Context, root fs.TxnRoot, nodePath string, text []byte, headers map[string]string) error {
	decoder, err := delta.NewSvndiffReader(bytes.NewReader(text))
	if err != nil {
		return fmt.Errorf("decode text delta %s: %w", nodePath, err)
	}
	baseChecksum, err := parseDeltaBaseChecksum(headers)
	if err != nil {
		return err
	}
	handler, err := root.ApplyTextDelta(ctx, nodePath, baseChecksum)
	if err != nil {
		return fmt.Errorf("apply text delta %s: %w", nodePath, err)
	}
	for {
		window, winErr := decoder.NextWindow()
		if errors.Is(winErr, io.EOF) {
			break
		}
		if winErr != nil {
			return fmt.Errorf("read text delta window %s: %w", nodePath, winErr)
		}
		if err := handler.Window(window); err != nil {
			return fmt.Errorf("write text delta window %s: %w", nodePath, err)
		}
	}
	if err := handler.Close(); err != nil {
		return fmt.Errorf("close text delta %s: %w", nodePath, err)
	}
	return nil
}

func parseDeltaBaseChecksum(headers map[string]string) (*svn.Checksum, error) {
	for _, candidate := range []struct {
		name string
		kind svn.ChecksumKind
	}{{"Text-delta-base-md5", svn.ChecksumMD5}, {"Text-delta-base-sha1", svn.ChecksumSHA1}} {
		if value := headers[candidate.name]; value != "" {
			parsed, err := svn.ParseChecksumHex(candidate.kind, value)
			if err != nil {
				return nil, fmt.Errorf("parse %s: %w", candidate.name, err)
			}
			return &parsed, nil
		}
	}
	return nil, nil
}

func verifyLoadChecksums(ctx context.Context, root fs.TxnRoot, nodePath string, headers map[string]string) error {
	if headers["Text-content-md5"] == "" && headers["Text-content-sha1"] == "" {
		return nil
	}
	var actual bytes.Buffer
	if err := root.FileContents(ctx, nodePath, &actual); err != nil {
		return fmt.Errorf("read loaded file %s: %w", nodePath, err)
	}
	for _, candidate := range []struct {
		name string
		kind svn.ChecksumKind
	}{{"Text-content-md5", svn.ChecksumMD5}, {"Text-content-sha1", svn.ChecksumSHA1}} {
		if expected := headers[candidate.name]; expected != "" && svn.Sum(candidate.kind, actual.Bytes()).Hex() != expected {
			return fmt.Errorf("%w: text content for %s", svn.ErrChecksumMismatch, nodePath)
		}
	}
	return nil
}

func (repository *Repository) finishLoadRevision(ctx context.Context, revision *loadRevision, revisions map[svn.Revnum]svn.Revnum) error {
	if revision.transaction == nil {
		return nil
	}
	committed, err := revision.transaction.Commit(ctx, nil, false)
	// libsvn_repos/load-fs-vtable.c:1120-1137 clears post-publication errors.
	if !committed.IsValid() {
		return abortLoad(ctx, revision, err)
	}
	revisions[revision.number] = committed
	if date, exists := revision.properties["svn:date"]; exists {
		err = repository.fs.ChangeRevisionProp(ctx, committed, "svn:date", date, nil, true)
		return errctx.Wrap("restore loaded revision date", err)
	}
	return nil
}

func abortLoad(ctx context.Context, revision *loadRevision, err error) error {
	if revision != nil && revision.transaction != nil {
		_ = revision.transaction.Abort(ctx)
	}
	return err
}

// readDumpHeader consumes one line and reports whether it ends the header block.
func readDumpHeader(reader *bufio.Reader, headers map[string]string) (bool, error) {
	line, err := reader.ReadString('\n')
	if err != nil && line == "" {
		return false, errctx.Wrap("read dump header", err)
	}
	line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
	if line == "" {
		if len(headers) == 0 {
			return false, errctx.Wrap("read dump separator", err)
		}
		return true, nil
	}
	name, value, found := strings.Cut(line, ": ")
	if _, duplicate := headers[name]; !found || duplicate {
		return false, fmt.Errorf("%w: invalid dump header %q", svn.ErrMalformedFile, line)
	}
	if len(headers) >= maxDumpHeaders {
		return false, fmt.Errorf("%w: too many dump headers", svn.ErrMalformedFile)
	}
	headers[name] = value
	if err != nil {
		return false, svn.Wrap(svn.ErrIncompleteData, "dump header is truncated", err)
	}
	return false, nil
}

func readDumpRecord(reader *bufio.Reader) (dumpRecord, error) {
	headers := make(map[string]string)
	for {
		done, err := readDumpHeader(reader, headers)
		if err != nil {
			return dumpRecord{}, err
		}
		if done {
			break
		}
	}
	length, err := dumpLength(headers, "Content-length")
	if err != nil {
		return dumpRecord{}, err
	}
	if length > maxDumpRecordBytes {
		return dumpRecord{}, fmt.Errorf("%w: dump record exceeds %d bytes", svn.ErrMalformedFile, maxDumpRecordBytes)
	}
	content := make([]byte, length)
	if _, err := io.ReadFull(reader, content); err != nil {
		return dumpRecord{}, svn.Wrap(svn.ErrIncompleteData, "dump content is truncated", err)
	}
	return dumpRecord{headers: headers, content: content}, nil
}

func joinLoadPath(parentDir, value string) (string, error) {
	if value == "" || strings.HasPrefix(value, "/") || path.Clean(value) != value || value == "." || value == ".." || strings.HasPrefix(value, "../") {
		return "", fmt.Errorf("%w: non-canonical node path %q", svn.ErrMalformedFile, value)
	}
	joined := path.Join(parentDir, value)
	if parentDir != "/" && joined != parentDir && !strings.HasPrefix(joined, strings.TrimSuffix(parentDir, "/")+"/") {
		return "", fmt.Errorf("%w: node path escapes load parent", svn.ErrMalformedFile)
	}
	return joined, nil
}

func dumpLength(headers map[string]string, name string) (int, error) {
	value := headers[name]
	if value == "" {
		return 0, nil
	}
	length, err := strconv.ParseUint(value, 10, 31)
	if err != nil {
		return 0, fmt.Errorf("%w: invalid %s %q", svn.ErrMalformedFile, name, value)
	}
	return int(length), nil
}

func parseDumpProperties(data []byte, incremental bool, base svn.Props) (svn.Props, error) {
	if !bytes.HasSuffix(data, []byte("PROPS-END\n")) {
		return nil, fmt.Errorf("%w: property block has no PROPS-END", svn.ErrMalformedFile)
	}
	converted := append([]byte(nil), data[:len(data)-len("PROPS-END\n")]...)
	converted = append(converted, "END\n"...)
	if incremental {
		props, err := hashfile.ReadIncremental(bytes.NewReader(converted), base)
		return props, errctx.Wrap("read incremental dump properties", err)
	}
	props, err := hashfile.Read(bytes.NewReader(converted))
	return props, errctx.Wrap("read dump properties", err)
}

func parseDumpNodeKind(value string) svn.NodeKind {
	switch value {
	case "file":
		return svn.NodeFile
	case "dir":
		return svn.NodeDir
	default:
		return svn.NodeUnknown
	}
}
