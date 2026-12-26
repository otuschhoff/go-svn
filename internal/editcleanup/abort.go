// Package editcleanup bounds protocol cleanup independently of drive cancellation.
package editcleanup

import (
	"context"
	"time"

	"github.com/otuschhoff/go-svn/delta"
)

const abortTimeout = 5 * time.Second

func nonNilContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// Abort invokes editor.AbortEdit under a bounded, non-canceled context.
func Abort(ctx context.Context, editor delta.Editor) error {
	if editor == nil {
		return nil
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(nonNilContext(ctx)), abortTimeout)
	defer cancel()
	return editor.AbortEdit(cleanup)
}

// ReportAborter is satisfied by ra.Reporter without introducing an import cycle.
type ReportAborter interface {
	AbortReport(context.Context) error
}

// AbortReport invokes reporter.AbortReport under a bounded, non-canceled context.
func AbortReport(ctx context.Context, reporter ReportAborter) error {
	if reporter == nil {
		return nil
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(nonNilContext(ctx)), abortTimeout)
	defer cancel()
	return reporter.AbortReport(cleanup)
}
