package fsfs

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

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
