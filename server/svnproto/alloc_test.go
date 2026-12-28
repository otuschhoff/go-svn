//go:build !race

package svnproto

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

type noopEnabledHandler struct{}

func (noopEnabledHandler) Enabled(context.Context, slog.Level) bool  { return true }
func (noopEnabledHandler) Handle(context.Context, slog.Record) error { return nil }
func (h noopEnabledHandler) WithAttrs([]slog.Attr) slog.Handler      { return h }
func (h noopEnabledHandler) WithGroup(string) slog.Handler           { return h }

// TestSvnprotoZeroAllocs guards zero-allocation fast paths in foldUsername
// (already in target case), propItems (empty map), boundedSVNError on wide
// multi-errors, sanitizeLogString, and disabled/enabled logEvent.
func TestSvnprotoZeroAllocs(t *testing.T) {
	wideChildren := make([]error, 100000)
	dummy := errors.New("dummy")
	for i := range wideChildren {
		wideChildren[i] = dummy
	}
	wideErr := &wideMultiError{children: wideChildren}

	disabledConn := &connection{logger: slog.New(slog.DiscardHandler), host: "127.0.0.1", user: "alice", logRepo: "repo", ctx: t.Context()}
	enabledConn := &connection{logger: slog.New(noopEnabledHandler{}), host: "127.0.0.1", user: "alice", logRepo: "repo", ctx: t.Context()}
	stdRevProps := svn.Props{
		"svn:author": []byte("alice"),
		"svn:date":   []byte("2026-01-01T00:00:00.000000Z"),
		"svn:log":    []byte("commit message"),
	}

	for _, tc := range []struct {
		name string
		fn   func()
	}{
		{"foldUsername_lower_noop", func() { _ = foldUsername("alice", caseLower) }},
		{"foldUsername_upper_noop", func() { _ = foldUsername("ALICE", caseUpper) }},
		{"propItems_empty", func() { _ = propItems(nil) }},
		{"extraLogPropItems_standard_only", func() { _ = extraLogPropItems(stdRevProps) }},
		{"readName_canonical", func() { _, _ = readName("trunk/pkg/service/handler.go") }},
		{"logActionWord_modified", func() { _ = logActionWord(svn.LogModified) }},
		{"boundedSVNError_wide_multi", func() { _, _ = boundedSVNError(wideErr) }},
		{"sanitizeLogString_clean", func() { _ = sanitizeLogString("alice-dev_01") }},
		{"logEvent_disabled_handler", func() { disabledConn.logEvent(disabledConn.ctx, slog.LevelInfo, "get-latest-rev", 0) }},
		{"logEvent_enabled_handler", func() { enabledConn.logEvent(enabledConn.ctx, slog.LevelInfo, "get-latest-rev", 0) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if allocs := testing.AllocsPerRun(100, tc.fn); allocs != 0 {
				t.Fatalf("%s allocated %.0f times/op, want 0", tc.name, allocs)
			}
		})
	}
}
