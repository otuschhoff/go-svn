package dav

import (
	"bufio"
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/internal/spillbuf"
	"github.com/otuschhoff/go-svn/radav/davxml"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
)

func TestXMLBufPoolDropsOversizedAndTypedNil(t *testing.T) {
	// Typed-nil in pool must not panic and cold/fallback buffers start pre-sized.
	responseBuffers.Put((*bytes.Buffer)(nil))
	b := acquireBuffer()
	if b.Cap() < initialResponseBufferBytes {
		t.Fatalf("expected pre-sized cap >= %d, got %d", initialResponseBufferBytes, b.Cap())
	}
	b.Grow(maxPooledBufferBytes + 1024)
	releaseBuffer(b)
	// Zero-cap buffer is also ignored cleanly.
	releaseBuffer(&bytes.Buffer{})
	next := acquireBuffer()
	if next.Len() != 0 {
		t.Fatalf("expected empty buffer, got len=%d", next.Len())
	}
	releaseBuffer(next)
}

func TestReportWriterPoolSafePropTagEscapeAndPutPool(t *testing.T) {
	// Nil writer must not panic on Flush, and oversized bufio.Writers are dropped.
	nilWriter := acquireReportWriter(nil)
	_, _ = nilWriter.WriteString("discarded")
	if err := nilWriter.Flush(); err != nil {
		t.Fatal(err)
	}
	releaseReportWriter(nilWriter)
	releaseReportWriter(bufio.NewWriterSize(io.Discard, reportWriterBufBytes*2))

	var first, second bytes.Buffer
	bw := acquireReportWriter(&first)
	_, _ = bw.WriteString("hello")
	_ = bw.Flush()
	releaseReportWriter(bw)

	bw2 := acquireReportWriter(&second)
	_, _ = bw2.WriteString("world")
	_ = bw2.Flush()
	releaseReportWriter(bw2)

	if first.String() != "hello" || second.String() != "world" {
		t.Fatalf("pooled report writers leaked across targets: %q / %q", first.String(), second.String())
	}

	for _, valid := range []string{"eol-style", "custom:prop:sub", "_under-score.1", "über"} {
		if !davxml.ValidPropertyTag(valid) {
			t.Fatalf("expected ValidPropertyTag(%q) = true", valid)
		}
	}
	for _, invalid := range []string{"", "1leading-digit", "-leading-dash", "bad<tag>", "bad space", "a/b"} {
		if davxml.ValidPropertyTag(invalid) {
			t.Fatalf("expected ValidPropertyTag(%q) = false", invalid)
		}
	}
	if allocs := testing.AllocsPerRun(50, func() {
		if !davxml.ValidPropertyTag("svn:mergeinfo") {
			t.Fatal("unexpected false")
		}
		if got := escape("trunk/pkg/main.go"); got != "trunk/pkg/main.go" {
			t.Fatal(got)
		}
	}); allocs != 0 {
		t.Fatalf("expected 0 allocs/op for ASCII ValidPropertyTag + escape, got %v", allocs)
	}

	for _, sample := range []string{"plain/path", "a&b<c>d'e\"f", "line1\nline2\t\r", "ctrl\x01char", "über & <tag>"} {
		var std bytes.Buffer
		_ = xml.EscapeText(&std, []byte(sample))
		if got := escape(sample); got != std.String() {
			t.Fatalf("escape(%q) = %q, want %q", sample, got, std.String())
		}
	}

	if got := svn.Tristate(99).String(); got != "unknown" {
		t.Fatalf("out-of-range Tristate.String() = %q, want unknown", got)
	}

	// Exact 256 KiB PUT stays in pooled memory; >256 KiB spills and frees the in-memory slice immediately.
	chunk := []byte(strings.Repeat("x", 32<<10))
	sb := spillbuf.Buffer{Pattern: "dav-put-*"}
	for range spillbuf.MaxInMemoryBytes / len(chunk) {
		if _, err := sb.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	if sb.Spilled() || sb.Cap() != spillbuf.MaxInMemoryBytes {
		t.Fatalf("256 KiB spillbuf state: spilled=%v cap=%d", sb.Spilled(), sb.Cap())
	}
	if _, err := sb.Write([]byte("!")); err != nil {
		t.Fatal(err)
	}
	if !sb.Spilled() || sb.Cap() != 0 {
		t.Fatalf("expected spillbuf to spill to disk and release slice immediately, got spilled=%v cap=%d", sb.Spilled(), sb.Cap())
	}
	r, err := sb.Reader()
	if err != nil {
		t.Fatal(err)
	}
	spilledData, err := io.ReadAll(r)
	if err != nil || len(spilledData) != spillbuf.MaxInMemoryBytes+1 {
		t.Fatalf("spilled len=%d err=%v", len(spilledData), err)
	}
	_ = sb.Close()
}

func TestSweepStaleActivities(t *testing.T) {
	dir := t.TempDir()
	stalePath := filepath.Join(dir, "stale-act")
	freshPath := filepath.Join(dir, "fresh-act")
	for _, p := range []string{stalePath, freshPath} {
		if err := os.WriteFile(p, []byte("\nid\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(stalePath, past, past); err != nil {
		t.Fatal(err)
	}
	sweepStaleActivities(t.Context(), nil, dir, time.Now().Add(-staleActivityTTL))
	if _, err := os.Stat(stalePath); !os.IsNotExist(err) {
		t.Fatalf("expected stale activity to be removed, got %v", err)
	}
	if _, err := os.Stat(freshPath); err != nil {
		t.Fatalf("expected fresh activity to remain, got %v", err)
	}
}

func TestSweepAbortsOnlyStaleTransactions(t *testing.T) {
	ctx := t.Context()
	repo, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if closeErr := repo.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	}()
	q := request{ctx: ctx, repository: repo}
	start := func(id string) string {
		t.Helper()
		txn, beginErr := repo.BeginTxnForCommit(ctx, repos.CommitOptions{})
		if beginErr != nil {
			t.Fatal(beginErr)
		}
		if storeErr := q.storeActivity(id, txn.Name()); storeErr != nil {
			t.Fatal(storeErr)
		}
		return txn.Name()
	}
	stale, fresh := start("stale"), start("fresh")
	path := q.activity("stale")
	past := time.Now().Add(-2 * staleActivityTTL)
	if timeErr := os.Chtimes(path, past, past); timeErr != nil {
		t.Fatal(timeErr)
	}
	maybeSweepActivities(ctx, repo, filepath.Dir(path), time.Now().Add(activitySweepInterval))
	if _, openErr := repo.OpenTxn(ctx, stale); !errors.Is(openErr, svn.ErrFSNoSuchTransaction) {
		t.Fatalf("stale transaction: got %v, want no such transaction", openErr)
	}
	live, openErr := repo.OpenTxn(ctx, fresh)
	if openErr != nil {
		t.Fatalf("fresh transaction: %v", openErr)
	}
	if abortErr := live.Abort(ctx); abortErr != nil {
		t.Fatal(abortErr)
	}
}

func BenchmarkXMLBufPool(b *testing.B) {
	const sample = `<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:"><D:response><D:href>/repo/trunk</D:href></D:response></D:multistatus>`
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			buf := acquireBuffer()
			buf.WriteString(sample)
			if buf.Len() != len(sample) {
				b.Fatalf("unexpected len %d", buf.Len())
			}
			releaseBuffer(buf)
		}
	})
}
