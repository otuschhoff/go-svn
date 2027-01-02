package fsfs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/otuschhoff/go-svn/config"
	"github.com/otuschhoff/go-svn/internal/svnio"
	"github.com/otuschhoff/go-svn/svn"
)

// Compression specifies how FSFS compresses new deltas.
type Compression string

// FSFS supports uncompressed deltas, zlib, and (from format 8) LZ4.
const (
	CompressionNone Compression = "none"
	CompressionZlib Compression = "zlib"
	CompressionLZ4  Compression = "lz4"
)

// Valid reports whether c is a canonical FSFS compression token accepted by
// CreateOptions ("none", "zlib", "zlib-1".."zlib-9", or "lz4").
func (c Compression) Valid() bool {
	switch c {
	case CompressionNone, CompressionZlib, CompressionLZ4:
		return true
	default:
		if after, ok := strings.CutPrefix(string(c), "zlib-"); ok {
			return len(after) == 1 && after[0] >= '1' && after[0] <= '9'
		}
		return false
	}
}

// String returns the compression token for c.
func (c Compression) String() string { return string(c) }

// Config combines the defaults for an FSFS format with overrides from db/fsfs.conf.
type Config struct {
	FailStop                 bool
	EnableRepSharing         bool
	EnableDirDeltification   bool
	EnablePropsDeltification bool
	MaxDeltificationWalk     int64
	MaxLinearDeltification   int64
	Compression              Compression
	CompressionLevel         int
	RevPropPackSize          int64
	CompressPackedRevProps   bool
	BlockSize                int64
	L2PPageSize              int64
	P2LPageSize              int64
	VerifyBeforeCommit       bool
}

const (
	bytesPerKiB                       = 1024
	defaultZlibLevel                  = 5
	maxZlibLevel                      = 9
	maxFSFSConfBytes                  = 1 << 20
	minDeltificationFormat            = 4
	minPackedRevpropFormat            = 6
	minLogAddressingFormat            = 7
	minLZ4Format                      = 8
	defaultMaxDeltificationWalk       = 1023
	defaultMaxLinearDeltification     = 16
	defaultUncompressedRevpropPackKiB = 16
	defaultCompressedRevpropPackKiB   = 64
	legacyBlockSizeBytes              = 4 * bytesPerKiB
	defaultLogicalBlockKiB            = 64
	defaultL2PPageEntries             = 8192
	defaultP2LPageKiB                 = 1024
	l2pEntrySizeBytes                 = 8
)

func defaultConfig(format int) Config {
	compression := CompressionZlib
	compressionLevel := defaultZlibLevel
	if format < 2 {
		compression = CompressionNone
		compressionLevel = 0
	} else if format >= minLZ4Format {
		compression = CompressionLZ4
	}
	blockSize := int64(legacyBlockSizeBytes)
	if format >= minLogAddressingFormat {
		blockSize = defaultLogicalBlockKiB * bytesPerKiB
	}
	revpropPackSize := int64(defaultCompressedRevpropPackKiB * bytesPerKiB)
	if format >= minPackedRevpropFormat {
		revpropPackSize = defaultUncompressedRevpropPackKiB * bytesPerKiB
	}
	return Config{
		EnableRepSharing:         format >= minDeltificationFormat,
		EnableDirDeltification:   format >= minDeltificationFormat,
		EnablePropsDeltification: format >= minDeltificationFormat,
		MaxDeltificationWalk:     defaultMaxDeltificationWalk,
		MaxLinearDeltification:   defaultMaxLinearDeltification,
		Compression:              compression,
		CompressionLevel:         compressionLevel,
		RevPropPackSize:          revpropPackSize,
		BlockSize:                blockSize,
		L2PPageSize:              defaultL2PPageEntries,
		P2LPageSize:              defaultP2LPageKiB * bytesPerKiB,
	}
}

func readConfig(path string, format int) (Config, error) {
	return readConfigWithCtx(nil, nil, path, format)
}

func readConfigWithCtx(done <-chan struct{}, ctxErr func() error, path string, format int) (Config, error) {
	var dbDir string
	if parent := filepath.Dir(filepath.Clean(path)); filepath.Base(parent) == "db" {
		dbDir = parent
	}
	return readConfigInDBWithCtx(done, ctxErr, dbDir, path, format)
}

func readConfigInDBWithCtx(done <-chan struct{}, ctxErr func() error, dbDir, path string, format int) (Config, error) {
	raw, err := readRegularFileBoundedInDB(done, ctxErr, dbDir, path, maxFSFSConfBytes)
	if errors.Is(err, os.ErrNotExist) {
		return defaultConfig(format), nil
	}
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return Config{}, err
		}
		if errors.Is(err, errNotRegularMetadataFile) {
			return Config{}, svn.NewError(svn.ErrFSCorrupt, "fsfs.conf is not a regular file")
		}
		if errors.Is(err, svnio.ErrFileTooLarge) {
			return Config{}, svn.NewError(svn.ErrFSCorrupt, "fsfs.conf exceeds maximum size")
		}
		return Config{}, fmt.Errorf("read fsfs.conf: %w", err)
	}
	return parseConfigBytes(raw, format)
}

func parseConfigBytes(raw []byte, format int) (Config, error) {
	if bytes.IndexByte(raw, 0) >= 0 {
		return Config{}, svn.NewError(svn.ErrFSCorrupt, "fsfs.conf contains NUL byte")
	}
	document, parseErr := config.Parse(bytes.NewReader(raw))
	if parseErr != nil {
		return Config{}, svn.Wrap(svn.ErrFSCorrupt, "parse fsfs.conf: "+parseErr.Error(), parseErr)
	}
	result := defaultConfig(format)
	var err error
	if result.FailStop, err = configBool(document, "caches", "fail-stop", result.FailStop); err != nil {
		return Config{}, err
	}
	if err = parseRepSettings(document, format, &result); err != nil {
		return Config{}, err
	}
	if err = parsePackedRevpropSettings(document, format, &result); err != nil {
		return Config{}, err
	}
	if err = parseIOSettings(document, format, &result); err != nil {
		return Config{}, err
	}
	if result.VerifyBeforeCommit, err = configBool(document, "debug", "verify-before-commit", result.VerifyBeforeCommit); err != nil {
		return Config{}, err
	}
	return result, nil
}

// parsePackedRevpropSettings mirrors Apache Subversion 1.15.0
// subversion/libsvn_fs_fs/fs_fs.c:808-824: [packed-revprops] applies only to
// format >= 6, and revprop-pack-size defaults to 64 KiB when compression is
// enabled vs 16 KiB otherwise.
func parsePackedRevpropSettings(document *config.Document, format int, result *Config) error {
	return parsePackedRevpropSettingsWithLimit(document, format, result, int64(math.MaxInt))
}

func parsePackedRevpropSettingsWithLimit(document *config.Document, format int, result *Config, maxAddressableBytes int64) error {
	if format < minPackedRevpropFormat {
		return nil
	}
	compress, err := configBool(document, "packed-revprops", "compress-packed-revprops", false)
	if err != nil {
		return err
	}
	defaultKiB := int64(defaultUncompressedRevpropPackKiB)
	if compress {
		defaultKiB = defaultCompressedRevpropPackKiB
	}
	packKiB, err := configInt(document, "packed-revprops", "revprop-pack-size", defaultKiB, 1)
	if err != nil {
		return err
	}
	if maxAddressableBytes < bytesPerKiB || packKiB > maxAddressableBytes/bytesPerKiB {
		return svn.NewError(svn.ErrFSCorrupt, "FSFS revprop pack size exceeds addressable limit")
	}
	result.CompressPackedRevProps = compress
	result.RevPropPackSize = packKiB * bytesPerKiB
	return nil
}

// parseIOSettings mirrors Apache Subversion 1.15.0
// subversion/libsvn_fs_fs/fs_fs.c:650-685,826-858: [io] applies only to
// logical-addressing formats (>= 7), and verify_block_size requires powers of
// two whose byte size fits within SVN_MAX_OBJECT_SIZE (math.MaxInt).
func parseIOSettings(document *config.Document, format int, result *Config) error {
	if format < minLogAddressingFormat {
		return nil
	}
	maxObjectBytes := int64(math.MaxInt)
	blockKiB, err := configInt64(document, "io", "block-size", defaultLogicalBlockKiB, 1, math.MaxInt64)
	if err != nil {
		return err
	}
	l2pEntries, err := configInt64(document, "io", "l2p-page-size", defaultL2PPageEntries, 1, math.MaxInt64)
	if err != nil {
		return err
	}
	p2lKiB, err := configInt64(document, "io", "p2l-page-size", defaultP2LPageKiB, 1, math.MaxInt64)
	if err != nil {
		return err
	}
	if !powerOfTwo(blockKiB) || !powerOfTwo(l2pEntries) || !powerOfTwo(p2lKiB) {
		return svn.NewError(svn.ErrFSCorrupt, "FSFS page sizes must be powers of two")
	}
	if blockKiB > maxObjectBytes/bytesPerKiB || l2pEntries > maxObjectBytes/l2pEntrySizeBytes || p2lKiB > maxObjectBytes/bytesPerKiB {
		return svn.NewError(svn.ErrFSCorrupt, "FSFS page size exceeds addressable limit")
	}
	result.BlockSize = blockKiB * bytesPerKiB
	result.L2PPageSize = l2pEntries
	result.P2LPageSize = p2lKiB * bytesPerKiB
	return nil
}

func parseRepSettings(document *config.Document, format int, result *Config) error {
	if format < minDeltificationFormat {
		return nil
	}
	var err error
	if result.EnableRepSharing, err = configBool(document, "rep-sharing", "enable-rep-sharing", result.EnableRepSharing); err != nil {
		return err
	}
	if result.EnableDirDeltification, err = configBool(document, "deltification", "enable-dir-deltification", result.EnableDirDeltification); err != nil {
		return err
	}
	if result.EnablePropsDeltification, err = configBool(document, "deltification", "enable-props-deltification", result.EnablePropsDeltification); err != nil {
		return err
	}
	if result.MaxDeltificationWalk, err = configInt(document, "deltification", "max-deltification-walk", result.MaxDeltificationWalk, math.MinInt32); err != nil {
		return err
	}
	if result.MaxLinearDeltification, err = configInt(document, "deltification", "max-linear-deltification", result.MaxLinearDeltification, math.MinInt32); err != nil {
		return err
	}
	return parseCompression(document, format, result)
}

func configBool(document *config.Document, section, option string, fallback bool) (bool, error) {
	value := strings.TrimSpace(document.Get(section, option, ""))
	if value == "" {
		return fallback, nil
	}
	switch {
	case strings.EqualFold(value, "yes"), strings.EqualFold(value, "true"), strings.EqualFold(value, "on"), value == "1":
		return true, nil
	case strings.EqualFold(value, "no"), strings.EqualFold(value, "false"), strings.EqualFold(value, "off"), value == "0":
		return false, nil
	default:
		return fallback, svn.NewError(svn.ErrFSCorrupt, fmt.Sprintf("invalid boolean %q for [%s] %s", value, section, option))
	}
}

func configInt(document *config.Document, section, option string, fallback, minimum int64) (int64, error) {
	return configInt64(document, section, option, fallback, minimum, math.MaxInt32)
}

func configInt64(document *config.Document, section, option string, fallback, minimum, maximum int64) (int64, error) {
	value := strings.TrimSpace(document.Get(section, option, ""))
	if value == "" {
		return fallback, nil
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil || parsed < minimum || parsed > maximum {
		return fallback, svn.NewError(svn.ErrFSCorrupt, fmt.Sprintf("invalid integer %q for [%s] %s", value, section, option))
	}
	return parsed, nil
}

func parseCompression(document *config.Document, format int, result *Config) error {
	value := strings.ToLower(strings.TrimSpace(document.Get("deltification", "compression", "")))
	// libsvn_fs_fs/fs_fs.c:864-927. The legacy setting always selects svndiff1.
	if strings.TrimSpace(document.Get("deltification", "compression-level", "")) != "" {
		if value != "" {
			return svn.NewError(svn.ErrFSCorrupt, "compression and compression-level are mutually exclusive")
		}
		level, err := configInt(document, "deltification", "compression-level", defaultZlibLevel, math.MinInt32)
		if err != nil {
			return err
		}
		result.Compression = CompressionZlib
		switch {
		case level <= 0:
			result.CompressionLevel = 0
		case level >= maxZlibLevel:
			result.CompressionLevel = maxZlibLevel
		default:
			result.CompressionLevel = int(level)
		}
		return nil
	}
	if value == "" {
		return nil
	}
	switch value {
	case "none":
		result.Compression, result.CompressionLevel = CompressionNone, 0
	case "zlib":
		result.Compression, result.CompressionLevel = CompressionZlib, defaultZlibLevel
	case "lz4":
		if format < minLZ4Format {
			return svn.NewError(svn.ErrFSUnsupportedFormat, "lz4 compression requires FSFS format 8")
		}
		result.Compression, result.CompressionLevel = CompressionLZ4, 0
	default:
		if after, ok := strings.CutPrefix(value, "zlib-"); ok {
			// Apache Subversion 1.15.0 fs_fs.c:899-915 parses the level suffix
			// via svn_cstring_atoi (strtol), accepting forms like zlib-05/zlib-+5.
			level, err := strconv.Atoi(after)
			if err == nil && level >= 1 && level <= maxZlibLevel {
				result.Compression, result.CompressionLevel = CompressionZlib, level
				return nil
			}
		}
		return svn.NewError(svn.ErrFSCorrupt, fmt.Sprintf("invalid compression %q", value))
	}
	return nil
}

func powerOfTwo(value int64) bool { return value > 0 && value&(value-1) == 0 }
