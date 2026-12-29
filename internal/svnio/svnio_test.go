package svnio

import (
	"bytes"
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestReadFileAndRename(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	dst := filepath.Join(dir, "dst")
	want := []byte("hello svnio")
	if err := os.WriteFile(src, want, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadFile(src)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("ReadFile = (%q, %v), want %q", got, err, want)
	}
	// Exact limit succeeds.
	got, err = ReadFileLimit(src, int64(len(want)))
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("ReadFileLimit(exact) = (%q, %v)", got, err)
	}
	gotWithInfo, info, err := ReadFileLimitWithInfo(src, int64(len(want)))
	if err != nil || info == nil || info.Size() != int64(len(want)) || !bytes.Equal(gotWithInfo, want) {
		t.Fatalf("ReadFileLimitWithInfo(exact) = (%q, %v, %v), want %q", gotWithInfo, info, err, want)
	}
	// Limit smaller than file fails with ErrFileTooLarge.
	if _, err = ReadFileLimit(src, int64(len(want)-1)); !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("ReadFileLimit(small) = %v, want ErrFileTooLarge", err)
	}
	// math.MaxInt64 must not overflow maxBytes+1.
	got, err = ReadFileLimit(src, math.MaxInt64)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("ReadFileLimit(MaxInt64) = (%q, %v), want %q", got, err, want)
	}
	if err = Rename(src, dst); err != nil {
		t.Fatalf("Rename = %v", err)
	}
	got, err = ReadFile(dst)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("ReadFile(dst) = (%q, %v)", got, err)
	}
}

func TestRenameContext(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	dst := filepath.Join(dir, "dst")
	if err := os.WriteFile(src, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := RenameContext(canceled, src, dst); !errors.Is(err, context.Canceled) {
		t.Fatalf("RenameContext(canceled) = %v, want context.Canceled", err)
	}
	if _, err := os.Stat(src); err != nil {
		t.Fatalf("src missing after canceled RenameContext: %v", err)
	}
	if err := RenameContext(t.Context(), src, dst); err != nil {
		t.Fatalf("RenameContext(valid) = %v", err)
	}
	var nilCtx context.Context
	src2 := filepath.Join(dir, "src2")
	if err := os.WriteFile(src2, []byte("data2"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RenameContext(nilCtx, src2, dst); err != nil {
		t.Fatalf("RenameContext(nil) = %v", err)
	}
}

func TestWrapErrno(t *testing.T) {
	t.Parallel()
	if got := WrapErrno(nil, "msg"); got != nil {
		t.Fatalf("WrapErrno(nil) = %v, want nil", got)
	}
	if got := WrapErrno(errors.New("plain"), "msg"); got != nil {
		t.Fatalf("WrapErrno(plain) = %v, want nil", got)
	}
	wrapped := WrapErrno(&os.PathError{Op: "open", Path: "missing", Err: syscall.ENOENT}, "Can't open file 'missing'")
	if wrapped == nil || !errors.Is(wrapped, syscall.ENOENT) || !strings.HasPrefix(wrapped.Error(), "Can't open file 'missing': ") {
		t.Fatalf("WrapErrno(ENOENT) = %v", wrapped)
	}
}
