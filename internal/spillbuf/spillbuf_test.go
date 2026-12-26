package spillbuf

import (
	"bytes"
	"errors"
	"io"
	"math"
	"strings"
	"testing"
)

func TestWriteAndSpillBoundary(t *testing.T) {
	var sb Buffer
	defer func() { _ = sb.Close() }()

	chunk := bytes.Repeat([]byte("x"), 32<<10)
	for range MaxInMemoryBytes / len(chunk) {
		if _, err := sb.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	if sb.Spilled() || sb.Cap() < MaxInMemoryBytes || sb.Cap() > maxPooledCap || sb.Size() != MaxInMemoryBytes {
		t.Fatalf("at 256 KiB: spilled=%v cap=%d size=%d", sb.Spilled(), sb.Cap(), sb.Size())
	}
	if _, err := sb.Write([]byte("!")); err != nil {
		t.Fatal(err)
	}
	if !sb.Spilled() || sb.Cap() != 0 || sb.Size() != MaxInMemoryBytes+1 {
		t.Fatalf("after spill: spilled=%v cap=%d size=%d", sb.Spilled(), sb.Cap(), sb.Size())
	}
	r1, err := sb.Reader()
	if err != nil {
		t.Fatal(err)
	}
	r2, err := sb.OpenReader()
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()

	got1, err := io.ReadAll(r1)
	if err != nil || len(got1) != MaxInMemoryBytes+1 {
		t.Fatalf("r1 len=%d err=%v", len(got1), err)
	}
	got2, err := io.ReadAll(r2)
	if err != nil || !bytes.Equal(got1, got2) {
		t.Fatalf("concurrent section reader mismatch: len=%d err=%v", len(got2), err)
	}
}

func TestReadFromLimitAndWarmZeroAlloc(t *testing.T) {
	exact := strings.Repeat("a", MaxInMemoryBytes)
	spillInput := strings.Repeat("b", MaxInMemoryBytes+4096)

	var memBuf Buffer
	if err := memBuf.ReadFromLimit(strings.NewReader(exact), -1, MaxInMemoryBytes*2); err != nil {
		t.Fatal(err)
	}
	if memBuf.Spilled() || memBuf.Size() != MaxInMemoryBytes {
		t.Fatalf("exact 256 KiB should stay in memory: spilled=%v size=%d", memBuf.Spilled(), memBuf.Size())
	}
	_ = memBuf.Close()

	var overBuf Buffer
	err := overBuf.ReadFromLimit(strings.NewReader(spillInput), -1, MaxInMemoryBytes+1024)
	if !errors.Is(err, ErrMaxBytesExceeded) {
		t.Fatalf("expected ErrMaxBytesExceeded, got %v", err)
	}

	warm := make([]byte, 0, maxPooledCap)
	var reader strings.Reader
	allocs := testing.AllocsPerRun(50, func() {
		reader.Reset(spillInput)
		if readErr := readHead(&reader, -1, &warm); readErr != nil {
			t.Fatal(readErr)
		}
		if cap(warm) != maxPooledCap {
			t.Fatalf("cap=%d, want %d", cap(warm), maxPooledCap)
		}
	})
	if allocs != 0 {
		t.Fatalf("expected 0 allocs/op on warm 256 KiB+1 head read, got %v", allocs)
	}
	releaseSlice(&warm)
	if len(warm) != 0 || cap(warm) != maxPooledCap {
		t.Fatalf("after releaseSlice: len=%d cap=%d", len(warm), cap(warm))
	}
}

func TestReadFromLimitAfterWrite(t *testing.T) {
	t.Parallel()
	var sb Buffer
	defer func() { _ = sb.Close() }()

	if _, err := sb.Write([]byte("prefix-")); err != nil {
		t.Fatal(err)
	}
	if err := sb.ReadFromLimit(strings.NewReader("body"), -1, 64); err != nil {
		t.Fatalf("ReadFromLimit after in-memory Write failed: %v", err)
	}
	if sb.Spilled() || string(sb.Bytes()) != "prefix-body" {
		t.Fatalf("got spilled=%v bytes=%q, want in-memory \"prefix-body\"", sb.Spilled(), sb.Bytes())
	}
	if err := sb.ReadFromLimit(strings.NewReader(strings.Repeat("x", 64)), -1, 32); !errors.Is(err, ErrMaxBytesExceeded) {
		t.Fatalf("expected ErrMaxBytesExceeded, got %v", err)
	}
}

type zeroProgressReader struct{}

func (zeroProgressReader) Read([]byte) (int, error) { return 0, nil }

func TestSpillbufNilGuardsMaxInt64AndNoProgress(t *testing.T) {
	t.Parallel()

	// Nil *Buffer methods must not panic.
	var nilBuf *Buffer
	if _, err := nilBuf.Write([]byte("x")); !errors.Is(err, errNilBuffer) {
		t.Fatalf("nil Write = %v, want errNilBuffer", err)
	}
	if err := nilBuf.ReadFromLimit(strings.NewReader("x"), -1, 10); !errors.Is(err, errNilBuffer) {
		t.Fatalf("nil ReadFromLimit = %v, want errNilBuffer", err)
	}
	if nilBuf.Size() != 0 || nilBuf.Spilled() || nilBuf.TempName() != "" || nilBuf.Cap() != 0 || nilBuf.Bytes() != nil {
		t.Fatal("nil accessors returned non-zero values")
	}
	if r, err := nilBuf.Reader(); err != nil || r == nil {
		t.Fatalf("nil Reader = (%v, %v)", r, err)
	}
	if rc, err := nilBuf.OpenReader(); err != nil || rc == nil {
		t.Fatalf("nil OpenReader = (%v, %v)", rc, err)
	}
	if err := nilBuf.Close(); err != nil {
		t.Fatalf("nil Close = %v", err)
	}

	// Nil io.Reader is treated as empty without panicking.
	var empty Buffer
	defer func() { _ = empty.Close() }()
	if err := empty.ReadFromLimit(nil, 10, 100); err != nil || empty.Size() != 0 {
		t.Fatalf("ReadFromLimit(nil) = (%v, size=%d)", err, empty.Size())
	}

	// maxBytes == math.MaxInt64 and contentLength == math.MaxInt64 must not overflow.
	var maxBuf Buffer
	defer func() { _ = maxBuf.Close() }()
	payload := strings.Repeat("a", MaxInMemoryBytes+1024)
	if err := maxBuf.ReadFromLimit(strings.NewReader(payload), math.MaxInt64, math.MaxInt64); err != nil {
		t.Fatalf("ReadFromLimit(MaxInt64) = %v", err)
	}
	if maxBuf.Size() != int64(len(payload)) || !maxBuf.Spilled() {
		t.Fatalf("got size=%d spilled=%v, want %d true", maxBuf.Size(), maxBuf.Spilled(), len(payload))
	}

	// Broken reader returning (0, nil) forever returns io.ErrNoProgress instead of hanging.
	var stalled Buffer
	defer func() { _ = stalled.Close() }()
	if err := stalled.ReadFromLimit(zeroProgressReader{}, -1, 1024); !errors.Is(err, io.ErrNoProgress) {
		t.Fatalf("zero-progress reader err = %v, want io.ErrNoProgress", err)
	}
}
