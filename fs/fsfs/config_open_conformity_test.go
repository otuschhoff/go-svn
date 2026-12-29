package fsfs

import (
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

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
