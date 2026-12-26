//go:build windows

package svnio

import (
	"context"
	"errors"
	"testing"

	"golang.org/x/sys/windows"
)

func TestRenameContextCancelsDuringRetry(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	attempts := 0
	err := renameContext(ctx, func() error {
		attempts++
		if attempts == 2 {
			cancel()
		}
		return windows.ERROR_SHARING_VIOLATION
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("renameContext = %v, want context.Canceled", err)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}
}
