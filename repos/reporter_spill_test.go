package repos

import (
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

func TestReportSpill(t *testing.T) {
	for _, truncate := range []bool{false, true} {
		var b Report
		ctx := t.Context()
		t.Cleanup(func() { _ = b.AbortReport(ctx) })
		if err := b.SetPath(ctx, "", 42, svn.DepthInfinity, false, ""); err != nil || b.paths.file != nil {
			t.Fatalf("small report: %v, file %v", err, b.paths.file)
		}
		token := strings.Repeat("a:\x00", 350_000)
		if err := b.LinkPath(ctx, "child", "/other", 7, svn.DepthFiles, true, token); err != nil {
			t.Fatal(err)
		}
		if err := b.SetPath(ctx, "excluded", svn.InvalidRevnum, svn.DepthExclude, false, ""); err != nil {
			t.Fatal(err)
		}
		if err := b.DeletePath(ctx, "gone"); err != nil {
			t.Fatal(err)
		}
		f := b.paths.file
		if f == nil {
			t.Fatal("no spill file")
		}
		if truncate {
			checkTruncatedReport(t, &b)
		} else {
			checkSpilledReport(t, &b, token)
		}
		if _, err := os.Stat(f.Name()); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("spill cleanup: %v", err)
		}
	}
}

func checkTruncatedReport(t *testing.T, b *Report) {
	t.Helper()
	if err := b.paths.writer.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := b.paths.file.Truncate(0); err != nil {
		t.Fatal(err)
	}
	if err := b.FinishReport(t.Context()); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated report: %v", err)
	}
}

func checkSpilledReport(t *testing.T, b *Report, token string) {
	t.Helper()
	if err := b.paths.rewind(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []pathInfo{
		{rev: 42, depth: svn.DepthInfinity},
		{"child", "/other", 7, svn.DepthFiles, true, token},
		{name: "excluded", rev: svn.InvalidRevnum, depth: svn.DepthExclude},
		{name: "gone", rev: svn.InvalidRevnum, depth: svn.DepthInfinity},
	} {
		if got := b.paths.lookahead; got == nil || *got != want {
			t.Fatalf("wrong record for %q", want.name)
		}
		if err := b.paths.advance(); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.AbortReport(t.Context()); err != nil {
		t.Fatal(err)
	}
}
