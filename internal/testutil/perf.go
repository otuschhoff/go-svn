package testutil

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// PerfSummaryFileEnv names an optional file path (for example GitHub Actions'
// $GITHUB_STEP_SUMMARY) to which ParityPerfTracker.AttachCleanup appends a
// Markdown runtime/latency comparison table at test completion.
const (
	PerfSummaryFileEnv        = "GOSVN_PERF_SUMMARY_FILE"
	defaultOracleName         = "apache-httpd"
	defaultTargetName         = "gosvn-httpd"
	maxPerfSamplesPerCategory = 16384
	perfReservoirSeedLo       = 0x9e3779b97f4a7c15
	perfReservoirSeedHi       = 0xbf58476d1ce4e5b9
	bytesPerMiB               = 1 << 20
	p50Numerator              = 50
	p95Numerator              = 95
	percentileDenominator     = 100
)

// PerfSideStats summarizes latency and throughput measurements for one side
// (oracle or target) of a conformance category.
//
// Count, Total, Mean, Min, Max, Bytes, OpsPerSec, and MiBPerSec are exact
// across every recorded observation. P50 and P95 are exact up to
// maxPerfSamplesPerCategory (16,384) observations and approximated via uniform
// Algorithm R reservoir sampling across the full observation stream beyond
// that bound so later latencies remain represented in bounded memory.
type PerfSideStats struct {
	Count     int
	Total     time.Duration
	Mean      time.Duration
	Min       time.Duration
	P50       time.Duration
	P95       time.Duration
	Max       time.Duration
	Bytes     int64
	OpsPerSec float64
	MiBPerSec float64
}

// PerfCategorySummary pairs oracle and target performance statistics for one
// logical operation category. Speedup is Oracle.Total / Target.Total when both
// sides recorded positive wall-clock time (>1.0x means target was faster).
type PerfCategorySummary struct {
	Category string
	Oracle   PerfSideStats
	Target   PerfSideStats
	Speedup  float64
}

type perfBucket struct {
	count   int
	totalNs int64
	minNs   int64
	maxNs   int64
	bytes   int64
	samples []int64
	rng     *rand.Rand
}

func (b *perfBucket) record(d time.Duration, payloadBytes int64) {
	ns := max(int64(0), d.Nanoseconds())
	sz := max(int64(0), payloadBytes)
	b.count++
	if b.count == 1 || ns < b.minNs {
		b.minNs = ns
	}
	if b.count == 1 || ns > b.maxNs {
		b.maxNs = ns
	}
	if ns <= maxInt64Value-b.totalNs {
		b.totalNs += ns
	} else {
		b.totalNs = maxInt64Value
	}
	if sz <= maxInt64Value-b.bytes {
		b.bytes += sz
	} else {
		b.bytes = maxInt64Value
	}
	if len(b.samples) < maxPerfSamplesPerCategory {
		b.samples = append(b.samples, ns)
		return
	}
	// Algorithm R uniform reservoir sampling: every observation in [0, count)
	// has equal probability maxPerfSamplesPerCategory/count of appearing in
	// b.samples, keeping P50/P95 representative across arbitrarily long runs.
	if b.rng == nil {
		b.rng = rand.New(rand.NewPCG(perfReservoirSeedLo, perfReservoirSeedHi)) //nolint:gosec // non-cryptographic deterministic reservoir sampling for test telemetry
	}
	if slot := b.rng.IntN(b.count); slot < maxPerfSamplesPerCategory {
		b.samples[slot] = ns
	}
}

const maxInt64Value = int64(^uint64(0) >> 1)

func (b *perfBucket) summarize() PerfSideStats {
	if b == nil || b.count == 0 {
		return PerfSideStats{}
	}
	total := time.Duration(b.totalNs)
	mean := time.Duration(b.totalNs / int64(b.count))
	sorted := slices.Clone(b.samples)
	slices.Sort(sorted)

	minDur := time.Duration(b.minNs)
	maxDur := time.Duration(b.maxNs)
	var p50Dur, p95Dur time.Duration
	if len(sorted) > 0 {
		p50Dur = time.Duration(percentileNearestRank(sorted, p50Numerator))
		p95Dur = time.Duration(percentileNearestRank(sorted, p95Numerator))
	}

	var opsPerSec, mibPerSec float64
	if secs := total.Seconds(); secs > 0 {
		opsPerSec = float64(b.count) / secs
		if b.bytes > 0 {
			mibPerSec = (float64(b.bytes) / bytesPerMiB) / secs
		}
	}
	return PerfSideStats{
		Count:     b.count,
		Total:     total,
		Mean:      mean,
		Min:       minDur,
		P50:       p50Dur,
		P95:       p95Dur,
		Max:       maxDur,
		Bytes:     b.bytes,
		OpsPerSec: opsPerSec,
		MiBPerSec: mibPerSec,
	}
}

func percentileNearestRank(sorted []int64, pct int) int64 {
	if len(sorted) == 0 {
		return 0
	}
	// Nearest-rank index: ceil(pct/100 * N) - 1 using overflow-safe integer math.
	rank := (pct*len(sorted) + percentileDenominator - 1) / percentileDenominator
	idx := min(max(rank-1, 0), len(sorted)-1)
	return sorted[idx]
}

type perfCategoryPair struct {
	oracle perfBucket
	target perfBucket
}

// ParityPerfTracker collects non-flaky, concurrency-safe wall-clock latency and
// throughput telemetry during conformance runs without imposing fragile timing
// assertions on shared CI runners.
type ParityPerfTracker struct {
	suite      string
	oracleName string
	targetName string
	startedAt  time.Time

	mu         sync.Mutex
	categories map[string]*perfCategoryPair
}

// NewParityPerfTracker creates a new performance tracker for suite. Empty
// oracleName or targetName default to "apache-httpd" and "gosvn-httpd".
func NewParityPerfTracker(suite, oracleName, targetName string) *ParityPerfTracker {
	if suite == "" {
		suite = "conformance"
	}
	if oracleName == "" {
		oracleName = defaultOracleName
	}
	if targetName == "" {
		targetName = defaultTargetName
	}
	return &ParityPerfTracker{
		suite:      suite,
		oracleName: oracleName,
		targetName: targetName,
		startedAt:  time.Now(),
		categories: make(map[string]*perfCategoryPair),
	}
}

func (p *ParityPerfTracker) bucket(category string) *perfCategoryPair {
	if category == "" {
		category = "uncategorized"
	}
	if p.categories == nil {
		p.categories = make(map[string]*perfCategoryPair)
	}
	pair := p.categories[category]
	if pair == nil {
		pair = &perfCategoryPair{}
		p.categories[category] = pair
	}
	return pair
}

// RecordOracle records one oracle sample under category.
func (p *ParityPerfTracker) RecordOracle(category string, d time.Duration, payloadBytes int64) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.bucket(category).oracle.record(d, payloadBytes)
	p.mu.Unlock()
}

// RecordTarget records one target sample under category.
func (p *ParityPerfTracker) RecordTarget(category string, d time.Duration, payloadBytes int64) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.bucket(category).target.record(d, payloadBytes)
	p.mu.Unlock()
}

// RecordPair records paired oracle and target samples under category.
func (p *ParityPerfTracker) RecordPair(category string, oracleDur, targetDur time.Duration, payloadBytes int64) {
	if p == nil {
		return
	}
	p.mu.Lock()
	pair := p.bucket(category)
	pair.oracle.record(oracleDur, payloadBytes)
	pair.target.record(targetDur, payloadBytes)
	p.mu.Unlock()
}

// Snapshot returns deterministic per-category summaries sorted by category name.
func (p *ParityPerfTracker) Snapshot() []PerfCategorySummary {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.categories) == 0 {
		return nil
	}
	keys := slices.Sorted(maps.Keys(p.categories))
	out := make([]PerfCategorySummary, 0, len(keys))
	for _, k := range keys {
		pair := p.categories[k]
		oStats := pair.oracle.summarize()
		tStats := pair.target.summarize()
		var speedup float64
		if oStats.Count > 0 && tStats.Count > 0 && oStats.Total > 0 && tStats.Total > 0 {
			speedup = float64(oStats.Total) / float64(tStats.Total)
		}
		out = append(out, PerfCategorySummary{
			Category: k,
			Oracle:   oStats,
			Target:   tStats,
			Speedup:  speedup,
		})
	}
	return out
}

// FormatTable renders a human-readable plain-text latency and throughput summary
// suitable for go test -v logs.
func (p *ParityPerfTracker) FormatTable() string {
	rows := p.Snapshot()
	if len(rows) == 0 {
		return ""
	}
	elapsed := time.Since(p.startedAt).Round(time.Millisecond)
	var b strings.Builder
	fmt.Fprintf(&b, "conformance perf [%s] (wall=%s, oracle=%s, target=%s):\n",
		p.suite, elapsed, p.oracleName, p.targetName)
	fmt.Fprintf(&b, "  %-28s %6s %10s %10s %10s %10s %10s %9s\n",
		"CATEGORY", "N", "ORA_P50", "TGT_P50", "ORA_P95", "TGT_P95", "TGT_OPS/S", "SPEEDUP")
	for _, r := range rows {
		n := max(r.Oracle.Count, r.Target.Count)
		fmt.Fprintf(&b, "  %-28s %6d %10s %10s %10s %10s %10s %9s\n",
			r.Category,
			n,
			formatCompactDuration(r.Oracle.P50, r.Oracle.Count),
			formatCompactDuration(r.Target.P50, r.Target.Count),
			formatCompactDuration(r.Oracle.P95, r.Oracle.Count),
			formatCompactDuration(r.Target.P95, r.Target.Count),
			formatOpsPerSec(r.Target.OpsPerSec, r.Target.Count),
			formatSpeedup(r.Speedup),
		)
	}
	return b.String()
}

// FormatMarkdown renders a GitHub-flavored Markdown summary table suitable for
// $GITHUB_STEP_SUMMARY.
//
// Sides with zero recorded samples render "-" rather than "0ns", and overall
// Speedup is computed strictly across paired categories (where both sides
// recorded samples) so single-side setup or lifecycle categories never skew
// the aggregate speedup ratio.
func (p *ParityPerfTracker) FormatMarkdown() string {
	rows := p.Snapshot()
	if len(rows) == 0 {
		return ""
	}
	elapsed := time.Since(p.startedAt).Round(time.Millisecond)
	var b strings.Builder
	suiteLabel := sanitizeMarkdownHeadingCode(p.suite)
	oracleLabel := sanitizeMarkdownCodeCell(p.oracleName)
	targetLabel := sanitizeMarkdownCodeCell(p.targetName)
	fmt.Fprintf(&b, "#### Conformance Runtime & Latency — `%s` (wall `%s`)\n\n", suiteLabel, elapsed)
	fmt.Fprintf(&b, "| Category | Samples | `%s` p50 / p95 | `%s` p50 / p95 | `%s` Total | `%s` Total | `%s` ops/s | Speedup |\n",
		oracleLabel, targetLabel, oracleLabel, targetLabel, targetLabel)
	b.WriteString("| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |\n")
	var totalOracle, totalTarget, pairedOracle, pairedTarget time.Duration
	var totalSamples, oracleSamples, targetSamples int
	for _, r := range rows {
		n := max(r.Oracle.Count, r.Target.Count)
		totalSamples += n
		oracleSamples += r.Oracle.Count
		targetSamples += r.Target.Count
		totalOracle += r.Oracle.Total
		totalTarget += r.Target.Total
		if r.Oracle.Count > 0 && r.Target.Count > 0 {
			pairedOracle += r.Oracle.Total
			pairedTarget += r.Target.Total
		}
		fmt.Fprintf(&b, "| `%s` | %d | %s / %s | %s / %s | %s | %s | %s | %s |\n",
			sanitizeMarkdownCodeCell(r.Category),
			n,
			formatCompactDuration(r.Oracle.P50, r.Oracle.Count),
			formatCompactDuration(r.Oracle.P95, r.Oracle.Count),
			formatCompactDuration(r.Target.P50, r.Target.Count),
			formatCompactDuration(r.Target.P95, r.Target.Count),
			formatCompactDuration(r.Oracle.Total, r.Oracle.Count),
			formatCompactDuration(r.Target.Total, r.Target.Count),
			formatOpsPerSec(r.Target.OpsPerSec, r.Target.Count),
			formatSpeedup(r.Speedup),
		)
	}
	var overallSpeedup float64
	if pairedOracle > 0 && pairedTarget > 0 {
		overallSpeedup = float64(pairedOracle) / float64(pairedTarget)
	}
	fmt.Fprintf(&b, "| **Total** | **%d** | — | — | %s | %s | — | %s |\n\n",
		totalSamples,
		formatBoldCell(formatCompactDuration(totalOracle, oracleSamples)),
		formatBoldCell(formatCompactDuration(totalTarget, targetSamples)),
		formatBoldCell(formatSpeedup(overallSpeedup)),
	)
	return b.String()
}

// FlushSummaryFile appends FormatMarkdown() to path when path is non-empty and
// at least one sample was recorded.
func (p *ParityPerfTracker) FlushSummaryFile(path string) error {
	if p == nil || strings.TrimSpace(path) == "" {
		return nil
	}
	md := p.FormatMarkdown()
	if md == "" {
		return nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600) //nolint:gosec // explicit operator/CI summary output path
	if err != nil {
		return fmt.Errorf("open perf summary %s: %w", path, err)
	}
	_, writeErr := f.WriteString(md)
	closeErr := f.Close()
	if writeErr != nil {
		return fmt.Errorf("write perf summary %s: %w", path, writeErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close perf summary %s: %w", path, closeErr)
	}
	return nil
}

// AttachCleanup registers a t.Cleanup callback that logs the formatted latency
// table via t.Logf and appends Markdown output to $GOSVN_PERF_SUMMARY_FILE when
// configured.
func (p *ParityPerfTracker) AttachCleanup(t testing.TB) {
	if p == nil || t == nil {
		return
	}
	t.Cleanup(func() {
		if table := p.FormatTable(); table != "" {
			t.Logf("\n%s", table)
		}
		if summaryPath := strings.TrimSpace(os.Getenv(PerfSummaryFileEnv)); summaryPath != "" {
			if err := p.FlushSummaryFile(summaryPath); err != nil {
				t.Logf("warning: flush conformance perf summary: %v", err)
			}
		}
	})
}

func formatCompactDuration(d time.Duration, count int) string {
	if count == 0 {
		return "-"
	}
	switch {
	case d < time.Microsecond:
		return fmt.Sprintf("%dns", d.Nanoseconds())
	case d < time.Millisecond:
		return fmt.Sprintf("%.1fus", float64(d.Nanoseconds())/1e3)
	case d < time.Second:
		return fmt.Sprintf("%.2fms", float64(d.Nanoseconds())/1e6)
	default:
		return fmt.Sprintf("%.2fs", d.Seconds())
	}
}

func formatSpeedup(speedup float64) string {
	if speedup <= 0 {
		return "-"
	}
	return fmt.Sprintf("%.2fx", speedup)
}

func formatOpsPerSec(opsPerSec float64, count int) string {
	if count == 0 {
		return "-"
	}
	return fmt.Sprintf("%.1f", opsPerSec)
}

func formatBoldCell(val string) string {
	if val == "-" {
		return "-"
	}
	return "**" + val + "**"
}

//nolint:gochecknoglobals // immutable replacers reused across Markdown perf summary formatting
var (
	// Heading code spans are outside Markdown tables: pipes and backslashes are
	// already literal, so only backticks and line breaks need sanitization.
	markdownHeadingCodeReplacer = strings.NewReplacer(
		"`", "'",
		"\r", " ",
		"\n", " ",
	)
	// Per GFM §4.10, table cell splitting unescapes `\|` to `|` before code-span
	// parsing while leaving all other backslashes literal, so table-cell code
	// spans escape `|` without doubling `\`.
	markdownCodeCellReplacer = strings.NewReplacer(
		"`", "'",
		"|", `\|`,
		"\r", " ",
		"\n", " ",
	)
)

func sanitizeMarkdownHeadingCode(s string) string {
	return markdownHeadingCodeReplacer.Replace(s)
}

func sanitizeMarkdownCodeCell(s string) string {
	return markdownCodeCellReplacer.Replace(s)
}
