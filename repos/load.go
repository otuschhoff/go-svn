package repos

import (
	"bufio"
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"errors"
	"fmt"
	"hash"
	"io"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/fs"
	svnprops "github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/hashfile"
)

const (
	maxDumpRecordBytes        = 256 << 20
	maxDumpHeaders            = 64
	maxDumpHeaderLineBytes    = 64 << 10
	initialDumpRecordAllocCap = 64 << 10
	loadReaderBufBytes        = 32 << 10
	dumpAbortTimeout          = 5 * time.Second
	hashfileEnd               = "END\n"
)

//nolint:gochecknoglobals // immutable zero-length io.Reader used to detach pooled Load bufio.Readers
var emptyLoadReader = bytes.NewReader(nil)

//nolint:gochecknoglobals // process-wide sync.Pool for 32 KiB buffered dump-stream readers
var loadReaderPool = sync.Pool{
	New: func() any { return bufio.NewReaderSize(emptyLoadReader, loadReaderBufBytes) },
}

func acquireLoadReader(r io.Reader) (*bufio.Reader, *bufio.Reader) {
	if br, ok := r.(*bufio.Reader); ok && br != nil {
		return br, nil
	}
	if br, ok := loadReaderPool.Get().(*bufio.Reader); ok && br != nil {
		br.Reset(r)
		return br, br
	}
	br := bufio.NewReaderSize(r, loadReaderBufBytes)
	return br, br
}

func releaseLoadReader(br *bufio.Reader) {
	if br == nil || br.Size() != loadReaderBufBytes {
		return
	}
	br.Reset(emptyLoadReader)
	loadReaderPool.Put(br)
}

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
	ParentDir         string
	UUID              UUIDAction
	StartRevision     svn.Revnum
	EndRevision       svn.Revnum
	ExplicitRange     bool
	IgnoreDates       bool
	UsePreCommitHook  bool
	UsePostCommitHook bool
	// Notify, if non-nil, is invoked after each committed dump revision.
	Notify func(originalRev, committedRev svn.Revnum) error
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
	if repository == nil {
		return svn.ErrIncorrectParams
	}
	return repository.Load(ctx, reader, options)
}

func normalizeLoadRange(options *LoadOptions) error {
	if !options.ExplicitRange {
		return nil
	}
	if options.StartRevision < svn.InvalidRevnum || options.EndRevision < svn.InvalidRevnum {
		return svn.NewError(svn.ErrIncorrectParams, fmt.Sprintf("invalid load revision range %d:%d", options.StartRevision, options.EndRevision))
	}
	if options.StartRevision == svn.InvalidRevnum {
		options.StartRevision = 0
	}
	if options.EndRevision != svn.InvalidRevnum && options.StartRevision > options.EndRevision {
		return svn.NewError(svn.ErrIncorrectParams, fmt.Sprintf("invalid load revision range %d:%d", options.StartRevision, options.EndRevision))
	}
	return nil
}

func (repository *Repository) validateLoadOptions(ctx context.Context, options *LoadOptions) (string, svn.Revnum, error) {
	if err := normalizeLoadRange(options); err != nil {
		return "", svn.InvalidRevnum, err
	}
	parentDir := cleanCommitPath(options.ParentDir)
	if options.ParentDir == "" {
		parentDir = "/"
	}
	if options.UUID == "" {
		options.UUID = UUIDDefault
	}
	if options.UUID != UUIDDefault && options.UUID != UUIDIgnore && options.UUID != UUIDForce {
		return "", svn.InvalidRevnum, svn.NewError(svn.ErrIncorrectParams, fmt.Sprintf("invalid UUID action %q", options.UUID))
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
		return "", svn.InvalidRevnum, svn.NewError(svn.ErrFSNotDirectory, "load parent "+parentDir)
	}
	return parentDir, youngest, nil
}

// Load reads a Subversion dumpfile stream from input and commits its revisions.
// Non-zero Text-content-md5/sha1, Text-delta-base-md5/sha1, and
// Text-copy-source-md5 headers are verified against target or copy-source
// content; valid-length all-zero hex digests act as Subversion wildcard
// sentinels (libsvn_subr/checksum.c:svn_checksum_parse_hex).
//
// Intentional boundary: Load remaps Node-copyfrom-rev headers across loaded and
// shifted histories, while preserving node property payloads (including raw
// svn:mergeinfo bytes) verbatim as recorded in the dumpstream without rewriting
// mergeinfo revision numbers or paths across shifted, selective (-r), or
// ParentDir imports.
func (repository *Repository) Load(ctx context.Context, input io.Reader, options LoadOptions) error {
	if repository == nil || repository.fs == nil || isNilReportArg(input) {
		return svn.ErrIncorrectParams
	}
	ctx = nonNilContext(ctx)
	parentDir, youngest, err := repository.validateLoadOptions(ctx, &options)
	if err != nil {
		return err
	}
	state := loadState{
		repo:        repository,
		parentDir:   parentDir,
		options:     options,
		youngest:    youngest,
		revisionMap: make(map[svn.Revnum]svn.Revnum),
	}
	buffered, pooled := acquireLoadReader(input)
	defer releaseLoadReader(pooled)
	for {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return abortLoad(ctx, state.current, ctxErr)
		}
		record, readErr := readDumpRecord(ctx, buffered)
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
		return repository.finishLoadRevisionWithOptions(ctx, state.current, state.revisionMap, &state.options)
	}
	return nil
}

type loadState struct {
	repo        *Repository
	parentDir   string
	options     LoadOptions
	youngest    svn.Revnum
	version     int
	current     *loadRevision
	skipCurrent bool
	revOffset   svn.Revnum
	revisionMap map[svn.Revnum]svn.Revnum
}

func (s *loadState) revisionOutOfRange(rev svn.Revnum) bool {
	if !s.options.ExplicitRange {
		return false
	}
	if rev < s.options.StartRevision {
		return true
	}
	return s.options.EndRevision != svn.InvalidRevnum && rev > s.options.EndRevision
}

func (s *loadState) flushCurrent(ctx context.Context) error {
	s.skipCurrent = false
	if s.current == nil {
		return nil
	}
	if err := s.repo.finishLoadRevisionWithOptions(ctx, s.current, s.revisionMap, &s.options); err != nil {
		return err
	}
	s.current = nil
	var err error
	s.youngest, err = s.repo.Youngest(ctx)
	return err
}

func (s *loadState) handleRecord(ctx context.Context, record dumpRecord) error {
	if value := record.headers[dumpHeaderFormatVersion]; value != "" {
		// Flush any open revision from an earlier concatenated dump stream before
		// parsing the next header or applying UUIDDefault against s.youngest.
		if err := s.flushCurrent(ctx); err != nil {
			return err
		}
		version, err := strconv.Atoi(value)
		if err != nil || version < dumpFormatV1 || version > dumpFormatV3 {
			return svn.NewError(svn.ErrMalformedFile, fmt.Sprintf("unsupported dump format %q", value))
		}
		s.version = version
		s.revOffset = 0
		return nil
	}
	if s.version == 0 {
		return svn.NewError(svn.ErrMalformedFile, "missing dump format version header")
	}
	switch {
	case record.headers[dumpHeaderUUID] != "":
		return s.repo.applyLoadUUID(ctx, record.headers[dumpHeaderUUID], s.options.UUID, s.youngest)
	case record.headers[dumpHeaderRevisionNumber] != "":
		return s.beginRevision(ctx, record)
	case record.headers[dumpHeaderNodePath] != "":
		if s.skipCurrent {
			return nil
		}
		if s.current == nil || s.current.transaction == nil {
			return svn.NewError(svn.ErrMalformedFile, "node record outside a revision")
		}
		return s.repo.applyLoadNode(ctx, s.current, record, s.version, s.parentDir, s.revisionMap, s.revOffset)
	default:
		return svn.NewError(svn.ErrMalformedFile, "unknown dump record")
	}
}

func (s *loadState) beginRevision(ctx context.Context, record dumpRecord) error {
	if err := s.flushCurrent(ctx); err != nil {
		return err
	}
	value := record.headers[dumpHeaderRevisionNumber]
	number, parseErr := strconv.ParseInt(value, 10, 64)
	if parseErr != nil || number < 0 {
		return svn.NewError(svn.ErrMalformedFile, fmt.Sprintf("invalid revision number %q", value))
	}
	rev := svn.Revnum(number)
	if s.revisionOutOfRange(rev) {
		s.skipCurrent = true
		return nil
	}
	properties, err := parseDumpProperties(record.content, false, nil)
	if err != nil {
		return err
	}
	if s.options.IgnoreDates {
		delete(properties, svnprops.Date)
	}
	s.current = &loadRevision{number: rev, properties: properties}
	if number == 0 {
		// libsvn_repos/load-fs-vtable.c:set_revision_property applies r0
		// revprops only when the destination repository is empty (youngest == 0),
		// preserving existing r0 revprops (svn:date, svnsync:*, etc.) on imports.
		if s.youngest == 0 {
			if propErr := s.repo.replaceRevisionProperties(ctx, 0, properties, s.options.IgnoreDates); propErr != nil {
				return propErr
			}
		}
		s.revisionMap[0] = 0
		return nil
	}
	// Ported from libsvn_repos/load-fs-vtable.c:new_revision_record (line 821):
	// recompute rev_offset before each non-zero revision against current youngest
	// so both shifted continuations and gapped dump streams map unmapped copyfrom
	// revisions accurately.
	s.revOffset = rev - (s.youngest + 1)
	return s.openLoadTransaction(ctx, properties)
}

func (s *loadState) openLoadTransaction(ctx context.Context, properties svn.Props) error {
	transaction, err := s.repo.fs.BeginTxn(ctx, s.youngest)
	if err != nil {
		return fmt.Errorf("begin load txn: %w", err)
	}
	root, err := transaction.Root(ctx)
	if err != nil {
		abortCtx, cancel := context.WithTimeout(withoutCancel(ctx), dumpAbortTimeout)
		_ = transaction.Abort(abortCtx)
		cancel()
		return fmt.Errorf("open load txn root: %w", err)
	}
	s.current.transaction, s.current.root = transaction, root
	var keyStack [stackMapKeySlots]string
	for _, name := range sortedMapKeys(properties, &keyStack) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if propErr := transaction.ChangeProperty(ctx, name, properties[name]); propErr != nil {
			return fmt.Errorf("set load txn prop %s: %w", name, propErr)
		}
	}
	return nil
}

func reconcileLoadedProps(ctx context.Context, current, desired svn.Props, apply func(name string, value []byte) error) error {
	var keyStack [stackMapKeySlots]string
	for _, name := range sortedMapKeys(current, &keyStack) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, exists := desired[name]; exists {
			continue
		}
		if err := apply(name, nil); err != nil {
			return err
		}
	}
	for _, name := range sortedMapKeys(desired, &keyStack) {
		if err := ctx.Err(); err != nil {
			return err
		}
		value := desired[name]
		// Check map presence explicitly: bytes.Equal(nil, []byte{}) is true, which
		// would otherwise silently drop newly added 0-byte properties on load.
		if cur, exists := current[name]; exists && bytes.Equal(cur, value) {
			continue
		}
		if err := apply(name, value); err != nil {
			return err
		}
	}
	return nil
}

func (repository *Repository) replaceRevisionProperties(ctx context.Context, revision svn.Revnum, properties svn.Props, keepExistingDate bool) error {
	current, err := repository.fs.RevisionProps(ctx, revision)
	if err != nil {
		return fmt.Errorf("read rev %d props: %w", revision, err)
	}
	if keepExistingDate {
		if existingDate, ok := current[svnprops.Date]; ok {
			properties = properties.Clone()
			properties[svnprops.Date] = existingDate
		}
	}
	return reconcileLoadedProps(ctx, current, properties, func(name string, value []byte) error {
		if changeErr := repository.fs.ChangeRevisionProp(ctx, revision, name, value, nil, true); changeErr != nil {
			if value == nil {
				return fmt.Errorf("delete rev %d prop %s: %w", revision, name, changeErr)
			}
			return fmt.Errorf("set rev %d prop %s: %w", revision, name, changeErr)
		}
		return nil
	})
}

func (repository *Repository) applyLoadNode(ctx context.Context, revision *loadRevision, record dumpRecord, formatVersion int, parentDir string, revisions map[svn.Revnum]svn.Revnum, revOffset svn.Revnum) error {
	nodePath, err := joinLoadPath(parentDir, record.headers[dumpHeaderNodePath])
	if err != nil {
		return err
	}
	action := record.headers[dumpHeaderNodeAction]
	if actionErr := repository.applyLoadAction(ctx, revision, nodePath, action, record.headers, parentDir, revisions, revOffset); actionErr != nil {
		return actionErr
	}
	if action == dumpActionDelete {
		return nil
	}
	propertyLength, textLength, hasText, err := nodeContentSplit(record, formatVersion)
	if err != nil {
		return err
	}
	if propertyLength != 0 {
		if err := applyLoadProps(ctx, revision.root, nodePath, record.content[:propertyLength], record.headers[dumpHeaderPropDelta] == dumpBoolTrue); err != nil {
			return err
		}
	}
	if hasText {
		return applyLoadText(ctx, revision.root, nodePath, record.content[propertyLength:propertyLength+textLength], record.headers)
	}
	return nil
}

// nodeContentSplit determines property and text byte slices for a node record.
// Format v1 (notes/dump-load-format.txt) omitted Prop-content-length and
// Text-content-length, placing a PROPS-END-terminated hash directly before the
// node's fulltext inside Content-length.
func nodeContentSplit(record dumpRecord, formatVersion int) (int, int, bool, error) {
	hasPropHeader := record.headers[dumpHeaderPropContentLen] != ""
	hasTextHeader := record.headers[dumpHeaderTextContentLen] != ""
	if formatVersion == dumpFormatV1 && !hasPropHeader && !hasTextHeader && len(record.content) > 0 {
		propLen, err := v1PropBlockLen(record.content)
		if err != nil {
			return 0, 0, false, err
		}
		textLen := len(record.content) - propLen
		kind := parseDumpNodeKind(record.headers[dumpHeaderNodeKind])
		if textLen > 0 && kind == svn.NodeDir {
			return 0, 0, false, svn.NewError(svn.ErrMalformedFile, "directory node has unexpected text content")
		}
		return propLen, textLen, textLen > 0 || kind == svn.NodeFile, nil
	}
	propLen, err := dumpLength(record.headers, dumpHeaderPropContentLen)
	if err != nil {
		return 0, 0, false, err
	}
	textLen, err := dumpLength(record.headers, dumpHeaderTextContentLen)
	if err != nil {
		return 0, 0, false, err
	}
	if propLen > len(record.content) || textLen > len(record.content)-propLen {
		return 0, 0, false, svn.NewError(svn.ErrIncompleteData, "node content is truncated")
	}
	if propLen+textLen != len(record.content) {
		return 0, 0, false, svn.NewError(svn.ErrMalformedFile, "node content lengths do not match Content-length")
	}
	return propLen, textLen, textLen != 0 || hasTextHeader, nil
}

// v1PropBlockLen scans a format-v1 property hash block from offset 0 through
// its terminating "PROPS-END\n" using exact K/V byte lengths so property
// values containing literal "PROPS-END\n" are never mis-split.
func v1PropBlockLen(data []byte) (int, error) {
	pos := 0
	for pos < len(data) {
		if bytes.HasPrefix(data[pos:], []byte(dumpPropsEnd)) {
			return pos + len(dumpPropsEnd), nil
		}
		var err error
		if pos, err = skipV1HashEntry(data, pos, 'K'); err != nil {
			return 0, err
		}
		if pos, err = skipV1HashEntry(data, pos, 'V'); err != nil {
			return 0, err
		}
	}
	return 0, svn.NewError(svn.ErrMalformedFile, "property block has no PROPS-END")
}

func skipV1HashEntry(data []byte, pos int, kind byte) (int, error) {
	nl := bytes.IndexByte(data[pos:], '\n')
	if nl < 3 || data[pos] != kind || data[pos+1] != ' ' {
		return 0, svn.NewError(svn.ErrMalformedFile, "invalid v1 property hash entry")
	}
	n, err := strconv.ParseUint(string(data[pos+2:pos+nl]), 10, 31)
	if err != nil {
		return 0, svn.NewError(svn.ErrMalformedFile, "invalid v1 property length")
	}
	valStart := pos + nl + 1
	// n fits in 31 bits (non-negative int on both 32- and 64-bit targets);
	// compare against remaining bytes before adding to avoid 32-bit overflow.
	if valStart >= len(data) || int(n) >= len(data)-valStart {
		return 0, svn.NewError(svn.ErrIncompleteData, "v1 property block is truncated")
	}
	valEnd := valStart + int(n)
	if data[valEnd] != '\n' {
		return 0, svn.NewError(svn.ErrIncompleteData, "v1 property block is truncated")
	}
	return valEnd + 1, nil
}

func (repository *Repository) applyLoadAction(ctx context.Context, revision *loadRevision, nodePath, action string, headers map[string]string, parentDir string, revisions map[svn.Revnum]svn.Revnum, revOffset svn.Revnum) error {
	switch action {
	case "":
		return svn.NewError(svn.ErrMalformedFile, "node action is missing")
	case dumpActionDelete:
		return revision.root.Delete(ctx, nodePath)
	case dumpActionChange:
		return nil
	case dumpActionReplace:
		if err := revision.root.Delete(ctx, nodePath); err != nil {
			return err
		}
		return repository.applyLoadAdd(ctx, revision, nodePath, headers, parentDir, revisions, revOffset)
	case dumpActionAdd:
		return repository.applyLoadAdd(ctx, revision, nodePath, headers, parentDir, revisions, revOffset)
	default:
		return svn.NewError(svn.ErrMalformedFile, fmt.Sprintf("invalid node action %q", action))
	}
}

func (repository *Repository) applyLoadAdd(ctx context.Context, revision *loadRevision, nodePath string, headers map[string]string, parentDir string, revisions map[svn.Revnum]svn.Revnum, revOffset svn.Revnum) error {
	copyRevision, copyPathValue, err := parseCopyFromHeaders(headers, revisions, revOffset)
	if err != nil {
		return err
	}
	if copyRevision.IsValid() {
		copyPath, err := joinLoadPath(parentDir, copyPathValue)
		if err != nil {
			return err
		}
		if err := repository.verifyCopySourceMD5(ctx, copyRevision, copyPath, nodePath, headers); err != nil {
			return err
		}
		if err := revision.root.Copy(ctx, copyRevision, copyPath, nodePath); err != nil {
			return fmt.Errorf("copy %s@%d to %s: %w", copyPath, copyRevision, nodePath, err)
		}
		return nil
	}
	switch parseDumpNodeKind(headers[dumpHeaderNodeKind]) {
	case svn.NodeDir:
		if err := revision.root.MakeDir(ctx, nodePath); err != nil {
			return fmt.Errorf("mkdir %s: %w", nodePath, err)
		}
	case svn.NodeFile:
		if err := revision.root.MakeFile(ctx, nodePath); err != nil {
			return fmt.Errorf("mkfile %s: %w", nodePath, err)
		}
	case svn.NodeNone, svn.NodeUnknown, svn.NodeSymlink:
		return svn.NewError(svn.ErrMalformedFile, "node kind is missing")
	}
	return nil
}

// verifyCopySourceMD5 enforces Text-copy-source-md5 when present and non-zero,
// matching Apache Subversion libsvn_repos/load-fs-vtable.c:maybe_add_with_history
// (which intentionally verifies only Text-copy-source-md5 and ignores
// Text-copy-source-sha1).
func (repository *Repository) verifyCopySourceMD5(ctx context.Context, copyRevision svn.Revnum, copyPath, nodePath string, headers map[string]string) error {
	wantMD5, err := parseNonZeroDumpChecksum(svn.ChecksumMD5, headers[dumpHeaderCopySourceMD5])
	if err != nil {
		return err
	}
	if wantMD5 == nil {
		return nil
	}
	srcRoot, err := repository.fs.RevisionRoot(ctx, copyRevision)
	if err != nil {
		return err
	}
	actual, err := srcRoot.FileChecksum(ctx, copyPath, svn.ChecksumMD5)
	if err != nil {
		return err
	}
	if actual == nil || !actual.Equal(*wantMD5) {
		actualHex := ""
		if actual != nil {
			actualHex = actual.Hex()
		}
		return svn.NewError(svn.ErrChecksumMismatch, fmt.Sprintf(
			"Copy source checksum mismatch on copy from '%s'@%d to '%s':\n   expected:  %s\n     actual:  %s\n",
			strings.TrimPrefix(copyPath, "/"), copyRevision, strings.TrimPrefix(nodePath, "/"), wantMD5.Hex(), actualHex,
		))
	}
	return nil
}

func parseCopyFromHeaders(headers map[string]string, revisions map[svn.Revnum]svn.Revnum, revOffset svn.Revnum) (svn.Revnum, string, error) {
	copyPathValue := headers[dumpHeaderCopyfromPath]
	revValue := headers[dumpHeaderCopyfromRev]
	if revValue == "" {
		if copyPathValue != "" {
			return svn.InvalidRevnum, "", svn.NewError(svn.ErrMalformedFile, "copyfrom revision is missing")
		}
		return svn.InvalidRevnum, "", nil
	}
	if copyPathValue == "" {
		return svn.InvalidRevnum, "", svn.NewError(svn.ErrMalformedFile, "copyfrom path is missing")
	}
	parsed, err := strconv.ParseInt(revValue, 10, 64)
	if err != nil || parsed < 0 {
		return svn.InvalidRevnum, "", svn.NewError(svn.ErrMalformedFile, fmt.Sprintf("invalid copyfrom revision %q", revValue))
	}
	copyRevision := svn.Revnum(parsed)
	if mapped, found := revisions[copyRevision]; found {
		return mapped, copyPathValue, nil
	}
	// Ported from libsvn_repos/load-fs-vtable.c:maybe_add_with_history:
	// adjust unmapped copyfrom revisions by revOffset when loading into a
	// shifted destination history (such as selective -r continuations).
	adjusted := copyRevision - revOffset
	if adjusted < 0 {
		return svn.InvalidRevnum, "", svn.NewError(svn.ErrFSNoSuchRevision, fmt.Sprintf("Relative source revision %d is not available in current repository", adjusted))
	}
	return adjusted, copyPathValue, nil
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
	return reconcileLoadedProps(ctx, current, desired, func(name string, value []byte) error {
		if changeErr := root.ChangeNodeProp(ctx, nodePath, name, value); changeErr != nil {
			if value == nil {
				return fmt.Errorf("delete prop %s on %s: %w", name, nodePath, changeErr)
			}
			return fmt.Errorf("set prop %s on %s: %w", name, nodePath, changeErr)
		}
		return nil
	})
}

func applyLoadText(ctx context.Context, root fs.TxnRoot, nodePath string, text []byte, headers map[string]string) error {
	if headers[dumpHeaderTextDelta] == dumpBoolTrue {
		if err := applyLoadDelta(ctx, root, nodePath, text, headers); err != nil {
			return err
		}
	} else if err := root.ApplyText(ctx, nodePath, bytes.NewReader(text)); err != nil {
		return err
	}
	return verifyLoadChecksums(ctx, root, nodePath, headers)
}

func applyLoadDelta(ctx context.Context, root fs.TxnRoot, nodePath string, text []byte, headers map[string]string) error {
	decoder, err := delta.NewSvndiffReader(bytes.NewReader(text))
	if err != nil {
		return fmt.Errorf("decode text delta %s: %w", nodePath, err)
	}
	if closer, ok := decoder.(io.Closer); ok {
		defer func() { _ = closer.Close() }()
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
		if err := ctx.Err(); err != nil {
			return err
		}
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

// parseNonZeroDumpChecksum parses a dumpfile hex digest, returning (nil, nil)
// when value is empty or all-zero hex (matching Apache Subversion
// libsvn_subr/checksum.c:svn_checksum_parse_hex wildcard semantics).
func parseNonZeroDumpChecksum(kind svn.ChecksumKind, value string) (*svn.Checksum, error) {
	if value == "" {
		return nil, nil //nolint:nilnil // absent dump checksum header means no verification requested
	}
	parsed, err := svn.ParseChecksumHex(kind, value)
	if err != nil {
		return nil, err
	}
	for _, b := range parsed.Digest {
		if b != 0 {
			return &parsed, nil
		}
	}
	return nil, nil //nolint:nilnil // all-zero Subversion checksum sentinel matches any content
}

func parseDeltaBaseChecksum(headers map[string]string) (*svn.Checksum, error) {
	for _, candidate := range [...]struct {
		name string
		kind svn.ChecksumKind
	}{{dumpHeaderDeltaBaseMD5, svn.ChecksumMD5}, {dumpHeaderDeltaBaseSHA, svn.ChecksumSHA1}} {
		parsed, err := parseNonZeroDumpChecksum(candidate.kind, headers[candidate.name])
		if err != nil {
			return nil, err
		}
		if parsed != nil {
			return parsed, nil
		}
	}
	return nil, nil //nolint:nilnil // omitted or all-zero base checksum skips base check
}

func verifyLoadChecksums(ctx context.Context, root fs.TxnRoot, nodePath string, headers map[string]string) error {
	expectedMD5, err := parseNonZeroDumpChecksum(svn.ChecksumMD5, headers[dumpHeaderTextContentMD5])
	if err != nil {
		return svn.NewError(svn.ErrChecksumMismatch, "invalid MD5 for "+nodePath)
	}
	expectedSHA1, err := parseNonZeroDumpChecksum(svn.ChecksumSHA1, headers[dumpHeaderTextContentSHA])
	if err != nil {
		return svn.NewError(svn.ErrChecksumMismatch, "invalid SHA-1 for "+nodePath)
	}
	if expectedMD5 == nil && expectedSHA1 == nil {
		return nil
	}
	// Fast path: FSFS transactions already compute and store MD5/SHA-1 during
	// ApplyText/ApplyTextDelta, avoiding a full-file protorev re-read on load.
	if summer, ok := root.(interface {
		FileChecksum(context.Context, string, svn.ChecksumKind) (*svn.Checksum, error)
	}); ok {
		return verifyStoredLoadChecksums(ctx, summer, nodePath, expectedMD5, expectedSHA1)
	}
	var writers []io.Writer
	var md5Hash, sha1Hash hash.Hash
	if expectedMD5 != nil {
		md5Hash = md5.New()
		writers = append(writers, md5Hash)
	}
	if expectedSHA1 != nil {
		sha1Hash = sha1.New()
		writers = append(writers, sha1Hash)
	}
	if err := root.FileContents(ctx, nodePath, io.MultiWriter(writers...)); err != nil {
		return err
	}
	var md5Buf [md5.Size]byte
	if md5Hash != nil && !bytes.Equal(md5Hash.Sum(md5Buf[:0]), expectedMD5.Digest) {
		return svn.NewError(svn.ErrChecksumMismatch, "text content for "+nodePath)
	}
	var sha1Buf [sha1.Size]byte
	if sha1Hash != nil && !bytes.Equal(sha1Hash.Sum(sha1Buf[:0]), expectedSHA1.Digest) {
		return svn.NewError(svn.ErrChecksumMismatch, "text content for "+nodePath)
	}
	return nil
}

func verifyStoredLoadChecksums(
	ctx context.Context,
	summer interface {
		FileChecksum(context.Context, string, svn.ChecksumKind) (*svn.Checksum, error)
	},
	nodePath string,
	expectedMD5, expectedSHA1 *svn.Checksum,
) error {
	for _, want := range [...]*svn.Checksum{expectedMD5, expectedSHA1} {
		if want == nil {
			continue
		}
		actual, err := summer.FileChecksum(ctx, nodePath, want.Kind)
		if err != nil {
			return err
		}
		if actual == nil || !actual.Equal(*want) {
			return svn.NewError(svn.ErrChecksumMismatch, "text content for "+nodePath)
		}
	}
	return nil
}

func (repository *Repository) finishLoadRevision(ctx context.Context, revision *loadRevision, revisions map[svn.Revnum]svn.Revnum) error {
	return repository.finishLoadRevisionWithOptions(ctx, revision, revisions, nil)
}

func (repository *Repository) finishLoadRevisionWithOptions(ctx context.Context, revision *loadRevision, revisions map[svn.Revnum]svn.Revnum, options *LoadOptions) error {
	if revision.transaction == nil {
		return nil
	}
	txnName := revision.transaction.Name()
	if options != nil && options.UsePreCommitHook {
		if _, hookErr := repository.RunHook(ctx, commitHookPre, []string{repository.path, txnName}, nil); hookErr != nil {
			return abortLoad(ctx, revision, hookErr)
		}
	}
	if _, stripErr := stripTxnProperties(ctx, revision.transaction); stripErr != nil {
		return abortLoad(ctx, revision, stripErr)
	}
	committed, err := revision.transaction.Commit(ctx, nil, false)
	// libsvn_repos/load-fs-vtable.c:1120-1137 clears post-publication errors.
	if !committed.IsValid() {
		return abortLoad(ctx, revision, err)
	}
	revisions[revision.number] = committed
	var postPubErr error
	if (options == nil || !options.IgnoreDates) && revision.properties[svnprops.Date] != nil {
		postPubErr = repository.fs.ChangeRevisionProp(ctx, committed, svnprops.Date, revision.properties[svnprops.Date], nil, true)
	}
	if postPubErr == nil && options != nil && options.Notify != nil {
		postPubErr = options.Notify(revision.number, committed)
	}
	if options != nil && options.UsePostCommitHook {
		postCtx, cancelPost := postHookContext(ctx)
		_, postErr := repository.RunHook(postCtx, commitHookPost, []string{repository.path, strconv.FormatInt(int64(committed), 10), txnName}, nil)
		cancelPost()
		if postErr != nil {
			wrappedPostErr := svn.Wrap(svn.ErrReposPostCommitHookFailed, "Commit succeeded, but post-commit hook failed", postErr)
			if postPubErr != nil {
				return errors.Join(wrappedPostErr, postPubErr)
			}
			return wrappedPostErr
		}
	}
	return postPubErr
}

func abortLoad(ctx context.Context, revision *loadRevision, err error) error {
	if revision != nil && revision.transaction != nil {
		abortCtx, cancel := context.WithTimeout(withoutCancel(ctx), dumpAbortTimeout)
		_ = revision.transaction.Abort(abortCtx)
		cancel()
	}
	return err
}

func readBoundedDumpLine(reader *bufio.Reader) (string, error) {
	var buf []byte
	for {
		frag, err := reader.ReadSlice('\n')
		if !errors.Is(err, bufio.ErrBufferFull) {
			if len(buf)+len(frag) > maxDumpHeaderLineBytes {
				return "", svn.NewError(svn.ErrMalformedFile, "dump header line exceeds size limit")
			}
			if len(buf) == 0 {
				return string(frag), err
			}
			buf = append(buf, frag...)
			return string(buf), err
		}
		if len(buf)+len(frag) > maxDumpHeaderLineBytes {
			return "", svn.NewError(svn.ErrMalformedFile, "dump header line exceeds size limit")
		}
		buf = append(buf, frag...)
	}
}

// readDumpHeader consumes one line and reports whether it ends the header block.
func readDumpHeader(reader *bufio.Reader, headers map[string]string) (bool, error) {
	line, err := readBoundedDumpLine(reader)
	if err != nil && line == "" {
		return false, err
	}
	line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
	if line == "" {
		if len(headers) == 0 {
			return false, err
		}
		return true, nil
	}
	name, value, found := strings.Cut(line, ": ")
	if _, duplicate := headers[name]; !found || duplicate {
		return false, svn.NewError(svn.ErrMalformedFile, fmt.Sprintf("invalid dump header %q", line))
	}
	if len(headers) >= maxDumpHeaders {
		return false, svn.NewError(svn.ErrMalformedFile, "too many dump headers")
	}
	headers[name] = value
	if err != nil {
		return false, svn.Wrap(svn.ErrIncompleteData, "dump header is truncated", err)
	}
	return false, nil
}

func readDumpRecord(ctx context.Context, reader *bufio.Reader) (dumpRecord, error) {
	headers := make(map[string]string)
	for {
		if err := ctx.Err(); err != nil {
			return dumpRecord{}, err
		}
		done, err := readDumpHeader(reader, headers)
		if err != nil {
			return dumpRecord{}, err
		}
		if done {
			break
		}
	}
	length, err := dumpLength(headers, dumpHeaderContentLen)
	if err != nil {
		return dumpRecord{}, err
	}
	if length > maxDumpRecordBytes {
		return dumpRecord{}, svn.NewError(svn.ErrMalformedFile, fmt.Sprintf("dump record exceeds %d bytes", maxDumpRecordBytes))
	}
	content, err := readDumpContent(ctx, reader, length)
	if err != nil {
		return dumpRecord{}, err
	}
	return dumpRecord{headers: headers, content: content}, nil
}

// readDumpContent grows allocations incrementally above initialDumpRecordAllocCap
// so a truncated stream with a large Content-length header cannot force huge heap
// allocations without supplying matching payload bytes.
func readDumpContent(ctx context.Context, reader io.Reader, length int) ([]byte, error) {
	if length == 0 {
		return []byte{}, nil
	}
	if length <= initialDumpRecordAllocCap {
		content := make([]byte, length)
		if _, err := io.ReadFull(reader, content); err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, err
			}
			return nil, svn.Wrap(svn.ErrIncompleteData, "dump content is truncated", err)
		}
		return content, nil
	}
	content := make([]byte, 0, initialDumpRecordAllocCap)
	for len(content) < length {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if len(content) == cap(content) {
			grown := make([]byte, len(content), min(2*cap(content), length))
			copy(grown, content)
			content = grown
		}
		chunk := content[len(content):min(cap(content), length)]
		n, err := io.ReadFull(reader, chunk)
		content = content[:len(content)+n]
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, err
			}
			return nil, svn.Wrap(svn.ErrIncompleteData, "dump content is truncated", err)
		}
	}
	return content, nil
}

func joinLoadPath(parentDir, value string) (string, error) {
	if value == "" || strings.ContainsRune(value, 0) || strings.HasPrefix(value, "/") || path.Clean(value) != value || value == "." || value == ".." || strings.HasPrefix(value, "../") {
		return "", svn.NewError(svn.ErrMalformedFile, fmt.Sprintf("non-canonical node path %q", value))
	}
	joined := path.Join(parentDir, value)
	if parentDir != "/" && joined != parentDir && !strings.HasPrefix(joined, strings.TrimSuffix(parentDir, "/")+"/") {
		return "", svn.NewError(svn.ErrMalformedFile, "node path escapes load parent")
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
		return 0, svn.NewError(svn.ErrMalformedFile, fmt.Sprintf("invalid %s %q", name, value))
	}
	return int(length), nil
}

type dumpPropReader struct {
	body []byte
	tail string
}

func (r *dumpPropReader) Read(p []byte) (int, error) {
	if len(r.body) > 0 {
		n := copy(p, r.body)
		r.body = r.body[n:]
		return n, nil
	}
	if len(r.tail) > 0 {
		n := copy(p, r.tail)
		r.tail = r.tail[n:]
		return n, nil
	}
	return 0, io.EOF
}

func parseDumpProperties(data []byte, incremental bool, base svn.Props) (svn.Props, error) {
	if !bytes.HasSuffix(data, []byte(dumpPropsEnd)) {
		return nil, svn.NewError(svn.ErrMalformedFile, "property block has no PROPS-END")
	}
	body := data[:len(data)-len(dumpPropsEnd)]
	if len(body) == 0 && !incremental {
		return make(svn.Props), nil
	}
	stream := &dumpPropReader{body: body, tail: hashfileEnd}
	if incremental {
		return hashfile.ReadIncremental(stream, base)
	}
	return hashfile.Read(stream)
}

func parseDumpNodeKind(value string) svn.NodeKind {
	switch value {
	case dumpKindFile:
		return svn.NodeFile
	case dumpKindDir:
		return svn.NodeDir
	default:
		return svn.NodeUnknown
	}
}
