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

func TestPython(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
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
			cmd := exec.CommandContext(t.Context(), python, "-c", "import sys,zlib;sys.stdout.buffer.write(zlib.compress(sys.stdin.buffer.read()))") //nolint:gosec // integration test invokes local python3
			cmd.Stdin = bytes.NewReader(data)
			want, cmdErr := cmd.Output()
			if cmdErr != nil {
				t.Fatal(cmdErr)
			}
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
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip(err)
	}
	pattern := []byte("0123456789abcdef")
	for _, tc := range []struct {
		name string
		tail int
	}{
		{"short-lookahead-slides-out-window-multiple", 100},
		{"full-lookahead-preserves-window-multiple", 300},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := make([]byte, window+maxDist+tc.tail)
			r := rand.NewChaCha8([32]byte{42})
			_, _ = r.Read(data)
			copy(data[window:], pattern)
			copy(data[window+maxDist:], pattern)

			cmd := exec.CommandContext(t.Context(), python, "-c", "import sys,zlib;sys.stdout.buffer.write(zlib.compress(sys.stdin.buffer.read()))")
			cmd.Stdin = bytes.NewReader(data)
			want, cmdErr := cmd.Output()
			if cmdErr != nil {
				t.Fatal(cmdErr)
			}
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
