// Package mergevalidate validates svn:mergeinfo property syntax for server
// commit handlers (mod_dav_svn PROPPATCH and svnserve commit editors).
package mergevalidate

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/otuschhoff/go-svn/svn"
)

const (
	// Apache libsvn_subr/mergeinfo.c:parse_revlist skips leading ASCII isspace
	// bytes other than '\n' (' ', '\t', '\v', '\f', '\r'), allowing leading CR
	// to reach ValidateWriteProp's E125005/E125017 non-LF check.
	leadingSpace = " \t\v\f\r"
	revnumBase   = 10
	maxRevDigits = 10      // svn_revnum_parse in libsvn_subr/types.c
	maxRanges    = 1 << 17 // 131,072 distinct disjoint ranges (2x staging watermark <= ~3 MiB scratch cap)
)

type mergeRange struct {
	start       int32
	end         int32
	inheritable bool
}

// Validate checks svn:mergeinfo syntax per Apache Subversion 1.15.0
// libsvn_subr/mergeinfo.c (svn_mergeinfo_parse) and mergeinfo.Parse path
// canonicalization (rejecting embedded NUL and "."/".." segments) without
// mutating the property bytes. Each line is validated independently in
// O(K log K) using a single reused scratch slice with context cancellation
// checks and bounded scratch memory.
func Validate(ctx context.Context, value string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if value == "" {
		return nil
	}
	var ranges []mergeRange
	for rest := value; ; {
		if err := ctx.Err(); err != nil {
			return err
		}
		line, after, hadLF := strings.Cut(rest, "\n")
		if err := validateLine(ctx, line, hadLF, &ranges); err != nil {
			return err
		}
		if !hadLF || after == "" {
			return nil
		}
		rest = after
	}
}

func validateLine(ctx context.Context, line string, hadLF bool, ranges *[]mergeRange) error {
	// libsvn_subr/mergeinfo.c:579-621 permits a trailing comma immediately before
	// LF (e.g. "/trunk:1,\n"), while rejecting trailing commas at EOF or before CR.
	// CR is intentionally not stripped here: Apache's parse_revlist rejects '\r'
	// in rangelists with E200020 before validate_prop's E125017 LF check runs.
	if hadLF && strings.HasSuffix(line, ",") {
		line = line[:len(line)-1]
	}
	sep := strings.LastIndexByte(line, ':')
	if sep < 0 {
		return svn.NewError(svn.ErrMergeinfoParseError, "Pathname not terminated by ':'")
	}
	rawPath, rawRanges := line[:sep], line[sep+1:]
	if strings.IndexByte(rawPath, 0) >= 0 || hasDotSegment(rawPath) {
		return svn.NewError(svn.ErrMergeinfoParseError, "invalid mergeinfo path")
	}
	compacted, err := appendRangelist(ctx, (*ranges)[:0], rawRanges, maxRanges)
	if err != nil {
		return err
	}
	*ranges = compacted
	return nil
}

func hasDotSegment(rawPath string) bool {
	for seg := range strings.SplitSeq(rawPath, "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

func appendRangelist(ctx context.Context, dst []mergeRange, value string, limit int) ([]mergeRange, error) {
	value = strings.TrimLeft(value, leadingSpace)
	if value == "" {
		return nil, svn.NewError(svn.ErrMergeinfoParseError, "empty rangelist")
	}
	for field := range strings.SplitSeq(value, ",") {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		next, err := parseRange(field)
		if err != nil {
			return nil, err
		}
		dst, err = pushRange(ctx, dst, next, limit)
		if err != nil {
			return nil, err
		}
	}
	dst, err := compactRanges(ctx, dst)
	if err != nil {
		return nil, err
	}
	if len(dst) > limit {
		return nil, svn.NewError(svn.ErrMergeinfoParseError, "mergeinfo rangelist exceeds maximum range limit")
	}
	return dst, nil
}

// pushRange coalesces repeated/adjacent same-inheritance ranges inline
// (keeping "1,1,1,..." O(1) memory) and amortizes compaction using a 2*limit
// staging watermark: each compaction shrinks dst to <= limit (or rejects
// overflow), guaranteeing at least limit new inputs between compactions and
// strict O(N log M) worst-case time even on near-budget alternating duplicates.
func pushRange(ctx context.Context, dst []mergeRange, next mergeRange, limit int) ([]mergeRange, error) {
	if len(dst) > 0 {
		last := &dst[len(dst)-1]
		if next.start < last.end && last.start < next.end && next.inheritable != last.inheritable {
			return nil, svn.NewError(svn.ErrMergeinfoParseError, "overlapping revision ranges with different inheritance types")
		}
		if next.inheritable == last.inheritable && next.start <= last.end && last.start <= next.end {
			last.start = min(last.start, next.start)
			last.end = max(last.end, next.end)
			return dst, nil
		}
	}
	dst = append(dst, next)
	if limit <= 0 || len(dst) >= limit && len(dst)-limit >= limit {
		var err error
		dst, err = compactRanges(ctx, dst)
		if err != nil {
			return nil, err
		}
		if len(dst) > limit {
			return nil, svn.NewError(svn.ErrMergeinfoParseError, "mergeinfo rangelist exceeds maximum range limit")
		}
	}
	return dst, nil
}

func parseRange(field string) (mergeRange, error) {
	inheritable := !strings.HasSuffix(field, "*")
	trimmed := strings.TrimSuffix(field, "*")
	first, last, paired := strings.Cut(trimmed, "-")
	start, err := parseRev(first)
	if err != nil {
		return mergeRange{}, err
	}
	end := start
	if paired {
		end, err = parseRev(last)
		if err != nil {
			return mergeRange{}, err
		}
		if end <= start {
			return mergeRange{}, svn.NewError(svn.ErrMergeinfoParseError, fmt.Sprintf("Unable to parse reversed revision range '%s'", trimmed))
		}
	}
	return mergeRange{start: start - 1, end: end, inheritable: inheritable}, nil
}

// parseRev enforces Apache libsvn_subr/types.c:svn_revnum_parse limits:
// positive decimal revision numbers of at most 10 digits and <= math.MaxInt32.
func parseRev(field string) (int32, error) {
	if field == "" || len(field) > maxRevDigits || field[0] < '0' || field[0] > '9' {
		return 0, svn.NewError(svn.ErrMergeinfoParseError, fmt.Sprintf("Could not parse mergeinfo string '%s'", field))
	}
	n, err := strconv.ParseInt(field, revnumBase, 64)
	if err != nil || n <= 0 || n > math.MaxInt32 {
		return 0, svn.NewError(svn.ErrMergeinfoParseError, fmt.Sprintf("Could not parse mergeinfo string '%s'", field))
	}
	return int32(n), nil
}

// compactRanges sorts ranges in-place, rejects overlapping ranges with
// differing inheritance, and coalesces adjacent/overlapping same-inheritance
// intervals to keep per-line scratch memory bounded.
func compactRanges(ctx context.Context, ranges []mergeRange) ([]mergeRange, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(ranges) < 2 {
		return ranges, nil
	}
	slices.SortFunc(ranges, func(a, b mergeRange) int {
		return cmp.Or(cmp.Compare(a.start, b.start), cmp.Compare(a.end, b.end))
	})
	var maxInh, maxNonInh int32
	out := ranges[:0]
	for _, r := range ranges {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if r.inheritable {
			if maxNonInh > r.start {
				return nil, svn.NewError(svn.ErrMergeinfoParseError, "overlapping revision ranges with different inheritance types")
			}
			maxInh = max(maxInh, r.end)
		} else {
			if maxInh > r.start {
				return nil, svn.NewError(svn.ErrMergeinfoParseError, "overlapping revision ranges with different inheritance types")
			}
			maxNonInh = max(maxNonInh, r.end)
		}
		if n := len(out); n > 0 && out[n-1].inheritable == r.inheritable && r.start <= out[n-1].end {
			out[n-1].end = max(out[n-1].end, r.end)
			continue
		}
		out = append(out, r)
	}
	return out, nil
}
