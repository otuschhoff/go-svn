package dav

import (
	"bufio"
	"errors"
	"io"
	"net/http/httptest"
	"testing"

	"github.com/otuschhoff/go-svn/delta"
)

type failedReportWriter struct{}

func (failedReportWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestApplyTextDeltaReturnsWriteError(t *testing.T) {
	// Force the opening tag through the buffer before returning a window handler.
	update := &updateEditor{
		q:    &request{r: httptest.NewRequest("REPORT", "/", nil)},
		b:    bufio.NewWriterSize(failedReportWriter{}, 1),
		bulk: true,
	}
	for name, editor := range map[string]delta.FileEditor{
		"replay": replayFile{replayEditor{b: bufio.NewWriterSize(failedReportWriter{}, 1)}},
		"update": file{&item{updateEditor: update}},
	} {
		handler, err := editor.ApplyTextDelta(t.Context(), nil)
		if handler != nil || !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("%s: got handler %T, error %v; want nil, closed pipe", name, handler, err)
		}
	}
}
