package spillbuf

import (
	"bytes"
	"errors"
	"io"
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
	if sb.Spilled() || sb.Cap() != MaxInMemoryBytes || sb.Size() != MaxInMemoryBytes {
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
