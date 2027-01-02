package fsfs

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/otuschhoff/go-svn/config"
	fsapi "github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

// --- config_open_conformity_test.go ---

func TestReadConfigFormatGatesAndCompressedRevpropDefaults(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	confPath := filepath.Join(dir, "fsfs.conf")

	// Apache Subversion 1.15.0 libsvn_fs_fs/fs_fs.c:808-824:
	// On format >= 6, revprop-pack-size defaults to 64 KiB when
	// compress-packed-revprops = true and 16 KiB otherwise.
	if err := os.WriteFile(confPath, []byte("[packed-revprops]\ncompress-packed-revprops = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgCompressed, err := readConfig(confPath, 8)
	if err != nil {
		t.Fatalf("readConfig(compress-packed-revprops=true) = %v", err)
	}
	if !cfgCompressed.CompressPackedRevProps || cfgCompressed.RevPropPackSize != 64*1024 {
		t.Fatalf("compressed revprop defaults = (%v, %d), want (true, 65536)", cfgCompressed.CompressPackedRevProps, cfgCompressed.RevPropPackSize)
	}

	// Explicit revprop-pack-size overrides the 64 KiB compressed default.
	if err = os.WriteFile(confPath, []byte("[packed-revprops]\ncompress-packed-revprops = true\nrevprop-pack-size = 32\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgExplicit, err := readConfig(confPath, 8)
	if err != nil || cfgExplicit.RevPropPackSize != 32*1024 {
		t.Fatalf("explicit revprop-pack-size = (%d, %v), want (32768, nil)", cfgExplicit.RevPropPackSize, err)
	}

	// Uncompressed format >= 6 defaults revprop-pack-size to 16 KiB.
	if err = os.WriteFile(confPath, []byte("[packed-revprops]\ncompress-packed-revprops = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgUncompressed, err := readConfig(confPath, 6)
	if err != nil || cfgUncompressed.CompressPackedRevProps || cfgUncompressed.RevPropPackSize != 16*1024 {
		t.Fatalf("uncompressed format 6 = (%+v, %v), want 16 KiB uncompressed", cfgUncompressed, err)
	}

	// Formats < 6 ignore [packed-revprops]; formats < 7 ignore [io] and keep
	// legacy 4 KiB block-size (fs_fs.c:821-858).
	if err = os.WriteFile(confPath, []byte("[packed-revprops]\ncompress-packed-revprops = true\nrevprop-pack-size = 128\n[io]\nblock-size = 256\nl2p-page-size = 1024\np2l-page-size = 2048\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgFmt4, err := readConfig(confPath, 4)
	if err != nil {
		t.Fatalf("readConfig(format 4) = %v", err)
	}
	if cfgFmt4.CompressPackedRevProps || cfgFmt4.RevPropPackSize != 64*1024 {
		t.Fatalf("format 4 packed-revprops = (%v, %d), want (false, 65536)", cfgFmt4.CompressPackedRevProps, cfgFmt4.RevPropPackSize)
	}
	if cfgFmt4.BlockSize != 4*1024 || cfgFmt4.L2PPageSize != 8192 || cfgFmt4.P2LPageSize != 1024*1024 {
		t.Fatalf("format 4 I/O defaults = (%d, %d, %d), want (4096, 8192, 1048576)", cfgFmt4.BlockSize, cfgFmt4.L2PPageSize, cfgFmt4.P2LPageSize)
	}

	cfgFmt6, err := readConfig(confPath, 6)
	if err != nil {
		t.Fatalf("readConfig(format 6) = %v", err)
	}
	if !cfgFmt6.CompressPackedRevProps || cfgFmt6.RevPropPackSize != 128*1024 {
		t.Fatalf("format 6 packed-revprops = (%v, %d), want (true, 131072)", cfgFmt6.CompressPackedRevProps, cfgFmt6.RevPropPackSize)
	}
	if cfgFmt6.BlockSize != 4*1024 || cfgFmt6.L2PPageSize != 8192 || cfgFmt6.P2LPageSize != 1024*1024 {
		t.Fatalf("format 6 I/O defaults = (%d, %d, %d), want (4096, 8192, 1048576)", cfgFmt6.BlockSize, cfgFmt6.L2PPageSize, cfgFmt6.P2LPageSize)
	}

	// Apache fs_fs.c:646-667 (verify_block_size) parses [io] sizes as int64 and
	// bounds only their byte size against SVN_MAX_OBJECT_SIZE (math.MaxInt).
	if strconv.IntSize == 64 {
		const aboveInt32Pow2 = int64(1) << 31 // 2,147,483,648 (> math.MaxInt32, <= math.MaxInt/1024)
		ioLarge := "[io]\nblock-size = 2147483648\nl2p-page-size = 2147483648\np2l-page-size = 2147483648\n"
		if err = os.WriteFile(confPath, []byte(ioLarge), 0o600); err != nil {
			t.Fatal(err)
		}
		cfgLarge, lErr := readConfig(confPath, 8)
		if lErr != nil {
			t.Fatalf("readConfig([io] > MaxInt32 power-of-two on 64-bit) = %v", lErr)
		}
		if cfgLarge.BlockSize != aboveInt32Pow2*1024 || cfgLarge.L2PPageSize != aboveInt32Pow2 || cfgLarge.P2LPageSize != aboveInt32Pow2*1024 {
			t.Fatalf("64-bit large [io] = (%d, %d, %d)", cfgLarge.BlockSize, cfgLarge.L2PPageSize, cfgLarge.P2LPageSize)
		}
	}
	// Values whose byte size exceeds math.MaxInt (e.g. 2^53 KiB == 2^63 B) must fail with ErrFSCorrupt.
	for _, oversized := range []string{
		"[io]\nblock-size = 9007199254740992\n",
		"[io]\np2l-page-size = 9007199254740992\n",
		"[io]\nl2p-page-size = 1152921504606846976\n", // 2^60 * 8 == 2^63 > MaxInt
	} {
		if err = os.WriteFile(confPath, []byte(oversized), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, oErr := readConfig(confPath, 8); !errors.Is(oErr, svn.ErrFSCorrupt) {
			t.Fatalf("readConfig(%q) = %v, want ErrFSCorrupt", oversized, oErr)
		}
	}
}

func TestCreateCompressionFormatBoundsAndShardBounds(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		format      int
		compression Compression
		wantCode    svn.Code
	}{
		{"fmt1_default", 1, "", 0},
		{"fmt1_none", 1, CompressionNone, 0},
		{"fmt1_zlib_rejected", 1, CompressionZlib, svn.ErrFSUnsupportedFormat},
		{"fmt1_lz4_rejected", 1, CompressionLZ4, svn.ErrFSUnsupportedFormat},
		{"fmt2_default", 2, "", 0},
		{"fmt2_zlib_default", 2, CompressionZlib, 0},
		{"fmt2_none_override_rejected", 2, CompressionNone, svn.ErrFSUnsupportedFormat},
		{"fmt3_zlib9_override_rejected", 3, "zlib-9", svn.ErrFSUnsupportedFormat},
		{"fmt3_zlib5_explicit_rejected", 3, "zlib-5", svn.ErrFSUnsupportedFormat},
		{"fmt4_none_allowed", 4, CompressionNone, 0},
		{"fmt4_zlib9_allowed", 4, "zlib-9", 0},
		{"fmt7_lz4_rejected", 7, CompressionLZ4, svn.ErrFSUnsupportedFormat},
		{"fmt8_lz4_allowed", 8, CompressionLZ4, 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := filepath.Join(t.TempDir(), "repo")
			fsys, err := Create(t.Context(), dir, CreateOptions{
				Format:      tc.format,
				Compression: tc.compression,
			})
			if tc.wantCode != 0 {
				if !errors.Is(err, tc.wantCode) {
					t.Fatalf("Create(%s) = %v, want %v", tc.name, err, tc.wantCode)
				}
				return
			}
			if err != nil {
				t.Fatalf("Create(%s) = %v", tc.name, err)
			}
			testutil.Close(t, fsys)
		})
	}

	// ShardSize > math.MaxInt32 is rejected by both Create and parseFormat (fs_fs.c:553).
	if _, err := Create(t.Context(), filepath.Join(t.TempDir(), "huge-shard"), CreateOptions{
		Format:    8,
		ShardSize: int64(math.MaxInt32) + 1,
	}); !errors.Is(err, svn.ErrIncorrectParams) {
		t.Fatalf("Create(ShardSize > MaxInt32) = %v, want ErrIncorrectParams", err)
	}
	if _, err := parseFormat([]byte("8\nlayout sharded " + strconv.FormatInt(int64(math.MaxInt32)+1, 10) + "\naddressing logical\n")); !errors.Is(err, svn.ErrFSUnsupportedFormat) {
		t.Fatalf("parseFormat(ShardSize > MaxInt32) = %v, want ErrFSUnsupportedFormat", err)
	}
}

func TestOpenUUIDFileTokenValidation(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		content string
		wantErr bool
	}{
		{"uuid_only", "11111111-2222-3333-4444-555555555555\n", false},
		{"uuid_and_instance", "11111111-2222-3333-4444-555555555555\n66666666-7777-8888-9999-aaaaaaaaaaaa\n", false},
		{"empty", "   \n\t\n", true},
		{"three_tokens", "11111111-2222-3333-4444-555555555555\n66666666-7777-8888-9999-aaaaaaaaaaaa\nextra\n", true},
		{"control_char_in_instance", "11111111-2222-3333-4444-555555555555\nbad\x07instance\n", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := filepath.Join(t.TempDir(), "repo")
			fsys, err := Create(t.Context(), dir, CreateOptions{Format: 8})
			if err != nil {
				t.Fatal(err)
			}
			testutil.Close(t, fsys)

			if err = os.WriteFile(filepath.Join(dir, "db", "uuid"), []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			reopened, openErr := Open(t.Context(), dir)
			if tc.wantErr {
				if !errors.Is(openErr, svn.ErrFSCorrupt) {
					t.Fatalf("Open(%s) = %v, want ErrFSCorrupt", tc.name, openErr)
				}
				return
			}
			if openErr != nil {
				t.Fatalf("Open(%s) = %v", tc.name, openErr)
			}
			testutil.Close(t, reopened)
		})
	}

	// Pre-format-7 repositories do not support db/uuid instance IDs; even if a
	// second token is present on disk, InstanceID() must remain empty so callers
	// (such as server's in-repo authz cache) treat format < 7 consistently.
	fmt6Dir := filepath.Join(t.TempDir(), "fmt6")
	fs6, err := Create(t.Context(), fmt6Dir, CreateOptions{Format: 6})
	if err != nil {
		t.Fatal(err)
	}
	testutil.Close(t, fs6)
	if err = os.WriteFile(filepath.Join(fmt6Dir, "db", "uuid"), []byte("11111111-2222-3333-4444-555555555555\n66666666-7777-8888-9999-aaaaaaaaaaaa\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reopened6, err := Open(t.Context(), fmt6Dir)
	if err != nil {
		t.Fatalf("Open(format 6 with 2-line uuid) = %v", err)
	}
	defer testutil.Close(t, reopened6)
	if got := reopened6.InstanceID(); got != "" {
		t.Fatalf("format 6 InstanceID() = %q, want empty", got)
	}
}

func TestNativeSvnadminVerifyCreatedFormats(t *testing.T) {
	t.Parallel()
	svnadminPath, err := exec.LookPath("svnadmin")
	if err != nil {
		t.Skip("svnadmin not installed")
	}
	for _, fmtNum := range []int{4, 6, 7, 8} {
		t.Run("format_"+strconv.Itoa(fmtNum), func(t *testing.T) {
			t.Parallel()
			repoDir := filepath.Join(t.TempDir(), "repo")
			// Create top-level SVN repository wrapper files expected by svnadmin,
			// then replace db/ with fsfs.Create at the target format.
			initCmd := exec.CommandContext(t.Context(), svnadminPath, "create", repoDir) //nolint:gosec // local svnadmin interop verification in t.TempDir()
			if out, runErr := initCmd.CombinedOutput(); runErr != nil {
				t.Fatalf("svnadmin create: %v\n%s", runErr, out)
			}
			if rmErr := os.RemoveAll(filepath.Join(repoDir, "db")); rmErr != nil {
				t.Fatal(rmErr)
			}
			fsDir := filepath.Join(t.TempDir(), "fs-only")
			fsys, createErr := Create(t.Context(), fsDir, CreateOptions{Format: fmtNum, ShardSize: 4})
			if createErr != nil {
				t.Fatalf("Create(format %d): %v", fmtNum, createErr)
			}
			testutil.Close(t, fsys)
			if renameErr := os.Rename(filepath.Join(fsDir, "db"), filepath.Join(repoDir, "db")); renameErr != nil {
				t.Fatal(renameErr)
			}

			verifyCmd := exec.CommandContext(t.Context(), svnadminPath, "verify", "--quiet", repoDir) //nolint:gosec // local svnadmin interop verification in t.TempDir()
			if out, verifyErr := verifyCmd.CombinedOutput(); verifyErr != nil && !strings.Contains(string(out), "Unsupported repository version") {
				t.Fatalf("svnadmin verify(format %d): %v\n%s", fmtNum, verifyErr, out)
			}
		})
	}
}

// --- format_config_conformity_test.go ---

func TestFormatDigitsNULAndEnumValidatorsConformity(t *testing.T) {
	t.Parallel()

	// 1. Apache Subversion read_format rejects '+'-prefixed format numbers,
	// '+'-prefixed shard sizes, and NUL bytes in db/format.
	for _, badFormat := range []string{
		"+8\nlayout sharded 1000\naddressing logical\n",
		"8\nlayout sharded +1000\naddressing logical\n",
		"8\x00\nlayout sharded 1000\naddressing logical\n",
		"8\nlayout sharded 1000\x00\naddressing logical\n",
	} {
		if _, err := parseFormat([]byte(badFormat)); !errors.Is(err, svn.ErrFSUnsupportedFormat) {
			t.Fatalf("parseFormat(%q) = %v, want ErrFSUnsupportedFormat", badFormat, err)
		}
	}

	// 2. readConfig rejects NUL bytes anywhere in db/fsfs.conf (comments,
	// section headers, keys, or values) with ErrFSCorrupt, while preserving
	// Apache svn_cstring_atoi acceptance of zlib-05 / zlib-+5.
	tmpDir := t.TempDir()
	confPath := filepath.Join(tmpDir, "fsfs.conf")
	for _, badConf := range []string{
		"# comment\x00with nul\n[rep-sharing]\nenable-rep-sharing = false\n",
		"[rep-sharing]\x00\nenable-rep-sharing = false\n",
		"[rep-sharing]\nenable-rep-sharing = fa\x00lse\n",
	} {
		if err := os.WriteFile(confPath, []byte(badConf), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := readConfig(confPath, 8); !errors.Is(err, svn.ErrFSCorrupt) {
			t.Fatalf("readConfig(%q) = %v, want ErrFSCorrupt", badConf, err)
		}
	}

	for _, okZlib := range []string{"zlib-5", "zlib-05", "zlib-+5"} {
		body := "[deltification]\ncompression = " + okZlib + "\n"
		if err := os.WriteFile(confPath, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := readConfig(confPath, 8)
		if err != nil {
			t.Fatalf("readConfig(%q): %v", okZlib, err)
		}
		if cfg.Compression != CompressionZlib || cfg.CompressionLevel != 5 {
			t.Fatalf("readConfig(%q) = (%q, %d), want (zlib, 5)", okZlib, cfg.Compression, cfg.CompressionLevel)
		}
	}

	// 3. Layout, Addressing, and Compression Valid() + String() contracts.
	if !LayoutLinear.Valid() || !LayoutSharded.Valid() || Layout("flat").Valid() || Layout("").Valid() {
		t.Fatal("unexpected Layout.Valid() result")
	}
	if LayoutSharded.String() != "sharded" {
		t.Fatalf("LayoutSharded.String() = %q", LayoutSharded.String())
	}
	if !AddressingPhysical.Valid() || !AddressingLogical.Valid() || Addressing("hybrid").Valid() || Addressing("").Valid() {
		t.Fatal("unexpected Addressing.Valid() result")
	}
	if AddressingLogical.String() != "logical" {
		t.Fatalf("AddressingLogical.String() = %q", AddressingLogical.String())
	}
	for _, validComp := range []Compression{
		CompressionNone, CompressionZlib, CompressionLZ4,
		"zlib-1", "zlib-5", "zlib-9",
	} {
		if !validComp.Valid() || validComp.String() != string(validComp) {
			t.Fatalf("Compression(%q).Valid() = false", validComp)
		}
	}
	for _, invalidComp := range []Compression{"", "zlib-0", "zlib-10", "zlib-+5", "zstd", "ZLIB"} {
		if invalidComp.Valid() {
			t.Fatalf("Compression(%q).Valid() = true, want false", invalidComp)
		}
	}
}

// --- fsfsconf_bounds_conformity_test.go ---

func TestParseCompressionLevelBoundsAndErrorIsolation(t *testing.T) {
	t.Parallel()

	validCases := []struct {
		name      string
		rawLevel  string
		wantLevel int
	}{
		{name: "min_int32_clamped_to_zero", rawLevel: strconv.Itoa(math.MinInt32), wantLevel: 0},
		{name: "negative_one_clamped_to_zero", rawLevel: "-1", wantLevel: 0},
		{name: "zero", rawLevel: "0", wantLevel: 0},
		{name: "level_1", rawLevel: "1", wantLevel: 1},
		{name: "default_5", rawLevel: "5", wantLevel: 5},
		{name: "level_8", rawLevel: "8", wantLevel: 8},
		{name: "max_zlib_9", rawLevel: "9", wantLevel: 9},
		{name: "above_max_clamped_to_9", rawLevel: "42", wantLevel: 9},
		{name: "max_int32_clamped_to_9", rawLevel: strconv.Itoa(math.MaxInt32), wantLevel: 9},
	}

	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			doc, err := config.Parse(strings.NewReader("[deltification]\ncompression-level = " + tc.rawLevel + "\n"))
			if err != nil {
				t.Fatalf("config.Parse: %v", err)
			}
			cfg := defaultConfig(8)
			if err = parseCompression(doc, 8, &cfg); err != nil {
				t.Fatalf("parseCompression(%q): %v", tc.rawLevel, err)
			}
			if cfg.Compression != CompressionZlib || cfg.CompressionLevel != tc.wantLevel {
				t.Fatalf("got (%q, %d), want (%q, %d)", cfg.Compression, cfg.CompressionLevel, CompressionZlib, tc.wantLevel)
			}
		})
	}

	invalidLevels := []string{
		strconv.FormatInt(int64(math.MaxInt32)+1, 10),
		strconv.FormatInt(int64(math.MinInt32)-1, 10),
		"9223372036854775807",
		"-9223372036854775808",
		"not-an-int",
	}
	for _, raw := range invalidLevels {
		t.Run("invalid_"+raw, func(t *testing.T) {
			t.Parallel()
			doc, err := config.Parse(strings.NewReader("[deltification]\ncompression-level = " + raw + "\n"))
			if err != nil {
				t.Fatalf("config.Parse: %v", err)
			}
			cfg := defaultConfig(8)
			before := cfg
			err = parseCompression(doc, 8, &cfg)
			if !errors.Is(err, svn.ErrFSCorrupt) {
				t.Fatalf("parseCompression(%q) error = %v, want ErrFSCorrupt", raw, err)
			}
			if cfg != before {
				t.Fatalf("parseCompression(%q) mutated Config on error: got %+v, want %+v", raw, cfg, before)
			}
		})
	}
}

func TestParsePackedRevpropPackSizeAddressableBounds(t *testing.T) {
	t.Parallel()

	// Exercise the 32-bit addressable limit branch directly even on 64-bit hosts,
	// setting compress-packed-revprops = true so partial Config mutation on error
	// is caught immediately.
	const max32KiB = int64(math.MaxInt32) / bytesPerKiB
	valid32Doc, err := config.Parse(strings.NewReader("[packed-revprops]\ncompress-packed-revprops = true\nrevprop-pack-size = " + strconv.FormatInt(max32KiB, 10) + "\n"))
	if err != nil {
		t.Fatalf("config.Parse(max32KiB): %v", err)
	}
	cfg32 := defaultConfig(8)
	if err = parsePackedRevpropSettingsWithLimit(valid32Doc, 8, &cfg32, math.MaxInt32); err != nil {
		t.Fatalf("parsePackedRevpropSettingsWithLimit(%d KiB, MaxInt32): %v", max32KiB, err)
	}
	if !cfg32.CompressPackedRevProps || cfg32.RevPropPackSize != max32KiB*bytesPerKiB {
		t.Fatalf("cfg32 = (%v, %d), want (true, %d)", cfg32.CompressPackedRevProps, cfg32.RevPropPackSize, max32KiB*bytesPerKiB)
	}

	overflow32Doc, err := config.Parse(strings.NewReader("[packed-revprops]\ncompress-packed-revprops = true\nrevprop-pack-size = " + strconv.FormatInt(max32KiB+1, 10) + "\n"))
	if err != nil {
		t.Fatalf("config.Parse(overflow32): %v", err)
	}
	overflow32Cfg := defaultConfig(8)
	before32 := overflow32Cfg
	if err = parsePackedRevpropSettingsWithLimit(overflow32Doc, 8, &overflow32Cfg, math.MaxInt32); !errors.Is(err, svn.ErrFSCorrupt) || !strings.Contains(err.Error(), "exceeds addressable limit") {
		t.Fatalf("parsePackedRevpropSettingsWithLimit(%d KiB, MaxInt32) = %v, want ErrFSCorrupt('exceeds addressable limit')", max32KiB+1, err)
	}
	if overflow32Cfg != before32 {
		t.Fatalf("parsePackedRevpropSettingsWithLimit mutated Config on error: got %+v, want %+v", overflow32Cfg, before32)
	}

	// Verify the platform parsePackedRevpropSettings ceiling (configInt's MaxInt32
	// bound on 64-bit, math.MaxInt/bytesPerKiB on 32-bit) with opposite boolean
	// input to confirm full error isolation.
	maxAllowedKiB := min(int64(math.MaxInt32), int64(math.MaxInt)/bytesPerKiB)
	validDoc, err := config.Parse(strings.NewReader("[packed-revprops]\ncompress-packed-revprops = true\nrevprop-pack-size = " + strconv.FormatInt(maxAllowedKiB, 10) + "\n"))
	if err != nil {
		t.Fatalf("config.Parse(maxAllowedKiB): %v", err)
	}
	cfg := defaultConfig(8)
	if err = parsePackedRevpropSettings(validDoc, 8, &cfg); err != nil {
		t.Fatalf("parsePackedRevpropSettings(%d KiB): %v", maxAllowedKiB, err)
	}
	if !cfg.CompressPackedRevProps || cfg.RevPropPackSize != maxAllowedKiB*bytesPerKiB {
		t.Fatalf("cfg = (%v, %d), want (true, %d)", cfg.CompressPackedRevProps, cfg.RevPropPackSize, maxAllowedKiB*bytesPerKiB)
	}

	overflowDoc, err := config.Parse(strings.NewReader("[packed-revprops]\ncompress-packed-revprops = true\nrevprop-pack-size = " + strconv.FormatInt(maxAllowedKiB+1, 10) + "\n"))
	if err != nil {
		t.Fatalf("config.Parse(overflow): %v", err)
	}
	overflowCfg := defaultConfig(8)
	before := overflowCfg
	if err = parsePackedRevpropSettings(overflowDoc, 8, &overflowCfg); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("parsePackedRevpropSettings(%d KiB) = %v, want ErrFSCorrupt", maxAllowedKiB+1, err)
	}
	if overflowCfg != before {
		t.Fatalf("parsePackedRevpropSettings mutated Config on error: got %+v, want %+v", overflowCfg, before)
	}
}

// --- metadata_bounds_conformity_test.go ---

type cancelMidMD5Reader struct {
	cancel context.CancelFunc
	sent   bool
}

func (r *cancelMidMD5Reader) Read(p []byte) (int, error) {
	if !r.sent {
		r.sent = true
		n := copy(p, "partial-md5-bytes")
		r.cancel()
		return n, nil
	}
	return 0, io.EOF
}

// TestMetadataRegularFilesASCIITokensAndCheckMD5Conformity verifies:
//   - validVisibleASCIIToken rejects non-ASCII bytes (>= 0x80) across SetUUID,
//     readUUIDLines (db/uuid), ParseID, parseIDBytes, and parseChanges.
//   - readVersionNumber, readBoundedFile, readNumber, and readCurrent reject
//     non-regular files (directories and /dev/null character devices) up front
//     and preserve underlying OS error chains (os.ErrNotExist / os.ErrPermission).
//   - checkMD5 reuses pooled MD5 hashers safely across mid-stream cancellation
//     and matches both lowercase and uppercase hex digests without extra allocs.
func TestMetadataRegularFilesASCIITokensAndCheckMD5Conformity(t *testing.T) {
	t.Parallel()

	verifySevenBitASCIITokenRejection(t)
	verifyMetadataNonRegularAndErrorChains(t)
	verifyPooledCheckMD5CaseFoldAndCancel(t)
}

func verifySevenBitASCIITokenRejection(t *testing.T) {
	t.Helper()
	ctx := t.Context()

	repoDir := filepath.Join(t.TempDir(), "repo")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	for _, badUUID := range []string{
		"11111111-2222-3333-4444-5555555555ü5",
		"11111111-2222-3333-4444-\x80\xff",
	} {
		if setErr := fsys.SetUUID(ctx, badUUID); !errors.Is(setErr, svn.ErrIncorrectParams) {
			t.Fatalf("SetUUID(%q) = %v, want ErrIncorrectParams", badUUID, setErr)
		}
	}

	for _, badID := range []string{
		"1\x80.0.r1/2",
		"1.0\xff.r1/2",
		"ü.0.r1/2",
	} {
		if _, pErr := ParseID(badID); !errors.Is(pErr, svn.ErrFSGeneral) {
			t.Fatalf("ParseID(%q) = %v, want ErrFSGeneral", badID, pErr)
		}
		if _, pbErr := parseIDBytes([]byte(badID)); !errors.Is(pbErr, svn.ErrFSGeneral) {
			t.Fatalf("parseIDBytes(%q) = %v, want ErrFSGeneral", badID, pbErr)
		}
	}

	if _, cErr := parseChanges([]byte("1\x80.0.r1/2 add-file true false /a.txt\n\n")); !errors.Is(cErr, svn.ErrFSCorrupt) {
		t.Fatalf("parseChanges(non-ASCII node ID) = %v, want ErrFSCorrupt", cErr)
	}

	// Corrupt db/uuid line 2 (instance ID) with non-ASCII bytes: Open must fail with ErrFSCorrupt.
	uuidFile := filepath.Join(repoDir, "db", "uuid")
	if err = os.WriteFile(uuidFile, []byte("11111111-2222-3333-4444-555555555555\ninst-\x80\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, openErr := Open(ctx, repoDir); !errors.Is(openErr, svn.ErrFSCorrupt) {
		t.Fatalf("Open(non-ASCII instance ID in db/uuid) = %v, want ErrFSCorrupt", openErr)
	}
}

func verifyMetadataNonRegularAndErrorChains(t *testing.T) {
	t.Helper()
	ctx := t.Context()

	// 1. Non-regular top-level "format" directory fails with ErrBadVersionFileFormat.
	badFormatRepo := filepath.Join(t.TempDir(), "bad-format")
	if err := os.MkdirAll(filepath.Join(badFormatRepo, "format"), 0o750); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, badFormatRepo); !errors.Is(err, svn.ErrBadVersionFileFormat) {
		t.Fatalf("Open(directory at format) = %v, want ErrBadVersionFileFormat", err)
	}

	// 2. Format 8 db/current missing preserves os.ErrNotExist inside ErrFSCorrupt;
	// directory or /dev/null symlink at db/current reports ErrFSCorrupt ("not a regular file").
	v8Dir := filepath.Join(t.TempDir(), "v8")
	v8FS, err := Create(ctx, v8Dir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, v8FS) })

	currentPath := filepath.Join(v8Dir, "db", "current")
	if err = os.Remove(currentPath); err != nil {
		t.Fatal(err)
	}
	_, missingErr := v8FS.YoungestRevision(ctx)
	if !errors.Is(missingErr, svn.ErrFSCorrupt) || !errors.Is(missingErr, os.ErrNotExist) {
		t.Fatalf("YoungestRevision(missing db/current) = %v, want ErrFSCorrupt wrapping os.ErrNotExist", missingErr)
	}

	if err = os.Mkdir(currentPath, 0o750); err != nil {
		t.Fatal(err)
	}
	if _, dirErr := v8FS.YoungestRevision(ctx); !errors.Is(dirErr, svn.ErrFSCorrupt) || !strings.Contains(dirErr.Error(), "not a regular file") {
		t.Fatalf("YoungestRevision(directory at db/current) = %v, want ErrFSCorrupt not a regular file", dirErr)
	}
	if err = os.Remove(currentPath); err != nil {
		t.Fatal(err)
	}
	verifyMetadataSymlinkBehavior(t, v8FS, v8Dir, currentPath)

	// Restore valid db/current and test POSIX permission preservation.
	if err = os.WriteFile(currentPath, []byte("0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		if err = os.Chmod(currentPath, 0o000); err != nil {
			t.Fatal(err)
		}
		_, permErr := v8FS.YoungestRevision(ctx)
		_ = os.Chmod(currentPath, 0o600)
		if !errors.Is(permErr, svn.ErrFSCorrupt) || !errors.Is(permErr, os.ErrPermission) {
			t.Fatalf("YoungestRevision(chmod 0000) = %v, want ErrFSCorrupt wrapping os.ErrPermission", permErr)
		}
	}

	// 3. Legacy Format 2 db/current directory fails with ErrFSCorrupt ("not a regular file").
	v2Dir := filepath.Join(t.TempDir(), "v2")
	v2FS, err := Create(ctx, v2Dir, CreateOptions{Format: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { testutil.Close(t, v2FS) })
	v2Current := filepath.Join(v2Dir, "db", "current")
	if err = os.Remove(v2Current); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(v2Current, 0o750); err != nil {
		t.Fatal(err)
	}
	if _, v2Err := v2FS.YoungestRevision(ctx); !errors.Is(v2Err, svn.ErrFSCorrupt) || !strings.Contains(v2Err.Error(), "not a regular file") {
		t.Fatalf("Format 2 YoungestRevision(directory at db/current) = %v, want ErrFSCorrupt not a regular file", v2Err)
	}

	// 4. Repository directories containing ".." inside a filename component
	// (such as "repo..backup") must succeed across Create, Open, and YoungestRevision.
	dotsDir := filepath.Join(t.TempDir(), "repo..backup")
	dotsFS, err := Create(ctx, dotsDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create(repo..backup) = %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, dotsFS) })
	reopenedDots, err := Open(ctx, dotsDir)
	if err != nil {
		t.Fatalf("Open(repo..backup) = %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, reopenedDots) })
	if rev, yErr := reopenedDots.YoungestRevision(ctx); yErr != nil || rev != 0 {
		t.Fatalf("YoungestRevision(repo..backup) = (%d, %v), want (0, nil)", rev, yErr)
	}
	verifyMetadataSymlinkBehavior(t, reopenedDots, dotsDir, filepath.Join(dotsDir, "db", "current"))
}

func verifyMetadataSymlinkBehavior(t *testing.T, v8FS *FS, v8Dir, currentPath string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	_ = os.Remove(currentPath)
	ctx := t.Context()

	// Readable character device symlink (/dev/null) fails with ErrFSCorrupt ("not a regular file").
	if err := os.Symlink("/dev/null", currentPath); err != nil {
		t.Fatal(err)
	}
	if _, devErr := v8FS.YoungestRevision(ctx); !errors.Is(devErr, svn.ErrFSCorrupt) || !strings.Contains(devErr.Error(), "not a regular file") {
		t.Fatalf("YoungestRevision(/dev/null at db/current) = %v, want ErrFSCorrupt not a regular file", devErr)
	}
	if err := os.Remove(currentPath); err != nil {
		t.Fatal(err)
	}

	// Both absolute and "../" symlinks to regular metadata files remain readable.
	sharedCurrent := filepath.Join(v8Dir, "shared-current")
	if err := os.WriteFile(sharedCurrent, []byte("0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{sharedCurrent, "../shared-current"} {
		if err := os.Symlink(target, currentPath); err != nil {
			t.Fatal(err)
		}
		if rev, symErr := v8FS.YoungestRevision(ctx); symErr != nil || rev != 0 {
			t.Fatalf("YoungestRevision(symlink -> %q) = (%d, %v), want (0, nil)", target, rev, symErr)
		}
		if err := os.Remove(currentPath); err != nil {
			t.Fatal(err)
		}
	}
}

func verifyPooledCheckMD5CaseFoldAndCancel(t *testing.T) {
	t.Helper()
	ctx := t.Context()

	// Cancel mid-stream to ensure pooled MD5 hasher is reset cleanly on return.
	cCtx, cancel := context.WithCancel(ctx)
	if err := checkMD5(cCtx, &cancelMidMD5Reader{cancel: cancel}, strings.Repeat("0", 32), "L2P"); !errors.Is(err, context.Canceled) {
		t.Fatalf("checkMD5(canceled) = %v, want context.Canceled", err)
	}

	payload := "verified-index-bytes-after-cancel\n"
	sum := md5.Sum([]byte(payload))
	lowerHex := hex.EncodeToString(sum[:])
	upperHex := strings.ToUpper(lowerHex)

	if err := checkMD5(ctx, strings.NewReader(payload), lowerHex, "L2P"); err != nil {
		t.Fatalf("checkMD5(lowercase match) = %v", err)
	}
	if err := checkMD5(ctx, strings.NewReader(payload), upperHex, "P2L"); err != nil {
		t.Fatalf("checkMD5(uppercase match) = %v", err)
	}
	if err := checkMD5(ctx, strings.NewReader(payload), strings.Repeat("f", 32), "P2L"); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("checkMD5(mismatch) = %v, want ErrFSCorrupt", err)
	}
}

// --- open_create_conf_conformity_test.go ---

func TestOpenNonRegularMetadataAndConfinedSetUUIDConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	for _, relTarget := range []string{"db/fs-type", "db/format", "db/fsfs.conf"} {
		repoDir := filepath.Join(t.TempDir(), "repo")
		created, err := Create(ctx, repoDir, CreateOptions{Format: 8})
		if err != nil {
			t.Fatalf("Create(%s): %v", relTarget, err)
		}
		testutil.Close(t, created)

		full := filepath.Join(repoDir, filepath.FromSlash(relTarget))
		_ = os.Remove(full)
		if err = os.MkdirAll(full, 0o750); err != nil {
			t.Fatalf("MkdirAll(%s): %v", relTarget, err)
		}
		_, openErr := Open(ctx, repoDir)
		if !errors.Is(openErr, svn.ErrFSCorrupt) || !strings.Contains(openErr.Error(), "not a regular file") {
			t.Fatalf("Open(directory at %s) = %v, want ErrFSCorrupt not a regular file", relTarget, openErr)
		}
	}

	verifyConfinedSetUUIDAndPermissions(t)
}

func verifyConfinedSetUUIDAndPermissions(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "setuuid-repo")
	fsys, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })
	origInstance := fsys.InstanceID()
	if origInstance == "" {
		t.Fatal("expected non-empty format 8 InstanceID")
	}

	uuidPath := filepath.Join(repoDir, "db", "uuid")
	currentPath := filepath.Join(repoDir, "db", "current")
	if runtime.GOOS != "windows" {
		if err = os.Chmod(currentPath, 0o640); err != nil {
			t.Fatalf("Chmod(current): %v", err)
		}
		if err = os.Chmod(uuidPath, 0o600); err != nil {
			t.Fatalf("Chmod(uuid): %v", err)
		}
	}

	const newUUID = "11111111-2222-4333-8444-555555555555"
	if err = fsys.SetUUID(ctx, newUUID); err != nil {
		t.Fatalf("SetUUID: %v", err)
	}
	if runtime.GOOS != "windows" {
		info, statErr := os.Stat(uuidPath)
		if statErr != nil {
			t.Fatalf("Stat(db/uuid) after SetUUID: %v", statErr)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("db/uuid mode after SetUUID = %v, want 0600", info.Mode().Perm())
		}
	}
	reopened, err := Open(ctx, repoDir)
	if err != nil {
		t.Fatalf("Open after SetUUID: %v", err)
	}
	defer testutil.Close(t, reopened)
	gotUUID, err := reopened.UUID(ctx)
	if err != nil || gotUUID != newUUID || reopened.InstanceID() != origInstance {
		t.Fatalf("reopened UUID/InstanceID = (%q, %q, %v), want (%q, %q, nil)", gotUUID, reopened.InstanceID(), err, newUUID, origInstance)
	}

	// Symlink at db/uuid must be rejected with ErrFSCorrupt without touching external target.
	outsideDir := t.TempDir()
	outsideTarget := filepath.Join(outsideDir, "outside-uuid")
	if err = os.WriteFile(outsideTarget, []byte("keep-intact\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(outsideTarget): %v", err)
	}
	_ = os.Remove(uuidPath)
	if symErr := os.Symlink(outsideTarget, uuidPath); symErr != nil {
		if runtime.GOOS == "windows" {
			return
		}
		t.Fatalf("Symlink(db/uuid): %v", symErr)
	}
	if err = fsys.SetUUID(ctx, "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("SetUUID(symlinked db/uuid) = %v, want ErrFSCorrupt", err)
	}
	outsideBytes, err := os.ReadFile(outsideTarget) //nolint:gosec // test temp file verification
	if err != nil || string(outsideBytes) != "keep-intact\n" {
		t.Fatalf("outsideTarget after rejected SetUUID = %q (err=%v), want keep-intact", outsideBytes, err)
	}
}

func TestLoadRepoMetaConcurrentMutationNoTornCache(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "concurrent-meta")
	seed, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, seed) })

	sharedCache := NewCache(DefaultCacheConfig())
	uuids := [...]string{
		"10000000-0000-4000-8000-000000000001",
		"10000000-0000-4000-8000-000000000002",
		"10000000-0000-4000-8000-000000000003",
		"10000000-0000-4000-8000-000000000004",
	}

	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for i := range 24 {
			_ = seed.SetUUID(ctx, uuids[i%len(uuids)])
		}
	}()
	for range 2 {
		go func() {
			defer wg.Done()
			for range 24 {
				h, oErr := OpenWithCache(ctx, repoDir, sharedCache)
				if oErr != nil {
					t.Errorf("OpenWithCache during concurrent SetUUID: %v", oErr)
					return
				}
				_ = h.Close()
			}
		}()
	}
	wg.Wait()

	const finalUUID = "99999999-8888-4777-8666-555555555555"
	if err = seed.SetUUID(ctx, finalUUID); err != nil {
		t.Fatalf("final SetUUID: %v", err)
	}
	settled, err := OpenWithCache(ctx, repoDir, sharedCache)
	if err != nil {
		t.Fatalf("settled OpenWithCache: %v", err)
	}
	defer testutil.Close(t, settled)
	got, err := settled.UUID(ctx)
	if err != nil || got != finalUUID {
		t.Fatalf("settled UUID = (%q, %v), want (%q, nil)", got, err, finalUUID)
	}
}

func TestCreateCompressionMatrixCancelAndZeroAllocConfigBool(t *testing.T) {
	// Not parallel: testing.AllocsPerRun requires no concurrent parallel tests.
	ctx := t.Context()

	cases := []struct {
		format      int
		compression Compression
		wantCode    svn.Code
	}{
		{1, "", 0},
		{1, CompressionNone, 0},
		{1, CompressionZlib, svn.ErrFSUnsupportedFormat},
		{2, CompressionZlib, 0},
		{2, CompressionNone, svn.ErrFSUnsupportedFormat},
		{3, "zlib-5", svn.ErrFSUnsupportedFormat},
		{4, CompressionNone, 0},
		{4, "zlib-9", 0},
		{7, CompressionLZ4, svn.ErrFSUnsupportedFormat},
		{8, CompressionLZ4, 0},
		{8, "zlib-0", svn.ErrIncorrectParams},
		{8, "bogus", svn.ErrIncorrectParams},
	}
	for _, tc := range cases {
		err := validateCreateCompression(tc.format, tc.compression)
		if tc.wantCode == 0 && err != nil {
			t.Fatalf("validateCreateCompression(%d, %q) = %v, want nil", tc.format, tc.compression, err)
		}
		if tc.wantCode != 0 && !errors.Is(err, tc.wantCode) {
			t.Fatalf("validateCreateCompression(%d, %q) = %v, want %v", tc.format, tc.compression, err, tc.wantCode)
		}
	}

	// Pre-canceled Create cleans up without leaving a partial directory.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	canceledRepo := filepath.Join(t.TempDir(), "canceled-create")
	if _, err := Create(canceledCtx, canceledRepo, CreateOptions{Format: 8}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Create(canceled) = %v, want context.Canceled", err)
	}
	if _, statErr := os.Stat(canceledRepo); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("canceledRepo exists after canceled Create: %v", statErr)
	}

	doc, err := config.Parse(bytes.NewReader([]byte("[caches]\nfail-stop = TrUe\n[debug]\nverify-before-commit = OfF\n")))
	if err != nil {
		t.Fatalf("config.Parse: %v", err)
	}
	allocs := testing.AllocsPerRun(100, func() {
		v1, e1 := configBool(doc, "caches", "fail-stop", false)
		v2, e2 := configBool(doc, "debug", "verify-before-commit", true)
		if e1 != nil || !v1 || e2 != nil || v2 {
			t.Fatalf("configBool = (%v,%v) (%v,%v)", v1, e1, v2, e2)
		}
	})
	if allocs != 0 {
		t.Fatalf("configBool allocated %.1f objects/op, want 0", allocs)
	}

	verifyMidReadMutationSkipsCaching(t)
	verifyUUIDEntropyFailureAndRenameContextCancel(t)
}

type failingEntropyReader struct{ err error }

func (r failingEntropyReader) Read([]byte) (int, error) { return 0, r.err }

func verifyUUIDEntropyFailureAndRenameContextCancel(t *testing.T) {
	t.Helper()
	ctx := t.Context()

	origReader := uuidEntropyReader
	simErr := errors.New("simulated CSPRNG failure")
	uuidEntropyReader = failingEntropyReader{err: simErr}
	defer func() { uuidEntropyReader = origReader }()

	failRepo := filepath.Join(t.TempDir(), "entropy-fail")
	if _, err := Create(ctx, failRepo, CreateOptions{Format: 8}); !errors.Is(err, simErr) {
		t.Fatalf("Create(failing entropy) = %v, want %v", err, simErr)
	}
	if _, statErr := os.Stat(failRepo); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("failRepo left behind on entropy failure: %v", statErr)
	}
	// Monotonic fallback in randomUUID never emits duplicate zeroed UUIDs.
	u1, u2 := randomUUID(), randomUUID()
	if u1 == u2 {
		t.Fatalf("randomUUID fallback produced duplicate UUID %q", u1)
	}
	uuidEntropyReader = origReader

	rootDir := t.TempDir()
	dbRoot, err := os.OpenRoot(rootDir)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer func() { _ = dbRoot.Close() }()
	cCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err = renameInRootWithRetry(cCtx, dbRoot, "src", "dst"); !errors.Is(err, context.Canceled) {
		t.Fatalf("renameInRootWithRetry(canceled) = %v, want context.Canceled", err)
	}
}

func verifyMidReadMutationSkipsCaching(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "deterministic-torn-stamp")
	seed, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	defer testutil.Close(t, seed)

	absRepo, err := filepath.Abs(repoDir)
	if err != nil {
		t.Fatalf("Abs: %v", err)
	}
	cache := NewCache(DefaultCacheConfig())
	const mutatedUUID = "77777777-6666-4555-8444-333333333333"
	mutated := false
	repoMetaAfterReadHook = func() {
		if mutated {
			return
		}
		mutated = true
		if sErr := seed.SetUUID(ctx, mutatedUUID); sErr != nil {
			t.Errorf("SetUUID inside repoMetaAfterReadHook: %v", sErr)
		}
	}
	defer func() { repoMetaAfterReadHook = nil }()

	opened, err := OpenWithCache(ctx, absRepo, cache)
	if err != nil {
		t.Fatalf("OpenWithCache during mid-read mutation: %v", err)
	}
	_ = opened.Close()
	if !mutated {
		t.Fatal("expected repoMetaAfterReadHook to fire during cold OpenWithCache")
	}
	if _, ok := cache.repos.get(absRepo); ok || cache.repos.entryCount() != 0 {
		t.Fatalf("torn loadRepoMeta inserted entry into cache.repos (count=%d), want 0", cache.repos.entryCount())
	}

	// Subsequent uncontended OpenWithCache populates cache.repos with mutatedUUID.
	repoMetaAfterReadHook = nil
	settled, err := OpenWithCache(ctx, absRepo, cache)
	if err != nil {
		t.Fatalf("OpenWithCache(settled): %v", err)
	}
	defer testutil.Close(t, settled)
	gotUUID, err := settled.UUID(ctx)
	if err != nil || gotUUID != mutatedUUID || cache.repos.entryCount() != 1 {
		t.Fatalf("settled OpenWithCache = (uuid=%q, count=%d, err=%v), want (%q, 1, nil)", gotUUID, cache.repos.entryCount(), err, mutatedUUID)
	}
}

// --- open_uuid_id_conformity_test.go ---

func TestOpenVersionLineUUIDLineDelimitersPermissionAndIDHelpersConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// 1. Registered fs.Opener returns an untyped nil FS interface on failure
	// (never a typed-nil (*FS)(nil) inside fs.FS).
	missingFS, missingErr := fsapi.Open(ctx, filepath.Join(t.TempDir(), "does-not-exist"))
	if missingFS != nil || !errors.Is(missingErr, svn.ErrFSNotFound) {
		t.Fatalf("fs.Open(missing) = (%#v, %v), want (nil, ErrFSNotFound)", missingFS, missingErr)
	}

	// 2. <repo>/format follows Apache svn_io_read_version_file (E125006):
	// multi-line and CRLF "5\r\n" succeed, while leading spaces (" 5\n"),
	// trailing tokens on line 1 ("5 extra\n"), "+5\n", and empty files fail.
	baseDir := filepath.Join(t.TempDir(), "repo")
	created, err := Create(ctx, baseDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	testutil.Close(t, created)

	repoFmtPath := filepath.Join(baseDir, "format")
	for _, validRepoFmt := range []string{
		"5\n",
		"5\r\n",
		"5\r",
		"5\rcomment\n",
		"5\n# trailing comment line\n",
	} {
		if err = os.WriteFile(repoFmtPath, []byte(validRepoFmt), 0o600); err != nil {
			t.Fatal(err)
		}
		f, openErr := Open(ctx, baseDir)
		if openErr != nil {
			t.Fatalf("Open(repo format %q): %v", validRepoFmt, openErr)
		}
		testutil.Close(t, f)
	}
	for _, invalidRepoFmt := range []string{
		"",
		" 5\n",
		"+5\n",
		"5 extra\n",
		"5\x00\n",
	} {
		if err = os.WriteFile(repoFmtPath, []byte(invalidRepoFmt), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, openErr := Open(ctx, baseDir); !errors.Is(openErr, svn.ErrBadVersionFileFormat) {
			t.Fatalf("Open(repo format %q) = %v, want ErrBadVersionFileFormat", invalidRepoFmt, openErr)
		}
	}
	if err = os.WriteFile(repoFmtPath, []byte("5\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 3. db/fs-type rejects NUL bytes and oversized files with ErrFSCorrupt,
	// and db/format > maxSmallMetadataBytes returns ErrFSCorrupt (not ErrFSNotFound).
	fsTypePath := filepath.Join(baseDir, "db", "fs-type")
	if err = os.WriteFile(fsTypePath, []byte("fsfs\x00\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, openErr := Open(ctx, baseDir); !errors.Is(openErr, svn.ErrFSCorrupt) {
		t.Fatalf("Open(fs-type with NUL) = %v, want ErrFSCorrupt", openErr)
	}
	if err = os.WriteFile(fsTypePath, []byte("fsfs\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	repoRoot, err := os.OpenRoot(baseDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repoRoot.Close() })

	dbFmtPath := filepath.Join(baseDir, "db", "format")
	origDBFmt, err := repoRoot.ReadFile("db/format")
	if err != nil {
		t.Fatal(err)
	}
	if err = repoRoot.Chmod("db/format", 0o600); err != nil {
		t.Fatal(err)
	}
	if err = repoRoot.WriteFile("db/format", bytes.Repeat([]byte("8"), int(maxSmallMetadataBytes)+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, openErr := Open(ctx, baseDir); !errors.Is(openErr, svn.ErrFSCorrupt) {
		t.Fatalf("Open(oversized db/format) = %v, want ErrFSCorrupt", openErr)
	}
	if err = repoRoot.WriteFile("db/format", origDBFmt, 0o600); err != nil {
		t.Fatal(err)
	}

	// 4. db/uuid is strictly line-delimited (Apache E200002): space-separated
	// tokens on line 1 or blank leading/middle lines fail with ErrFSCorrupt,
	// while CRLF 1-line and 2-line files succeed.
	uuidPath := filepath.Join(baseDir, "db", "uuid")
	for _, badUUID := range []string{
		"11111111-2222-3333-4444-555555555555 66666666-7777-8888-9999-aaaaaaaaaaaa\n",
		"\n11111111-2222-3333-4444-555555555555\n",
		"11111111-2222-3333-4444-555555555555\n\n66666666-7777-8888-9999-aaaaaaaaaaaa\n",
	} {
		if err = os.WriteFile(uuidPath, []byte(badUUID), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, openErr := Open(ctx, baseDir); !errors.Is(openErr, svn.ErrFSCorrupt) {
			t.Fatalf("Open(db/uuid=%q) = %v, want ErrFSCorrupt", badUUID, openErr)
		}
	}
	for _, validUUID := range []string{
		"11111111-2222-3333-4444-555555555555\n\n",
		"11111111-2222-3333-4444-555555555555\n66666666-7777-8888-9999-aaaaaaaaaaaa\n\n",
		"11111111-2222-3333-4444-555555555555\r\n66666666-7777-8888-9999-aaaaaaaaaaaa\r\n",
	} {
		if err = os.WriteFile(uuidPath, []byte(validUUID), 0o600); err != nil {
			t.Fatal(err)
		}
		fValid, openErr := Open(ctx, baseDir)
		if openErr != nil {
			t.Fatalf("Open(db/uuid=%q): %v", validUUID, openErr)
		}
		testutil.Close(t, fValid)
	}
	fCRLF, err := Open(ctx, baseDir)
	if err != nil {
		t.Fatalf("Open(CRLF db/uuid): %v", err)
	}
	if gotUUID, uErr := fCRLF.UUID(ctx); uErr != nil || gotUUID != "11111111-2222-3333-4444-555555555555" || fCRLF.InstanceID() != "66666666-7777-8888-9999-aaaaaaaaaaaa" {
		t.Fatalf("CRLF UUID/InstanceID = (%q, %q, %v)", gotUUID, fCRLF.InstanceID(), uErr)
	}
	testutil.Close(t, fCRLF)

	// 5. Permission errors on db/format (when running unprivileged on POSIX)
	// surface os.ErrPermission without being masked as ErrFSNotFound.
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		if err = os.Chmod(dbFmtPath, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dbFmtPath, 0o600) })
		_, permErr := fsapi.Open(ctx, baseDir)
		if !errors.Is(permErr, os.ErrPermission) || errors.Is(permErr, svn.ErrFSNotFound) {
			t.Fatalf("fs.Open(chmod 0000 db/format) = %v, want os.ErrPermission (not ErrFSNotFound)", permErr)
		}
		if err = os.Chmod(dbFmtPath, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// 6. Generic parseNonNegInt64 and parseIDBytes boundary checks.
	maxStr := strconv.FormatInt(math.MaxInt64, 10)
	overflowStr := strconv.FormatUint(uint64(math.MaxInt64)+1, 10)
	if v, ok := parseNonNegInt64(maxStr); !ok || v != math.MaxInt64 {
		t.Fatalf("parseNonNegInt64(MaxInt64) = (%d, %v)", v, ok)
	}
	if _, ok := parseNonNegInt64(overflowStr); ok {
		t.Fatalf("parseNonNegInt64(%s) unexpectedly succeeded", overflowStr)
	}
	id, err := parseIDBytes([]byte("0-1._a2.r" + maxStr + "/42"))
	if err != nil || id.Node != "0-1" || id.Copy != "_a2" || id.Revision != svn.Revnum(math.MaxInt64) || id.Item != 42 {
		t.Fatalf("parseIDBytes(valid) = (%+v, %v)", id, err)
	}
}
