package zlibcompat

import (
	"bytes"
	"compress/zlib"
	"io"
	"testing"
)

func TestMatchAtExactMaxDist(t *testing.T) {
	t.Parallel()

	// Construct a buffer where a 16-byte pattern at offset 1 recurs at offset
	// 1 + maxDist (exact boundary j == limit, where zlib's do-while loop still
	// evaluates the initial candidate) and verify maxDist + 1 is rejected.
	pattern := []byte("0123456789abcdef")
	data := make([]byte, 1+maxDist+len(pattern)+8)
	for i := range data {
		data[i] = byte(i*31 + 7)
	}
	copy(data[1:], pattern)
	copy(data[1+maxDist:], pattern)

	m := newMatcher(data)
	defer m.release()

	gotLen, gotDist := m.match(1+maxDist, 1, 0)
	if gotLen < len(pattern) || gotDist != maxDist {
		t.Fatalf("match at exact maxDist = (%d, %d), want (>= %d, %d)", gotLen, gotDist, len(pattern), maxDist)
	}

	// Distance maxDist+1 must be rejected even when the bytes at 2+maxDist
	// match offset 1 identically.
	farData := bytes.Clone(data)
	copy(farData[2+maxDist:], pattern)
	farMatcher := newMatcher(farData)
	defer farMatcher.release()
	if rejLen, rejDist := farMatcher.match(2+maxDist, 1, 0); rejLen != 0 || rejDist != 0 {
		t.Fatalf("match at maxDist+1 = (%d, %d), want (0, 0)", rejLen, rejDist)
	}

	// Verify full Compress round-trip on the boundary buffer.
	compressed, err := Compress(t.Context(), data)
	if err != nil {
		t.Fatal(err)
	}
	zr, err := zlib.NewReader(bytes.NewReader(compressed))
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := io.ReadAll(zr)
	if closeErr := zr.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if err != nil || !bytes.Equal(decoded, data) {
		t.Fatalf("round-trip mismatch: err=%v len=%d/%d", err, len(decoded), len(data))
	}
}
