//go:build integration

package zlibcompat

import (
	"bytes"
	"compress/zlib"
	"io"
	"math/rand/v2"
	"os/exec"
	"testing"
)

func pythonZlibCompress(t *testing.T, data []byte) []byte {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "python3", "-c", "import sys,zlib;sys.stdout.buffer.write(zlib.compress(sys.stdin.buffer.read()))")
	cmd.Stdin = bytes.NewReader(data)
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestPython(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip(err)
	}
	r := rand.NewChaCha8([32]byte{29})
	for _, n := range []int{0, 1, 2, 3, 17, 257, 1024, 16383, 32768, 65536, 100001, 1 << 20} {
		data := make([]byte, n)
		_, _ = r.Read(data)
		for _, mask := range []byte{255, 31, 3, 0} {
			for i := range data {
				data[i] &= mask
			}
			want := pythonZlibCompress(t, data)
			got, compErr := Compress(t.Context(), data)
			if compErr != nil {
				t.Fatal(compErr)
			}
			if !bytes.Equal(got, want) {
				i := 0
				for i < min(len(got), len(want)) && got[i] == want[i] {
					i++
				}
				t.Errorf("size %d mask %d mismatch at %d lengths %d/%d", n, mask, i, len(got), len(want))
			}
			z, zErr := zlib.NewReader(bytes.NewReader(got))
			if zErr != nil {
				t.Fatal(zErr)
			}
			decoded, readErr := io.ReadAll(z)
			if closeErr := z.Close(); closeErr != nil {
				t.Fatal(closeErr)
			}
			if readErr != nil || !bytes.Equal(data, decoded) {
				t.Fatal(n, mask, readErr)
			}
		}
	}
}

func TestPythonWindowSlideBoundary(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip(err)
	}
	pattern := []byte("0123456789abcdef")
	for _, tc := range []struct {
		name string
		tail int
	}{
		{"short-lookahead-slides-out-window-multiple", 100},
		{"below-min-lookahead-boundary", window - maxDist - 1},
		{"at-min-lookahead-boundary", window - maxDist},
		{"full-lookahead-preserves-window-multiple", 300},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := make([]byte, window+maxDist+tc.tail)
			r := rand.NewChaCha8([32]byte{42})
			_, _ = r.Read(data)
			// Compressible filler ensures the final block is Huffman-coded (not stored),
			// and distinct prefixes before each pattern ensure Compress enters the match
			// check at exact offset window+maxDist rather than matching earlier.
			for i := range data {
				data[i] &= 3
			}
			copy(data[window-3:window], "ABC")
			copy(data[window:], pattern)
			copy(data[window+maxDist-3:window+maxDist], "XYZ")
			copy(data[window+maxDist:], pattern)

			want := pythonZlibCompress(t, data)
			got, compErr := Compress(t.Context(), data)
			if compErr != nil {
				t.Fatal(compErr)
			}
			if !bytes.Equal(got, want) {
				i := 0
				for i < min(len(got), len(want)) && got[i] == want[i] {
					i++
				}
				t.Fatalf("tail=%d mismatch at %d lengths %d/%d", tc.tail, i, len(got), len(want))
			}
		})
	}
}
