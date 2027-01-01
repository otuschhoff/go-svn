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

	maxAllowedKiB := min(int64(math.MaxInt32), int64(math.MaxInt)/bytesPerKiB)
	validDoc, err := config.Parse(strings.NewReader("[packed-revprops]\nrevprop-pack-size = " + strconv.FormatInt(maxAllowedKiB, 10) + "\n"))
	if err != nil {
		t.Fatalf("config.Parse(maxAllowedKiB): %v", err)
	}
	cfg := defaultConfig(8)
	if err = parsePackedRevpropSettings(validDoc, 8, &cfg); err != nil {
		t.Fatalf("parsePackedRevpropSettings(%d KiB): %v", maxAllowedKiB, err)
	}
	if cfg.RevPropPackSize != maxAllowedKiB*bytesPerKiB {
		t.Fatalf("RevPropPackSize = %d, want %d", cfg.RevPropPackSize, maxAllowedKiB*bytesPerKiB)
	}

	overflowDoc, err := config.Parse(strings.NewReader("[packed-revprops]\nrevprop-pack-size = " + strconv.FormatInt(maxAllowedKiB+1, 10) + "\n"))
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
