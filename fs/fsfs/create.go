package fsfs

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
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
	switch compression {
	case "":
		return nil
	case CompressionNone:
		if format >= 2 && format < minDeltificationFormat {
			return svn.NewError(svn.ErrFSUnsupportedFormat, fmt.Sprintf("compression override %q requires FSFS format 4", compression))
		}
		return nil
	case CompressionZlib, "zlib-5":
		if format < 2 {
			return svn.NewError(svn.ErrFSUnsupportedFormat, "zlib compression requires FSFS format 2")
		}
		if format < minDeltificationFormat && compression != CompressionZlib {
			return svn.NewError(svn.ErrFSUnsupportedFormat, fmt.Sprintf("compression override %q requires FSFS format 4", compression))
		}
		return nil
	case "zlib-1", "zlib-2", "zlib-3", "zlib-4", "zlib-6", "zlib-7", "zlib-8", "zlib-9":
		if format < minDeltificationFormat {
			return svn.NewError(svn.ErrFSUnsupportedFormat, fmt.Sprintf("compression override %q requires FSFS format 4", compression))
		}
		return nil
	case CompressionLZ4:
		if format < defaultFSFSFormat {
			return svn.NewError(svn.ErrFSUnsupportedFormat, "lz4 compression requires FSFS format 8")
		}
		return nil
	default:
		return svn.NewError(svn.ErrIncorrectParams, fmt.Sprintf("invalid compression %q", compression))
	}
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
	if options.ShardSize == 0 {
		options.ShardSize = defaultShardSize
	}
	if options.ShardSize < 1 || options.ShardSize > math.MaxInt32 {
		return nil, svn.NewError(svn.ErrIncorrectParams, "invalid shard size")
	}
	absolute, err := filepath.Abs(repositoryPath)
	if err != nil {
		return nil, fmt.Errorf("resolve new repository path %q: %w", repositoryPath, err)
	}
	if err = os.Mkdir(absolute, repoDirMode); err != nil {
		return nil, err //nolint:wrapcheck // Preserve *os.PathError for callers using os.IsExist on an existing destination.
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(absolute)
		}
	}()
	if err = initializeRepository(absolute, options); err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	cleanup = false
	return Open(ctx, absolute)
}

func initializeRepository(absolute string, options CreateOptions) error {
	// fs_fs.c:1827-1906: before format 3, r0 is a file directly under revs.
	revs, revprops := "db/revs", "db/revprops"
	formatData := fmt.Sprintf("%d\n", options.Format)
	directories := []string{"conf", "hooks", "locks", "db/transactions", "db/locks", "db/node-origins"}
	if options.Format >= 3 {
		revs, revprops = revs+"/0", revprops+"/0"
		formatData += fmt.Sprintf("layout sharded %d\n", options.ShardSize)
		directories = append(directories, "db/txn-protorevs")
	}
	directories = append(directories, revs, revprops)
	for _, directory := range directories {
		if err := os.MkdirAll(filepath.Join(absolute, directory), repoDirMode); err != nil {
			return fmt.Errorf("create repository subdirectory: %w", err)
		}
	}
	if options.Format >= 7 {
		formatData += "addressing logical\n"
	}
	if err := writeRepositoryMetadata(absolute, options, formatData); err != nil {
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
	if err = os.WriteFile(filepath.Join(absolute, revs, "0"), revisionData, publishedRevMode); err != nil {
		return fmt.Errorf("write revision zero: %w", err)
	}
	var props bytes.Buffer
	if err = writeInitialRevprops(&props); err != nil {
		return err
	}
	if err = os.WriteFile(filepath.Join(absolute, revprops, "0"), props.Bytes(), publishedRevMode); err != nil {
		return fmt.Errorf("write revision zero properties: %w", err)
	}
	return nil
}

func writeRepositoryMetadata(absolute string, options CreateOptions, formatData string) error {
	uuid := randomUUID()
	uuidData := uuid + "\n"
	if options.Format >= 7 {
		uuidData += randomUUID() + "\n"
	}
	files := map[string]string{
		"format":                         "5\n",
		"README.txt":                     "This is a Subversion repository; use the 'svnadmin' tool to examine it.\n",
		"db/format":                      formatData,
		"db/fs-type":                     "fsfs\n",
		"db/current":                     "0\n",
		"db/uuid":                        uuidData,
		"db/write-lock":                  "",
		"locks/db.lock":                  "",
		"locks/db-logs.lock":             "",
		"conf/svnserve.conf":             "[general]\n",
		"conf/passwd":                    "[users]\n",
		"conf/authz":                     "[aliases]\n[groups]\n",
		"conf/hooks-env.tmpl":            "[default]\n",
		"hooks/start-commit.tmpl":        "#!/bin/sh\nexit 0\n",
		"hooks/pre-commit.tmpl":          "#!/bin/sh\nexit 0\n",
		"hooks/post-commit.tmpl":         "#!/bin/sh\nexit 0\n",
		"hooks/pre-lock.tmpl":            "#!/bin/sh\nexit 0\n",
		"hooks/post-lock.tmpl":           "#!/bin/sh\nexit 0\n",
		"hooks/pre-unlock.tmpl":          "#!/bin/sh\nexit 0\n",
		"hooks/post-unlock.tmpl":         "#!/bin/sh\nexit 0\n",
		"hooks/pre-revprop-change.tmpl":  "#!/bin/sh\nexit 0\n",
		"hooks/post-revprop-change.tmpl": "#!/bin/sh\nexit 0\n",
	}
	if options.Format == 1 {
		files["format"] = "3\n"
	}
	if options.Format < 3 {
		files["db/current"] = "0 1 1\n"
	} else {
		files["db/txn-current"] = "0\n"
		files["db/txn-current-lock"] = ""
	}
	if options.Format >= 4 {
		files["db/min-unpacked-rev"] = "0\n"
		files["db/fsfs.conf"] = createFSFSConfig(options)
	}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		mode := os.FileMode(txnFileMode)
		if strings.HasPrefix(name, "hooks/") && strings.HasSuffix(name, ".tmpl") {
			mode = hookTmplMode
		}
		if err := os.WriteFile(filepath.Join(absolute, name), []byte(files[name]), mode); err != nil {
			return fmt.Errorf("write repository metadata: %w", err)
		}
	}
	return nil
}

func initialRevision(format Format) ([]byte, error) {
	content := []byte("END\n")
	digest := md5.Sum(content)
	representation := &Representation{Revision: 0, Length: int64(len(content)), ExpandedSize: int64(len(content)), MD5: hex.EncodeToString(digest[:])}
	representationData := append(append([]byte("PLAIN\n"), content...), []byte("ENDREP\n")...)
	if format.Addressing == AddressingPhysical {
		representation.Item = 0
		rootOffset := int64(len(representationData))
		record := fmt.Sprintf("id: 0.0.r0/%d\ntype: dir\ncount: 0\ntext: %s\ncpath: /\n\n", rootOffset, formatRepresentation(representation))
		changesOffset := rootOffset + int64(len(record))
		return fmt.Appendf(nil, "%s%s\n%d %d\n", representationData, record, rootOffset, changesOffset), nil
	}
	representation.Item = 3
	record := []byte("id: 0.0.r0/2\ntype: dir\ncount: 0\ntext: " + formatRepresentation(representation) + "\ncpath: /\n\n")
	builder := &commitBuilder{revision: 0, items: []*revisionItem{
		{number: 3, kind: p2lDirRepresentation, data: representationData},
		{number: 2, kind: p2lNodeRevision, data: record},
		{number: 1, kind: p2lChanges, data: []byte("\n")},
	}}
	return builder.revisionSuffix()
}

func writeInitialRevprops(buffer *bytes.Buffer) error {
	return hashfile.Write(buffer, svn.Props{svnprops.Date: []byte(svn.FormatDate(time.Now().UTC()))})
}

func createFSFSConfig(options CreateOptions) string {
	if options.Compression == "" {
		return ""
	}
	return "[deltification]\ncompression = " + string(options.Compression) + "\n"
}

func randomUUID() string {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		binary.BigEndian.PutUint64(value[8:], uint64(time.Now().UnixNano()))
	}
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
