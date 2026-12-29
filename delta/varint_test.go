package delta

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"math"
	"testing"
)

func TestVarintVectors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		value uint64
		want  []byte
	}{
		{0, []byte{0x00}},
		{127, []byte{0x7f}},
		{128, []byte{0x81, 0x00}},
		{130, []byte{0x81, 0x02}},
		{16383, []byte{0xff, 0x7f}},
		{16384, []byte{0x81, 0x80, 0x00}},
		{math.MaxUint64, []byte{0x81, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x7f}},
	}
	for _, test := range tests {
		encoded := appendVarint(nil, test.value)
		if !bytes.Equal(encoded, test.want) {
			t.Errorf("appendVarint(%d) = %x, want %x", test.value, encoded, test.want)
		}
		decoded, err := readVarint(bufio.NewReader(bytes.NewReader(encoded)))
		if err != nil || decoded != test.value {
			t.Errorf("readVarint(%x) = %d, %v", encoded, decoded, err)
		}
		pos := 0
		consumed, err := consumeVarint(encoded, &pos)
		if err != nil || consumed != test.value || pos != len(encoded) {
			t.Errorf("consumeVarint(%x) = (%d, pos=%d, err=%v)", encoded, consumed, pos, err)
		}
	}
}

func TestVarintOverflowTruncationAndNilGuards(t *testing.T) {
	t.Parallel()

	// 1. Overflow at 10th byte (MaxUint64 + 1 = 2^64) and 11-byte continuation run.
	overflow64 := []byte{0x82, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x00}
	elevenBytes := bytes.Repeat([]byte{0x81}, maxEncodedVarintLen+1)
	for _, bad := range [][]byte{overflow64, elevenBytes} {
		if _, err := readVarint(bytes.NewReader(bad)); !errors.Is(err, errVarintOverflow) {
			t.Fatalf("readVarint(%x) = %v, want errVarintOverflow", bad, err)
		}
		pos := 0
		if _, err := consumeVarint(bad, &pos); !errors.Is(err, errVarintOverflow) {
			t.Fatalf("consumeVarint(%x) = %v, want errVarintOverflow", bad, err)
		}
	}

	// 2. Truncated continuation byte and empty slice.
	for _, truncated := range [][]byte{nil, {0x81}, {0x81, 0x80}} {
		if _, err := readVarint(bytes.NewReader(truncated)); err == nil {
			t.Fatalf("readVarint(%x) unexpectedly succeeded", truncated)
		}
		pos := 0
		if _, err := consumeVarint(truncated, &pos); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("consumeVarint(%x) = %v, want ErrUnexpectedEOF", truncated, err)
		}
	}

	// 3. Nil reader / nil or negative position cursor never panic.
	if _, err := readVarint(nil); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("readVarint(nil) = %v, want ErrUnexpectedEOF", err)
	}
	if _, err := consumeVarint([]byte{0x01}, nil); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("consumeVarint(nil pos) = %v, want ErrUnexpectedEOF", err)
	}
	neg := -1
	if _, err := consumeVarint([]byte{0x01}, &neg); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("consumeVarint(neg pos) = %v, want ErrUnexpectedEOF", err)
	}
}
