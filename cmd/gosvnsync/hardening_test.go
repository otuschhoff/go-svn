package main

import (
	"context"
	"testing"
)

func TestRunNilContextAndNilWriter(t *testing.T) {
	t.Parallel()
	var nilCtx context.Context
	if err := run(nilCtx, []string{"--version"}, nil); err != nil {
		t.Fatalf("run(--version, nil ctx/out) = %v, want nil", err)
	}
	if err := run(nilCtx, []string{"--help"}, nil); err != nil {
		t.Fatalf("run(--help, nil ctx/out) = %v, want nil", err)
	}
}
