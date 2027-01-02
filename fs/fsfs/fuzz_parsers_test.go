package fsfs

import (
	"bytes"
	"compress/zlib"
	"io"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

func FuzzConfigAndMetadata(f *testing.F) {
	f.Add([]byte("[caches]\nfail-stop = true\n[rep-sharing]\nenable-rep-sharing = true\n[deltification]\nenable-dir-deltification = true\nenable-props-deltification = true\nmax-deltification-walk = 1023\nmax-linear-deltification = 16\ncompression = lz4\n[packed-revprops]\nrevprop-pack-size = 64\ncompress-packed-revprops = true\n[io]\nblock-size = 64\nl2p-page-size = 8192\np2l-page-size = 1024\n[debug]\nverify-before-commit = false\n"))
	f.Add([]byte("[deltification]\ncompression-level = 9\n"))
	f.Add([]byte("8\nlayout sharded 1000\naddressing logical\n"))
	f.Add([]byte("4\nlayout linear\n"))
	f.Add([]byte("6\nlayout sharded 4\naddressing physical\n"))

	supportedFormats := [...]int{1, 2, 3, 4, 6, 7, 8}
	f.Fuzz(func(t *testing.T, data []byte) {
		for _, fmtNum := range supportedFormats {
			cfg, err := parseConfigBytes(data, fmtNum)
			if err != nil {
				continue
			}
			if cfg.Compression != CompressionNone && cfg.Compression != CompressionZlib && cfg.Compression != CompressionLZ4 {
				t.Fatalf("format %d produced invalid Compression %q", fmtNum, cfg.Compression)
			}
			if cfg.CompressionLevel < 0 || cfg.CompressionLevel > maxZlibLevel {
				t.Fatalf("format %d produced out-of-bounds CompressionLevel %d", fmtNum, cfg.CompressionLevel)
			}
			if cfg.BlockSize <= 0 || cfg.L2PPageSize <= 0 || cfg.P2LPageSize <= 0 || cfg.RevPropPackSize <= 0 {
				t.Fatalf("format %d produced non-positive page/block/pack size: %+v", fmtNum, cfg)
			}
		}

		parsedFmt, fmtErr := parseFormat(data)
		if fmtErr == nil {
			if !parsedFmt.Layout.Valid() || !parsedFmt.Addressing.Valid() {
				t.Fatalf("parseFormat returned invalid enum: %+v", parsedFmt)
			}
			if parsedFmt.Layout == LayoutSharded && parsedFmt.ShardSize <= 0 {
				t.Fatalf("sharded format has non-positive ShardSize: %+v", parsedFmt)
			}
		}
	})
}

func FuzzPackedRevpropsAndManifest(f *testing.F) {
	f.Add([]byte("1.0\n1.0\n1.0\n"), uint16(3))
	f.Add([]byte("1\n2\n4\n4\n\nEND\nEND\n"), uint16(0))
	f.Add([]byte("0\n10\n20\n30\n"), uint16(4))

	const rawPackText = "1\n1\n4\n\nEND\n"
	var compressedSeed bytes.Buffer
	compressedSeed.WriteByte(byte(len(rawPackText)))
	zw := zlib.NewWriter(&compressedSeed)
	_, _ = zw.Write([]byte(rawPackText))
	_ = zw.Close()
	f.Add(compressedSeed.Bytes(), uint16(0))

	f.Fuzz(func(t *testing.T, data []byte, hint uint16) {
		expectedCount := int(hint % 8)
		files, cost, mErr := parseRevpropManifestBytes(data, expectedCount)
		if mErr == nil {
			if expectedCount > 0 && len(files) != expectedCount {
				t.Fatalf("manifest len = %d, want %d", len(files), expectedCount)
			}
			if cost < 0 {
				t.Fatalf("negative manifest byte cost %d", cost)
			}
		}

		shardSize := int64(hint%8) + 1
		offsets, pErr := parsePackManifestOffsets(data, shardSize)
		if pErr == nil && int64(len(offsets)) != shardSize {
			t.Fatalf("pack manifest offsets len = %d, want %d", len(offsets), shardSize)
		}

		targetRev := svn.Revnum(hint%16) + 1
		start, values, rErr := parseRevpropPack(data, targetRev)
		if rErr == nil {
			idx := int64(targetRev) - start
			if idx < 0 || idx >= int64(len(values)) {
				t.Fatalf("parseRevpropPack start=%d len=%d does not cover rev %d", start, len(values), targetRev)
			}
		}
		if decoded, dErr := decodePackedString(data); dErr == nil {
			dStart, dVals, dpErr := parseRevpropPack(decoded, targetRev)
			if dpErr == nil {
				idx := int64(targetRev) - dStart
				if idx < 0 || idx >= int64(len(dVals)) {
					t.Fatalf("decoded parseRevpropPack start=%d len=%d does not cover rev %d", dStart, len(dVals), targetRev)
				}
			}
		}
	})
}

func FuzzLockDigestAndDeltaStream(f *testing.F) {
	validLock := []byte(
		"K 4\npath\nV 6\n/a.txt\n" +
			"K 5\ntoken\nV 52\nopaquelocktoken:11111111-2222-4333-8444-555555555555\n" +
			"K 5\nowner\nV 5\nalice\n" +
			"K 7\ncomment\nV 4\nnote\n" +
			"K 14\nis_dav_comment\nV 1\n0\n" +
			"K 13\ncreation_date\nV 27\n2026-01-02T03:04:05.000000Z\n" +
			"K 8\nchildren\nV 33\n0123456789abcdef0123456789abcdef\n\n" +
			"END\n",
	)
	f.Add(validLock)
	f.Add([]byte("K 8\nchildren\nV 66\n0123456789abcdef0123456789abcdef\n0123456789abcdef0123456789abcdef\n\nEND\n"))
	f.Add([]byte("PLAIN\nhello\nENDREP\n"))
	f.Add([]byte("DELTA\nSVN\x00\x00\x00\x05\x02\x05\x85hello\nENDREP\n"))

	f.Fuzz(func(t *testing.T, data []byte) {
		lock, children, err := decodeLockAndChildren(data)
		if err == nil {
			if lock != nil && (lock.Path == "" || lock.Path[0] != '/' || lock.Owner == "" || lock.Token == "") {
				t.Fatalf("decodeLockAndChildren returned malformed lock: %+v", lock)
			}
			for _, child := range children {
				if len(child) == 0 {
					t.Fatal("parseLockChildrenBytes returned empty child digest")
				}
			}
		}

		// Exercise logical footer, L2P header, and P2L section decoders in memory.
		r := bytes.NewReader(data)
		n := int64(len(data))
		_, _ = readFooter(r, n)
		_, _ = readHeader(t.Context(), r, n, 0, 1)
		_, _ = parseP2LSection(t.Context(), io.NewSectionReader(r, 0, n), n, n, 0)
	})
}
