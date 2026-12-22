package conformance

import (
	"errors"
	"io"
	"testing"
	"testing/iotest"

	"github.com/otuschhoff/go-svn/delta"
)

func TestConsumeWindows(t *testing.T) {
	windows := delta.Windows(delta.Window{}, delta.Window{})
	if err := consumeWindows(windows); err != nil {
		t.Fatal(err)
	}
	if _, err := windows.NextWindow(); !errors.Is(err, io.EOF) {
		t.Fatalf("expected exhausted delta, got %v", err)
	}
	broken := delta.NewTxDeltaStream(nil, iotest.ErrReader(io.ErrUnexpectedEOF))
	if err := consumeWindows(broken); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("expected delta read error, got %v", err)
	}
}
