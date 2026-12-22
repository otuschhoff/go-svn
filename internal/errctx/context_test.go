package errctx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

func TestWrap(t *testing.T) {
	for _, sentinel := range []error{nil, io.EOF, context.Canceled, context.DeadlineExceeded, svn.ErrIncorrectParams, svn.NewError(svn.ErrFSNotFound, "absent")} {
		if got := Wrap("read", sentinel); got != sentinel { //nolint:errorlint // Readers and context consumers can require the exact value.
			t.Fatalf("changed sentinel %v", sentinel)
		}
	}
	cause := fmt.Errorf("truncated: %w", io.EOF)
	err := Wrap("checkout", Wrap("read", cause))
	if !errors.Is(err, cause) || err.Error() != cause.Error() || fmt.Sprintf("%q", err) != fmt.Sprintf("%q", cause) {
		t.Fatalf("lost failure or changed user-visible message: %v", err)
	}
	if got := fmt.Sprintf("%+v", err); got != "checkout: read: truncated: EOF" {
		t.Fatalf("diagnostic: %s", got)
	}
}
