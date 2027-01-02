package fsfs

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	svnprops "github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/hashfile"
)

const (
	defaultFSFSFormat = 8
	defaultShardSize  = 1000
	repoDirMode       = 0o755
	publishedRevMode  = 0o444
	hookTmplMode      = 0o755
)

// CreateOptions selects the FSFS format, shard size, and compression for a new repository.
// Zero values select format 8, 1000 revisions per shard, and the format default compression.
type CreateOptions struct {
	Format      int
	ShardSize   int64
	Compression Compression
}

func validateCreateCompression(format int, compression Compression) error {
	if compression == "" {
		return nil
	}
	if !compression.Valid() {
		return svn.NewError(svn.ErrIncorrectParams, fmt.Sprintf("invalid compression %q", compression))
	}
	if compression == CompressionLZ4 {
		if format < defaultFSFSFormat {
			return svn.NewError(svn.ErrFSUnsupportedFormat, "lz4 compression requires FSFS format 8")
		}
		return nil
	}
	if compression != CompressionNone && format < 2 {
		return svn.NewError(svn.ErrFSUnsupportedFormat, "zlib compression requires FSFS format 2")
	}
	if format < minDeltificationFormat {
		isDefault := (format == 1 && compression == CompressionNone) || (format >= 2 && compression == CompressionZlib)
		if !isDefault {
			return svn.NewError(svn.ErrFSUnsupportedFormat, fmt.Sprintf("compression override %q requires FSFS format 4", compression))
		}
	}
	return nil
}

// Create initializes a new repository directory with an empty revision zero.
func Create(ctx context.Context, repositoryPath string, options CreateOptions) (*FS, error) {
	ctx = nonNilContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.IndexByte(repositoryPath, 0) >= 0 {
		return nil, svn.NewError(svn.ErrIncorrectParams, "invalid repository path")
	}
	if options.Format == 0 {
		options.Format = defaultFSFSFormat
	}
	if options.Format < 1 || options.Format == 5 || options.Format > defaultFSFSFormat {
		return nil, svn.NewError(svn.ErrFSUnsupportedFormat, fmt.Sprintf("writable FSFS format %d", options.Format))
	}
	if err := validateCreateCompression(options.Format, options.Compression); err != nil {
		return nil, err
	}
	if options.ShardSize < 0 || options.ShardSize > math.MaxInt32 {
		return nil, svn.NewError(svn.ErrIncorrectParams, "invalid shard size")
	}
	if options.Format < legacyTxnFormatCutoff && options.ShardSize != 0 {
		return nil, svn.NewError(svn.ErrFSUnsupportedFormat, fmt.Sprintf("FSFS format %d does not support sharded layout", options.Format))
	}
	if options.ShardSize == 0 {
		options.ShardSize = defaultShardSize
	}
	absolute, err := filepath.Abs(repositoryPath)
	if err != nil {
		return nil, fmt.Errorf("resolve new repository path %q: %w", repositoryPath, err)
	}
	// Match Apache Subversion svn_io_dir_make(..., APR_OS_DEFAULT, ...): pass
	// 0755 (repoDirMode) so the caller's process umask governs group/world bits
	// for shared file://, svnserve, and httpd repository layouts.
	if err = os.Mkdir(absolute, repoDirMode); err != nil { //nolint:gosec // G301: 0755 intentionally defers group/world restriction to process umask per Subversion
		return nil, err //nolint:wrapcheck // Preserve *os.PathError for callers using os.IsExist on an existing destination.
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(absolute)
		}
	}()
	if err = initializeRepository(ctx, absolute, options); err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	cleanup = false
	return Open(ctx, absolute)
}

type repoSeedFile struct {
	rel     string
	content string
	mode    os.FileMode
}

//nolint:gochecknoglobals // immutable seed files written once per Create without map/sort churn
var staticRepoSeedFiles = [...]repoSeedFile{
	{"README.txt", "This is a Subversion repository; use the 'svnadmin' tool to examine it.\n", txnFileMode},
	{"conf/authz", "[aliases]\n[groups]\n", txnFileMode},
	{"conf/hooks-env.tmpl", "[default]\n", txnFileMode},
	{"conf/passwd", "[users]\n", txnFileMode},
	{"conf/svnserve.conf", "[general]\n", txnFileMode},
	{"db/fs-type", "fsfs\n", txnFileMode},
	{"db/write-lock", "", txnFileMode},
	{"hooks/post-commit.tmpl", "#!/bin/sh\nexit 0\n", hookTmplMode},
	{"hooks/post-lock.tmpl", "#!/bin/sh\nexit 0\n", hookTmplMode},
	{"hooks/post-revprop-change.tmpl", "#!/bin/sh\nexit 0\n", hookTmplMode},
	{"hooks/post-unlock.tmpl", "#!/bin/sh\nexit 0\n", hookTmplMode},
	{"hooks/pre-commit.tmpl", "#!/bin/sh\nexit 0\n", hookTmplMode},
	{"hooks/pre-lock.tmpl", "#!/bin/sh\nexit 0\n", hookTmplMode},
	{"hooks/pre-revprop-change.tmpl", "#!/bin/sh\nexit 0\n", hookTmplMode},
	{"hooks/pre-unlock.tmpl", "#!/bin/sh\nexit 0\n", hookTmplMode},
	{"hooks/start-commit.tmpl", "#!/bin/sh\nexit 0\n", hookTmplMode},
	{"locks/db-logs.lock", "", txnFileMode},
	{"locks/db.lock", "", txnFileMode},
}

func initializeRepository(ctx context.Context, absolute string, options CreateOptions) error {
	repoRoot, err := os.OpenRoot(absolute)
	if err != nil {
		return fmt.Errorf("open new repository root: %w", err)
	}
	defer func() { _ = repoRoot.Close() }()

	// fs_fs.c:1827-1906: before format 3, r0 is a file directly under revs.
	revs, revprops := "db/revs", "db/revprops"
	formatData := strconv.Itoa(options.Format) + "\n"
	directories := []string{"conf", "hooks", "locks", "db/transactions", "db/locks", "db/node-origins"}
	if options.Format >= legacyTxnFormatCutoff {
		revs, revprops = revs+"/0", revprops+"/0"
		formatData += "layout sharded " + strconv.FormatInt(options.ShardSize, 10) + "\n"
		directories = append(directories, "db/txn-protorevs")
	}
	directories = append(directories, revs, revprops)
	for _, directory := range directories {
		if err = ctx.Err(); err != nil {
			return err
		}
		if err = repoRoot.MkdirAll(directory, repoDirMode); err != nil {
			return fmt.Errorf("create repository subdirectory: %w", err)
		}
	}
	if options.Format >= minLogAddressingFormat {
		formatData += "addressing logical\n"
	}
	if err = writeRepositoryMetadata(ctx, repoRoot, options, formatData); err != nil {
		return err
	}
	format, err := parseFormat([]byte(formatData))
	if err != nil {
		return err
	}
	revisionData, err := initialRevision(format)
	if err != nil {
		return err
	}
	if err = repoRoot.WriteFile(revs+"/0", revisionData, publishedRevMode); err != nil {
		return fmt.Errorf("write revision zero: %w", err)
	}
	props := acquireTxnScratchBuf()
	defer releaseTxnScratchBuf(props)
	if err = hashfile.Write(props, svn.Props{svnprops.Date: []byte(svn.FormatDate(time.Now().UTC()))}); err != nil {
		return err
	}
	if err = repoRoot.WriteFile(revprops+"/0", props.Bytes(), publishedRevMode); err != nil {
		return fmt.Errorf("write revision zero properties: %w", err)
	}
	return nil
}

func writeSeedFiles(ctx context.Context, repoRoot *os.Root, items []repoSeedFile) error {
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := repoRoot.WriteFile(item.rel, []byte(item.content), item.mode); err != nil {
			return fmt.Errorf("write repository metadata: %w", err)
		}
	}
	return nil
}

func writeRepositoryMetadata(ctx context.Context, repoRoot *os.Root, options CreateOptions, formatData string) error {
	if err := writeSeedFiles(ctx, repoRoot, staticRepoSeedFiles[:]); err != nil {
		return err
	}
	repoFmt := "5\n"
	if options.Format == 1 {
		repoFmt = "3\n"
	}
	repoUUID, err := generateUUID()
	if err != nil {
		return err
	}
	uuidData := repoUUID + "\n"
	if options.Format >= minLogAddressingFormat {
		instUUID, instErr := generateUUID()
		if instErr != nil {
			return instErr
		}
		uuidData += instUUID + "\n"
	}
	currentData := "0\n"
	if options.Format < legacyTxnFormatCutoff {
		currentData = "0 1 1\n"
	}
	dynamic := make([]repoSeedFile, 0, 8)
	dynamic = append(dynamic,
		repoSeedFile{"format", repoFmt, txnFileMode},
		repoSeedFile{"db/format", formatData, txnFileMode},
		repoSeedFile{"db/uuid", uuidData, txnFileMode},
		repoSeedFile{"db/current", currentData, txnFileMode},
	)
	if options.Format >= legacyTxnFormatCutoff {
		dynamic = append(dynamic,
			repoSeedFile{"db/txn-current", "0\n", txnFileMode},
			repoSeedFile{"db/txn-current-lock", "", txnFileMode},
		)
	}
	if options.Format >= minDeltificationFormat {
		dynamic = append(dynamic,
			repoSeedFile{"db/min-unpacked-rev", "0\n", txnFileMode},
			repoSeedFile{"db/fsfs.conf", createFSFSConfig(options), txnFileMode},
		)
	}
	return writeSeedFiles(ctx, repoRoot, dynamic)
}

const (
	emptyDirHashBody = "END\n"
	emptyDirRepBody  = "PLAIN\n" + emptyDirHashBody + repTrailer
)

func initialRevision(format Format) ([]byte, error) {
	digest := md5.Sum([]byte(emptyDirHashBody))
	representation := &Representation{
		Revision:     0,
		Length:       int64(len(emptyDirHashBody)),
		ExpandedSize: int64(len(emptyDirHashBody)),
		MD5:          hex.EncodeToString(digest[:]),
	}
	representationData := []byte(emptyDirRepBody)
	if format.Addressing == AddressingPhysical {
		representation.Item = 0
		rootOffset := int64(len(representationData))
		buf := acquireTxnScratchBuf()
		buf.Write(representationData)
		buf.WriteString("id: 0.0.r0/")
		buf.Write(strconv.AppendInt(buf.AvailableBuffer(), rootOffset, 10))
		buf.WriteString("\ntype: dir\ncount: 0\ntext: ")
		appendRepresentationInto(buf, representation)
		buf.WriteString("\ncpath: /\n\n")
		changesOffset := int64(buf.Len())
		buf.WriteByte('\n')
		buf.Write(strconv.AppendInt(buf.AvailableBuffer(), rootOffset, 10))
		buf.WriteByte(' ')
		buf.Write(strconv.AppendInt(buf.AvailableBuffer(), changesOffset, 10))
		buf.WriteByte('\n')
		return detachTxnScratchBytes(buf), nil
	}
	representation.Item = protoFirstDynamicItem
	recordBuf := acquireTxnScratchBuf()
	recordBuf.WriteString("id: 0.0.r0/2\ntype: dir\ncount: 0\ntext: ")
	appendRepresentationInto(recordBuf, representation)
	recordBuf.WriteString("\ncpath: /\n\n")
	record := detachTxnScratchBytes(recordBuf)
	builder := &commitBuilder{revision: 0, items: []revisionItem{
		{number: protoFirstDynamicItem, kind: p2lDirRepresentation, data: representationData},
		{number: logicalRootNodeItem, kind: p2lNodeRevision, data: record},
		{number: logicalChangesItem, kind: p2lChanges, data: []byte("\n")},
	}}
	return builder.revisionSuffix()
}

func createFSFSConfig(options CreateOptions) string {
	if options.Compression == "" {
		return ""
	}
	return "[deltification]\ncompression = " + string(options.Compression) + "\n"
}

//nolint:gochecknoglobals // overridable CSPRNG reader for deterministic entropy-failure tests
var uuidEntropyReader = rand.Reader

func generateUUID() (string, error) {
	var value [16]byte
	if _, err := io.ReadFull(uuidEntropyReader, value[:]); err != nil {
		return "", fmt.Errorf("read random UUID entropy: %w", err)
	}
	return formatUUIDv4(value), nil
}

func randomUUID() string {
	if id, err := generateUUID(); err == nil {
		return id
	}
	// Non-repeating monotonic fallback for callers whose signature cannot return
	// an entropy error (e.g. temp-file collision suffixes).
	var value [16]byte
	binary.BigEndian.PutUint64(value[:8], uint64(time.Now().UnixNano()))
	binary.BigEndian.PutUint64(value[8:], txnHashTmpSeq.Add(1))
	return formatUUIDv4(value)
}

func formatUUIDv4(value [16]byte) string {
	value[6] = value[6]&0x0f | 0x40
	value[8] = value[8]&0x3f | 0x80
	var out [36]byte
	hex.Encode(out[0:8], value[0:4])
	out[8] = '-'
	hex.Encode(out[9:13], value[4:6])
	out[13] = '-'
	hex.Encode(out[14:18], value[6:8])
	out[18] = '-'
	hex.Encode(out[19:23], value[8:10])
	out[23] = '-'
	hex.Encode(out[24:36], value[10:16])
	return string(out[:])
}
