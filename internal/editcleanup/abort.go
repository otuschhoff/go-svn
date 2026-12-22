// Package editcleanup bounds protocol cleanup independently of drive cancellation.
package editcleanup

import (
	"context"
	"time"

	"github.com/otuschhoff/go-svn/delta"
)

func Abort(ctx context.Context, editor delta.Editor) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return editor.AbortEdit(cleanup) //nolint:wrapcheck // preserve the editor callback error for the drive
}
