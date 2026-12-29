package testutil

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestParityPerfTrackerNilAndEmptySafety(t *testing.T) {
	t.Parallel()
	var nilTracker *ParityPerfTracker
	nilTracker.RecordOracle("GET", time.Millisecond, 64)
	nilTracker.RecordTarget("GET", time.Millisecond, 64)
	nilTracker.RecordPair("GET", time.Millisecond, time.Millisecond, 64)
	nilTracker.AttachCleanup(t)
	if snap := nilTracker.Snapshot(); snap != nil {
		t.Fatalf("nil Snapshot() = %v, want nil", snap)
	}
	if got := nilTracker.FormatTable(); got != "" {
		t.Fatalf("nil FormatTable() = %q, want empty", got)
	}
	if got := nilTracker.FormatMarkdown(); got != "" {
		t.Fatalf("nil FormatMarkdown() = %q, want empty", got)
	}
	if err := nilTracker.FlushSummaryFile(filepath.Join(t.TempDir(), "out.md")); err != nil {
		t.Fatalf("nil FlushSummaryFile() = %v, want nil", err)
	}

	empty := NewParityPerfTracker("", "", "")
	if snap := empty.Snapshot(); snap != nil {
		t.Fatalf("empty Snapshot() = %v, want nil", snap)
	}
	if got := empty.FormatTable(); got != "" {
		t.Fatalf("empty FormatTable() = %q, want empty", got)
	}
	if got := empty.FormatMarkdown(); got != "" {
		t.Fatalf("empty FormatMarkdown() = %q, want empty", got)
	}
	if err := empty.FlushSummaryFile(""); err != nil {
		t.Fatalf("empty FlushSummaryFile(\"\") = %v, want nil", err)
	}
	if err := empty.FlushSummaryFile(filepath.Join(t.TempDir(), "unused.md")); err != nil {
		t.Fatalf("empty FlushSummaryFile(file) = %v, want nil", err)
	}
}

func TestParityPerfTrackerQuantilesThroughputAndClamping(t *testing.T) {
	t.Parallel()
	tr := NewParityPerfTracker("dual-httpd", "apache-2.4", "gosvn-httpd")

	// Record 20 paired samples: oracle = 2ms..40ms, target = 1ms..20ms (exact 2.00x speedup).
	for i := 1; i <= 20; i++ {
		tr.RecordPair("HTTP:PROPFIND", time.Duration(2*i)*time.Millisecond, time.Duration(i)*time.Millisecond, bytesPerMiB)
	}
	// Negative durations/bytes and empty category names are clamped/normalized safely.
	tr.RecordOracle("", -5*time.Second, -100)
	tr.RecordTarget("target-only", 500*time.Nanosecond, 0)

	snap := tr.Snapshot()
	if len(snap) != 3 {
		t.Fatalf("len(Snapshot) = %d, want 3: %+v", len(snap), snap)
	}

	// Sorted order: "HTTP:PROPFIND", "target-only", "uncategorized".
	prop := snap[0]
	if prop.Category != "HTTP:PROPFIND" {
		t.Fatalf("snap[0].Category = %q, want HTTP:PROPFIND", prop.Category)
	}
	if prop.Oracle.Count != 20 || prop.Target.Count != 20 {
		t.Fatalf("counts = (%d, %d), want (20, 20)", prop.Oracle.Count, prop.Target.Count)
	}
	if prop.Target.Min != time.Millisecond || prop.Target.P50 != 10*time.Millisecond || prop.Target.P95 != 19*time.Millisecond || prop.Target.Max != 20*time.Millisecond {
		t.Fatalf("target quantiles = %+v", prop.Target)
	}
	if prop.Oracle.P50 != 20*time.Millisecond || prop.Oracle.P95 != 38*time.Millisecond {
		t.Fatalf("oracle quantiles = %+v", prop.Oracle)
	}
	if prop.Speedup < 1.99 || prop.Speedup > 2.01 {
		t.Fatalf("Speedup = %v, want ~2.0", prop.Speedup)
	}
	if prop.Target.MiBPerSec <= 0 || prop.Target.OpsPerSec <= 0 {
		t.Fatalf("expected positive throughput, got %+v", prop.Target)
	}

	if snap[1].Category != "target-only" || snap[1].Oracle.Count != 0 || snap[1].Speedup != 0 {
		t.Fatalf("target-only summary = %+v", snap[1])
	}
	if snap[2].Category != "uncategorized" || snap[2].Oracle.Total != 0 || snap[2].Oracle.Bytes != 0 {
		t.Fatalf("clamped summary = %+v", snap[2])
	}

	table := tr.FormatTable()
	for _, want := range []string{"dual-httpd", "HTTP:PROPFIND", "2.00x", "500ns"} {
		if !strings.Contains(table, want) {
			t.Errorf("FormatTable missing %q:\n%s", want, table)
		}
	}
	md := tr.FormatMarkdown()
	for _, want := range []string{"#### Conformance Runtime & Latency", "| `HTTP:PROPFIND` | 20 |", "2.00x", "| **Total** |"} {
		if !strings.Contains(md, want) {
			t.Errorf("FormatMarkdown missing %q:\n%s", want, md)
		}
	}
}

func TestParityPerfTrackerConcurrencyCapAndSummaryFile(t *testing.T) {
	summaryPath := filepath.Join(t.TempDir(), "step-summary.md")
	t.Setenv(PerfSummaryFileEnv, summaryPath)

	tr := NewParityPerfTracker("concurrent-stress", "", "")
	const workers = 8
	const perWorker = 2500 // 20,000 > maxPerfSamplesPerCategory (16,384)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for j := range perWorker {
				tr.RecordPair("HTTP:GET", time.Duration(j+10)*time.Microsecond, time.Duration(j+5)*time.Microsecond, 512)
			}
		})
	}
	wg.Wait()

	snap := tr.Snapshot()
	if len(snap) != 1 || snap[0].Target.Count != workers*perWorker {
		t.Fatalf("Snapshot after concurrent recording = %+v, want count=%d", snap, workers*perWorker)
	}

	t.Run("subtest-cleanup-flush", func(t *testing.T) {
		tr.AttachCleanup(t)
	})

	raw, err := os.ReadFile(summaryPath) //nolint:gosec // reads test temp summary file
	if err != nil {
		t.Fatalf("read flushed summary file: %v", err)
	}
	if !strings.Contains(string(raw), "`HTTP:GET`") || !strings.Contains(string(raw), "20000") {
		t.Fatalf("unexpected summary file content:\n%s", raw)
	}

	// Flushing onto an existing directory must return a wrapped OS error rather than panicking.
	if err := tr.FlushSummaryFile(t.TempDir()); err == nil {
		t.Fatal("FlushSummaryFile(directory) = nil, want error")
	}
}

func TestParityPerfTrackerReservoirAndExactExtremaBeyondSampleCap(t *testing.T) {
	t.Parallel()
	tr := NewParityPerfTracker("reservoir-shift", "", "")

	// Fill the initial 16,384 slots with fast 1ms requests, then append 20,000
	// slow 100ms requests plus late global min (100ns) and max (1s) outliers.
	for range maxPerfSamplesPerCategory {
		tr.RecordTarget("HTTP:SHIFT", time.Millisecond, 64)
	}
	for range 20000 {
		tr.RecordTarget("HTTP:SHIFT", 100*time.Millisecond, 64)
	}
	tr.RecordTarget("HTTP:SHIFT", 100*time.Nanosecond, 64)
	tr.RecordTarget("HTTP:SHIFT", time.Second, 64)

	snap := tr.Snapshot()
	if len(snap) != 1 {
		t.Fatalf("len(Snapshot) = %d, want 1", len(snap))
	}
	got := snap[0].Target
	wantCount := maxPerfSamplesPerCategory + 20002
	if got.Count != wantCount {
		t.Fatalf("Count = %d, want %d", got.Count, wantCount)
	}
	if got.Min != 100*time.Nanosecond || got.Max != time.Second {
		t.Fatalf("exact extrema after cap = (Min=%v, Max=%v), want (100ns, 1s)", got.Min, got.Max)
	}
	// With >54% of the stream at 100ms, uniform reservoir sampling must shift
	// both P50 and P95 to 100ms instead of remaining stuck at the initial 1ms prefix.
	if got.P50 != 100*time.Millisecond || got.P95 != 100*time.Millisecond {
		t.Fatalf("reservoir quantiles = (P50=%v, P95=%v), want (100ms, 100ms)", got.P50, got.P95)
	}
}

func TestParityPerfTrackerSingleSideTotalsAndPairedSpeedupIsolation(t *testing.T) {
	t.Parallel()

	t.Run("target-only-renders-dash-for-unrecorded-oracle-total", func(t *testing.T) {
		t.Parallel()
		tr := NewParityPerfTracker("pure-go-daemon", "apache-httpd", "gosvn-httpd")
		tr.RecordTarget("TLS:h2-alpn", 25*time.Millisecond, 1024)
		tr.RecordTarget("HTTP:drain", 75*time.Millisecond, 2048)

		md := tr.FormatMarkdown()
		if strings.Contains(md, "0ns") {
			t.Fatalf("target-only FormatMarkdown leaked 0ns for unrecorded oracle:\n%s", md)
		}
		wantTotal := "| **Total** | **2** | — | — | - | **100.00ms** | — | - |"
		if !strings.Contains(md, wantTotal) {
			t.Fatalf("FormatMarkdown missing %q:\n%s", wantTotal, md)
		}
	})

	t.Run("oracle-only-renders-dash-for-unrecorded-target-total-and-ops", func(t *testing.T) {
		t.Parallel()
		tr := NewParityPerfTracker("oracle-baseline", "apache-httpd", "gosvn-httpd")
		tr.RecordOracle("HTTP:OPTIONS", 40*time.Millisecond, 512)

		md := tr.FormatMarkdown()
		if strings.Contains(md, "0ns") || strings.Contains(md, "| 0.0 |") {
			t.Fatalf("oracle-only FormatMarkdown leaked 0ns or 0.0 ops/s:\n%s", md)
		}
		wantTotal := "| **Total** | **1** | — | — | **40.00ms** | - | — | - |"
		if !strings.Contains(md, wantTotal) {
			t.Fatalf("FormatMarkdown missing %q:\n%s", wantTotal, md)
		}
		table := tr.FormatTable()
		if strings.Contains(table, "0ns") || strings.Contains(table, " 0.0 ") {
			t.Fatalf("oracle-only FormatTable leaked 0ns or 0.0 ops/s:\n%s", table)
		}
	})

	t.Run("explicit-zero-duration-sample-still-renders-0ns", func(t *testing.T) {
		t.Parallel()
		tr := NewParityPerfTracker("zero-dur", "", "")
		tr.RecordTarget("fast-op", 0, 0)

		md := tr.FormatMarkdown()
		wantTotal := "| **Total** | **1** | — | — | - | **0ns** | — | - |"
		if !strings.Contains(md, wantTotal) {
			t.Fatalf("explicit 0ns sample FormatMarkdown missing %q:\n%s", wantTotal, md)
		}
	})

	t.Run("mixed-paired-and-single-side-preserves-paired-speedup-and-escapes-pipes", func(t *testing.T) {
		t.Parallel()
		tr := NewParityPerfTracker("mixed", "", "")
		// Paired category: exact 2.00x speedup (40ms vs 20ms).
		tr.RecordPair(`DAV\|PROPFIND`+"`v2\r\nline2\rline3", 40*time.Millisecond, 20*time.Millisecond, 256)
		// Unpaired target-only lifecycle check (500ms) must be included in target
		// wall-clock total (520ms) without skewing the paired Speedup away from 2.00x.
		tr.RecordTarget("Lifecycle:graceful-drain", 500*time.Millisecond, 0)

		md := tr.FormatMarkdown()
		if !strings.Contains(md, `| `+"`"+`DAV\\|PROPFIND'v2  line2 line3`+"`"+` | 1 |`) {
			t.Fatalf("expected escaped single-line Markdown category cell:\n%s", md)
		}
		if strings.Contains(md, "\r") {
			t.Fatalf("FormatMarkdown leaked raw CR byte:\n%q", md)
		}
		wantTotal := "| **Total** | **2** | — | — | **40.00ms** | **520.00ms** | — | **2.00x** |"
		if !strings.Contains(md, wantTotal) {
			t.Fatalf("mixed FormatMarkdown missing %q:\n%s", wantTotal, md)
		}
	})

	t.Run("escapes-suite-oracle-and-target-markdown-labels", func(t *testing.T) {
		t.Parallel()
		tr := NewParityPerfTracker(`suite`+"`"+`a|b\c`+"\r\nd", `ora\|`+"`1", `tgt\`+"`|\n2")
		tr.RecordPair("op", 10*time.Millisecond, 5*time.Millisecond, 0)

		md := tr.FormatMarkdown()
		if strings.Contains(md, "\r") {
			t.Fatalf("FormatMarkdown leaked raw CR byte:\n%q", md)
		}
		// Heading code spans preserve literal pipes and backslashes without escaping.
		if !strings.Contains(md, "#### Conformance Runtime & Latency — `suite'a|b\\c  d`") {
			t.Fatalf("suite label not sanitized as heading code span:\n%s", md)
		}
		// Table-cell code spans escape pipes for GFM §4.10 while preserving literal backslashes.
		if !strings.Contains(md, "| `ora\\\\|'1` p50 / p95 | `tgt\\'\\| 2` p50 / p95 |") {
			t.Fatalf("oracle/target labels not sanitized for table cells:\n%s", md)
		}
	})
}
