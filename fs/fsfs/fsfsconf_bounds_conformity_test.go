package fsfs

import (
	"errors"
	"math"
	"strconv"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/config"
	"github.com/otuschhoff/go-svn/svn"
)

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
