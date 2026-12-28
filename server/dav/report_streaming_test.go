package dav

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/svn"
)

type failingBufWriter struct {
	err error
}

func (f failingBufWriter) Write([]byte) (int, error) {
	return 0, f.err
}

func TestTextDeltaCancellationAndNilWriter(t *testing.T) {
	t.Parallel()

	// Nil writer returns nil handler cleanly without panicking.
	if h := textDelta(t.Context(), nil, 1, updateTxDeltaEnd); h != nil {
		t.Fatalf("textDelta(nil) = %#v, want nil", h)
	}

	// Canceled context aborts Window before writing any bytes.
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	var buf bytes.Buffer
	bw := bufio.NewWriter(&buf)
	h := textDelta(canceled, bw, 1, updateTxDeltaEnd)
	win := &delta.Window{
		TargetLength: 4,
		Ops:          []delta.Op{{Kind: delta.OpNew, Length: 4}},
		NewData:      []byte("abcd"),
	}
	if err := h.Window(win); !errors.Is(err, context.Canceled) {
		t.Fatalf("Window(canceled) = %v, want context.Canceled", err)
	}
	if err := h.Close(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Close(canceled) = %v, want context.Canceled", err)
	}
	if err := bw.Flush(); err != nil {
		t.Fatal(err)
	}
	if buf.Len() != 0 {
		t.Fatalf("expected 0 bytes written after cancellation, got %d", buf.Len())
	}

	// Active context writes base64 svndiff and closing tag cleanly.
	bw.Reset(&buf)
	h2 := textDelta(t.Context(), bw, 1, updateTxDeltaEnd)
	if err := h2.Window(win); err != nil {
		t.Fatalf("Window: %v", err)
	}
	if err := h2.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := bw.Flush(); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(buf.String(), updateTxDeltaEnd) || buf.Len() <= len(updateTxDeltaEnd) {
		t.Fatalf("unexpected textDelta output: %q", buf.String())
	}
}

func TestReportStreamingErrorsPassThroughUnwrapped(t *testing.T) {
	t.Parallel()
	sentinel := errors.New("stream write failed")

	// Tiny 16-byte bufio.Writer flushes immediately to failingBufWriter.
	smallWriter := func() *bufio.Writer {
		return bufio.NewWriterSize(failingBufWriter{err: sentinel}, 16)
	}

	// report.go: writeLogEntry
	entry := &svn.LogEntry{
		Revision: 1,
		RevProps: svn.Props{"svn:log": []byte(strings.Repeat("x", 64))},
	}
	if err := writeLogEntry(t.Context(), smallWriter(), entry); err != sentinel { //nolint:errorlint // intentionally verifying zero-alloc Tier-1 direct pass-through
		t.Fatalf("writeLogEntry error = %v (%T), want exact sentinel", err, err)
	}

	// replay.go: replayEditor.prop
	re := replayEditor{b: smallWriter(), version: 1}
	if err := re.prop(t.Context(), "file", "k", []byte(strings.Repeat("y", 64))); err != sentinel { //nolint:errorlint // intentionally verifying zero-alloc Tier-1 direct pass-through
		t.Fatalf("replayEditor.prop error = %v (%T), want exact sentinel", err, err)
	}

	// update.go: updateEditor.writeHeader
	ue := &updateEditor{b: smallWriter(), bulk: true, inline: true}
	if err := ue.writeHeader(); err != sentinel { //nolint:errorlint // intentionally verifying zero-alloc Tier-1 direct pass-through
		t.Fatalf("updateEditor.writeHeader error = %v (%T), want exact sentinel", err, err)
	}
}
