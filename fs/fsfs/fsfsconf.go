package fsfs

import (
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"

	"github.com/otuschhoff/go-svn/config"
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
	bytesPerKiB      = 1024
	defaultZlibLevel = 5
	maxZlibLevel     = 9
	maxFSFSConfBytes = 1 << 20
)

func defaultConfig(format int) Config {
	compression := CompressionZlib
	if format < 2 {
		compression = CompressionNone
	} else if format >= 8 {
		compression = CompressionLZ4
	}
	return Config{
		EnableRepSharing:         format >= 4,
		EnableDirDeltification:   format >= 4,
		EnablePropsDeltification: format >= 4,
		MaxDeltificationWalk:     1023,
		MaxLinearDeltification:   16,
		Compression:              compression,
		CompressionLevel:         defaultZlibLevel,
		RevPropPackSize:          16 * bytesPerKiB,
		BlockSize:                64 * bytesPerKiB,
		L2PPageSize:              8192,
		P2LPageSize:              bytesPerKiB * bytesPerKiB,
	}
}

func readConfig(path string, format int) (Config, error) {
	result := defaultConfig(format)
	file, err := os.Open(path) //nolint:gosec // Only db/fsfs.conf under the selected repository is opened.
	if errors.Is(err, os.ErrNotExist) {
		return result, nil
	}
	if err != nil {
		return Config{}, fmt.Errorf("open fsfs.conf: %w", err)
	}
	info, statErr := file.Stat()
	if statErr != nil {
		_ = file.Close()
		return Config{}, fmt.Errorf("stat fsfs.conf: %w", statErr)
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		return Config{}, svn.NewError(svn.ErrFSCorrupt, "fsfs.conf is not a regular file")
	}
	if info.Size() > maxFSFSConfBytes {
		_ = file.Close()
		return Config{}, svn.NewError(svn.ErrFSCorrupt, "fsfs.conf exceeds maximum size")
	}
	document, parseErr := config.Parse(file)
	closeErr := file.Close()
	if parseErr != nil {
		return Config{}, svn.Wrap(svn.ErrFSCorrupt, "parse fsfs.conf: "+parseErr.Error(), parseErr)
	}
	if closeErr != nil {
		return Config{}, fmt.Errorf("close fsfs.conf: %w", closeErr)
	}
	if result.FailStop, err = configBool(document, "caches", "fail-stop", result.FailStop); err != nil {
		return Config{}, err
	}
	if err = parseRepSettings(document, format, &result); err != nil {
		return Config{}, err
	}
	if result.RevPropPackSize, err = configInt(document, "packed-revprops", "revprop-pack-size", result.RevPropPackSize/bytesPerKiB, 1); err != nil {
		return Config{}, err
	}
	result.RevPropPackSize *= bytesPerKiB
	if result.CompressPackedRevProps, err = configBool(document, "packed-revprops", "compress-packed-revprops", result.CompressPackedRevProps); err != nil {
		return Config{}, err
	}
	if result.BlockSize, err = configInt(document, "io", "block-size", result.BlockSize/bytesPerKiB, 1); err != nil {
		return Config{}, err
	}
	result.BlockSize *= bytesPerKiB
	if result.L2PPageSize, err = configInt(document, "io", "l2p-page-size", result.L2PPageSize, 1); err != nil {
		return Config{}, err
	}
	if result.P2LPageSize, err = configInt(document, "io", "p2l-page-size", result.P2LPageSize/bytesPerKiB, 1); err != nil {
		return Config{}, err
	}
	result.P2LPageSize *= bytesPerKiB
	if !powerOfTwo(result.BlockSize) || !powerOfTwo(result.L2PPageSize) || !powerOfTwo(result.P2LPageSize) {
		return Config{}, svn.NewError(svn.ErrFSCorrupt, "FSFS page sizes must be powers of two")
	}
	if result.VerifyBeforeCommit, err = configBool(document, "debug", "verify-before-commit", result.VerifyBeforeCommit); err != nil {
		return Config{}, err
	}
	return result, nil
}

func parseRepSettings(document *config.Document, format int, result *Config) error {
	if format < 4 {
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
	value := strings.ToLower(strings.TrimSpace(document.Get(section, option, "")))
	if value == "" {
		return fallback, nil
	}
	switch value {
	case "yes", "true", "on", "1":
		return true, nil
	case "no", "false", "off", "0":
		return false, nil
	default:
		return fallback, svn.NewError(svn.ErrFSCorrupt, fmt.Sprintf("invalid boolean %q for [%s] %s", value, section, option))
	}
}

func configInt(document *config.Document, section, option string, fallback, minimum int64) (int64, error) {
	value := strings.TrimSpace(document.Get(section, option, ""))
	if value == "" {
		return fallback, nil
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil || parsed < minimum || parsed > math.MaxInt32 {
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
		result.Compression, result.CompressionLevel = CompressionZlib, int(max(0, min(maxZlibLevel, level)))
		return err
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
		if format < 8 {
			return svn.NewError(svn.ErrFSUnsupportedFormat, "lz4 compression requires FSFS format 8")
		}
		result.Compression, result.CompressionLevel = CompressionLZ4, 0
	default:
		if after, ok := strings.CutPrefix(value, "zlib-"); ok {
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
