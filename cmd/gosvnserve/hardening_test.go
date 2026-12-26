package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLogSanitizesControlAndEscapeBytesAndHandlesNil(t *testing.T) {
	t.Parallel()
	// Nil receiver / nil writer must not panic.
	var nilHandler *logHandler
	if err := nilHandler.Handle(t.Context(), slog.Record{}); err != nil {
		t.Fatalf("nilHandler.Handle = %v", err)
	}
	if err := (&logHandler{}).Handle(t.Context(), slog.Record{}); err != nil {
		t.Fatalf("empty logHandler.Handle = %v", err)
	}

	// ANSI escape (\x1b) and NUL (\x00) bytes must be neutralized in log output.
	var buf bytes.Buffer
	logger := slog.New(&logHandler{out: &buf})
	logger.Info("cmd\x1b[31mRED\x00END", "host", "10.0.0.1\x1b[2J")
	got := buf.String()
	if strings.ContainsRune(got, '\x1b') || strings.ContainsRune(got, '\x00') {
		t.Fatalf("control/escape bytes leaked into log line: %q", got)
	}

	// writePID overwrites an existing stale PID file cleanly.
	pidPath := filepath.Join(t.TempDir(), "svnserve.pid")
	if err := os.WriteFile(pidPath, []byte("99999\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writePID(pidPath); err != nil {
		t.Fatalf("writePID(overwrite): %v", err)
	}

	// run() with nil ctx/stdout/stderr must not panic.
	var nilCtx context.Context
	if code := run(nilCtx, []string{"--version"}, nil, nil, nil); code != 0 {
		t.Fatalf("run(--version, nil streams) = %d, want 0", code)
	}
}
