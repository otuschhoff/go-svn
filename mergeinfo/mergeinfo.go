package mergeinfo

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

const (
	decimalBase            = 10
	revnumBitSize          = 64
	estimatedBytesPerRange = 8
	estimatedBytesPerLine  = 32
	nonInheritableSlot     = 0
	inheritableSlot        = 1
	maxPreallocRevs        = 1 << 20
	mergeinfoLeadingSpace  = " \t\v\f"
)

// Inheritance selects where a mergeinfo lookup may take its value from.
type Inheritance uint8

// InheritanceExplicit considers only the path itself, InheritanceInherited falls back to the
// nearest ancestor, and InheritanceNearestAncestor considers ancestors only.
const (
	InheritanceExplicit Inheritance = iota
	InheritanceInherited
	InheritanceNearestAncestor
)

// Range covers the revisions after Start up to and including End. Start is greater than End
// in a reversed range.
type Range struct {
	Start       svn.Revnum
	End         svn.Revnum
	Inheritable bool
}

// Rangelist is an ordered list of revision ranges.
type Rangelist []Range

// Mergeinfo maps repository fspaths to their merged revision ranges.
type Mergeinfo map[string]Rangelist

// Catalog maps repository subpaths to their Mergeinfo properties.
type Catalog map[string]Mergeinfo

// Parse decodes an svn:mergeinfo property value and merges repeated paths.
func Parse(value string) (Mergeinfo, error) {
	result := make(Mergeinfo)
	if value == "" {
		return result, nil
	}
	lineNumber := 0
	for rest := value; ; {
		lineNumber++
		line, after, hadLF := strings.Cut(rest, "\n")
		// Apache libsvn_subr/mergeinfo.c:579-621 permits a trailing comma
		// immediately before LF (e.g. "/trunk:1,\n") while rejecting trailing
		// commas at EOF ("/trunk:1,") or before CR ("/trunk:1,\r\n").
		if hadLF && strings.HasSuffix(line, ",") {
			line = line[:len(line)-1]
		} else {
			line = strings.TrimSuffix(line, "\r")
		}
		separator := strings.LastIndexByte(line, ':')
		if separator < 0 {
			return nil, svn.NewError(svn.ErrMergeinfoParseError, "Pathname not terminated by ':'")
		}
		path, ranges := line[:separator], line[separator+1:]
		if strings.TrimLeft(ranges, mergeinfoLeadingSpace) == "" {
			return nil, svn.NewError(svn.ErrMergeinfoParseError, fmt.Sprintf("Mergeinfo for '%s' maps to an empty revision range", path))
		}
		if !utf8.ValidString(path) || strings.IndexByte(path, 0) >= 0 || hasDotSegment(path) {
			return nil, svn.NewError(svn.ErrMergeinfoParseError, fmt.Sprintf("invalid mergeinfo line %d", lineNumber))
		}
		// Apache libsvn_subr/mergeinfo.c:parse_pathname canonicalizes source paths
		// (converting relative paths, redundant slashes, and trailing slashes to
		// canonical absolute fspaths).
		path = svnpath.FspathCanonicalize(path)
		parsed, err := ParseRangelist(ranges)
		if err != nil {
			return nil, err
		}
		result[path] = MergeRangelists(result[path], parsed)
		if !hadLF || after == "" {
			return result, nil
		}
		rest = after
	}
}

// ParseRangelist decodes a comma-separated list such as "3,5-8*". A trailing "*" marks a
// non-inheritable range.
func ParseRangelist(value string) (Rangelist, error) {
	// Apache libsvn_subr/mergeinfo.c:parse_revlist permits leading ASCII horizontal/
	// vertical whitespace (' ', '\t', '\v', '\f') before the first range but rejects
	// whitespace around commas, hyphens, '*', or after the final range.
	value = strings.TrimLeft(value, mergeinfoLeadingSpace)
	if value == "" {
		return nil, svn.NewError(svn.ErrMergeinfoParseError, "empty rangelist")
	}
	ranges := make(Rangelist, 0, strings.Count(value, ",")+1)
	for field := range strings.SplitSeq(value, ",") {
		item, err := parseRange(field)
		if err != nil {
			return nil, err
		}
		ranges = append(ranges, item)
	}
	if first, second, conflict := findInheritanceConflict(ranges); conflict {
		return nil, svn.NewError(svn.ErrMergeinfoParseError, fmt.Sprintf("Unable to parse overlapping revision ranges '%s' and '%s' with different inheritance types", Rangelist{first}, Rangelist{second}))
	}
	return Normalize(ranges), nil
}

// findInheritanceConflict checks in O(N log N) whether any two overlapping
// ranges disagree on Inheritable, preserving original input order in the pair.
func findInheritanceConflict(ranges Rangelist) (Range, Range, bool) {
	if len(ranges) < 2 {
		return Range{}, Range{}, false
	}
	order := make([]int, len(ranges))
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int {
		return cmp.Or(cmp.Compare(ranges[a].Start, ranges[b].Start), cmp.Compare(a, b))
	})
	maxByInh := [2]int{-1, -1}
	for _, idx := range order {
		cur := ranges[idx]
		slot := nonInheritableSlot
		if cur.Inheritable {
			slot = inheritableSlot
		}
		if other := maxByInh[1-slot]; other >= 0 && ranges[other].End > cur.Start {
			return ranges[min(idx, other)], ranges[max(idx, other)], true
		}
		if prev := maxByInh[slot]; prev < 0 || cur.End > ranges[prev].End {
			maxByInh[slot] = idx
		}
	}
	return Range{}, Range{}, false
}

func parseRange(field string) (Range, error) {
	inheritable := !strings.HasSuffix(field, "*")
	field = strings.TrimSuffix(field, "*")
	first, last, paired := strings.Cut(field, "-")
	start, err := parseRevision(first)
	if err != nil {
		return Range{}, err
	}
	end := start
	if paired {
		end, err = parseRevision(last)
		if err != nil {
			return Range{}, err
		}
		if end <= start {
			return Range{}, svn.NewError(svn.ErrMergeinfoParseError, fmt.Sprintf("Unable to parse reversed revision range '%s'", field))
		}
	}
	return Range{Start: start - 1, End: end, Inheritable: inheritable}, nil
}

// String encodes info as an svn:mergeinfo property value, sorted by path. Paths without
// ranges are omitted.
func String(info Mergeinfo) string {
	if len(info) == 0 {
		return ""
	}
	buf := make([]byte, 0, len(info)*estimatedBytesPerLine)
	for _, path := range slices.Sorted(maps.Keys(info)) {
		ranges := normalizedView(info[path])
		if len(ranges) == 0 {
			continue
		}
		if len(buf) > 0 {
			buf = append(buf, '\n')
		}
		buf = append(buf, path...)
		buf = append(buf, ':')
		buf = appendRangelist(buf, ranges)
	}
	return string(buf)
}

func (ranges Rangelist) String() string {
	if len(ranges) == 0 {
		return ""
	}
	buf := make([]byte, 0, len(ranges)*estimatedBytesPerRange)
	return string(appendRangelist(buf, ranges))
}

func appendRangelist(buf []byte, ranges Rangelist) []byte {
	first := true
	for _, item := range ranges {
		if item.Start == item.End {
			continue
		}
		if !first {
			buf = append(buf, ',')
		}
		first = false
		switch {
		case item.End > math.MinInt64 && item.Start == item.End-1:
			buf = strconv.AppendInt(buf, int64(item.End), decimalBase)
		case item.Start > math.MinInt64 && item.Start-1 == item.End:
			buf = append(buf, '-')
			buf = strconv.AppendInt(buf, int64(item.Start), decimalBase)
		case item.Start < item.End:
			buf = strconv.AppendInt(buf, int64(item.Start+1), decimalBase)
			buf = append(buf, '-')
			buf = strconv.AppendInt(buf, int64(item.End), decimalBase)
		default:
			buf = strconv.AppendInt(buf, int64(item.Start), decimalBase)
			buf = append(buf, '-')
			buf = strconv.AppendInt(buf, int64(item.End+1), decimalBase)
		}
		if !item.Inheritable {
			buf = append(buf, '*')
		}
	}
	return buf
}

func isNormalized(ranges Rangelist) bool {
	for i, item := range ranges {
		if item.Start < 0 || item.End <= item.Start {
			return false
		}
		if i > 0 {
			prev := ranges[i-1]
			if item.Start < prev.End || (item.Start == prev.End && item.Inheritable == prev.Inheritable) {
				return false
			}
		}
	}
	return true
}

func coalesceHomogeneous(ranges Rangelist) Rangelist {
	if len(ranges) == 0 {
		return nil
	}
	slices.SortFunc(ranges, func(a, b Range) int {
		return cmp.Or(cmp.Compare(a.Start, b.Start), cmp.Compare(a.End, b.End))
	})
	out := ranges[:1]
	for _, item := range ranges[1:] {
		last := &out[len(out)-1]
		if item.Start <= last.End {
			last.End = max(last.End, item.End)
		} else {
			out = append(out, item)
		}
	}
	return out
}

// Normalize returns ranges sorted and coalesced in O(N log N), dropping empty,
// reversed and invalid ones. Inheritable ranges dominate overlapping non-inheritable ones.
func Normalize(ranges Rangelist) Rangelist {
	if len(ranges) == 0 {
		return nil
	}
	if isNormalized(ranges) {
		return slices.Clone(ranges)
	}
	var inh, nonInh Rangelist
	for _, item := range ranges {
		if item.Start < 0 || item.End <= item.Start {
			continue
		}
		if item.Inheritable {
			inh = append(inh, item)
		} else {
			nonInh = append(nonInh, item)
		}
	}
	inh = coalesceHomogeneous(inh)
	nonInh = coalesceHomogeneous(nonInh)
	if len(nonInh) == 0 {
		return inh
	}
	if len(inh) == 0 {
		return nonInh
	}
	return combineNormalized(inh, nonInh, func(pa, ia, pb, ib bool) (bool, bool) {
		return pa || pb, ia || ib
	})
}

func normalizedView(ranges Rangelist) Rangelist {
	if isNormalized(ranges) {
		return ranges
	}
	return Normalize(ranges)
}

// MergeRangelists returns the union. A range is inheritable if either input says so.
func MergeRangelists(first, second Rangelist) Rangelist {
	if len(first) == 0 {
		return Normalize(second)
	}
	if len(second) == 0 {
		return Normalize(first)
	}
	return combineNormalized(normalizedView(first), normalizedView(second), func(pa, ia, pb, ib bool) (bool, bool) {
		return pa || pb, ia || ib
	})
}

// IntersectRangelists returns the revisions in both lists. With considerInheritance, only
// those with equal inheritability.
func IntersectRangelists(first, second Rangelist, considerInheritance bool) Rangelist {
	if len(first) == 0 || len(second) == 0 {
		return nil
	}
	return combineNormalized(normalizedView(first), normalizedView(second), func(pa, ia, pb, ib bool) (bool, bool) {
		if considerInheritance && ia != ib {
			return false, false
		}
		return pa && pb, ia || ib
	})
}

// DiffRangelists returns the ranges that to deletes from from, followed by those it adds.
func DiffRangelists(from, to Rangelist, considerInheritance bool) (Rangelist, Rangelist) {
	return RemoveRangelist(to, from, considerInheritance), RemoveRangelist(from, to, considerInheritance)
}

// RemoveRangelist returns whiteboard without the revisions in eraser. With
// considerInheritance, ranges of different inheritability do not erase each other.
func RemoveRangelist(eraser, whiteboard Rangelist, considerInheritance bool) Rangelist {
	if len(whiteboard) == 0 {
		return nil
	}
	if len(eraser) == 0 {
		return Normalize(whiteboard)
	}
	return combineNormalized(normalizedView(whiteboard), normalizedView(eraser), func(white, whiteInherited, erase, eraseInherited bool) (bool, bool) {
		if considerInheritance && whiteInherited != eraseInherited {
			erase = false
		}
		return white && !erase, whiteInherited
	})
}

// Reverse returns the ranges in reverse order with their endpoints swapped, as needed to
// undo them.
func Reverse(ranges Rangelist) Rangelist {
	if len(ranges) == 0 {
		return nil
	}
	result := make(Rangelist, len(ranges))
	for index := range ranges {
		item := ranges[len(ranges)-1-index]
		result[index] = Range{Start: item.End, End: item.Start, Inheritable: item.Inheritable}
	}
	return result
}

// Inheritable returns the normalized ranges that apply to child paths.
func Inheritable(ranges Rangelist) Rangelist {
	if len(ranges) == 0 {
		return nil
	}
	norm := normalizedView(ranges)
	result := make(Rangelist, 0, len(norm))
	for _, item := range norm {
		if item.Inheritable {
			result = append(result, item)
		}
	}
	return result
}

// ToRevs lists every revision covered by ranges in ascending order. Callers
// should only invoke ToRevs on bounded rangelists.
func ToRevs(ranges Rangelist) []svn.Revnum {
	norm := normalizedView(ranges)
	var total int64
	for _, item := range norm {
		if item.Start < item.End {
			span := int64(item.End - item.Start)
			if total > maxPreallocRevs-span {
				total = maxPreallocRevs
				break
			}
			total += span
		}
	}
	revisions := make([]svn.Revnum, 0, total)
	for _, item := range norm {
		if item.Start >= item.End {
			continue
		}
		// Break before incrementing at item.End so math.MaxInt64 cannot wrap.
		for revision := item.Start + 1; ; revision++ {
			revisions = append(revisions, revision)
			if revision == item.End {
				break
			}
		}
	}
	return revisions
}

// Merge returns the union of first and second for every path.
func Merge(first, second Mergeinfo) Mergeinfo {
	result := make(Mergeinfo, max(len(first), len(second)))
	for key, r := range first {
		if ranges := MergeRangelists(r, second[key]); len(ranges) > 0 {
			result[key] = ranges
		}
	}
	for key, r := range second {
		if _, seen := first[key]; seen {
			continue
		}
		if ranges := Normalize(r); len(ranges) > 0 {
			result[key] = ranges
		}
	}
	return result
}

// Intersect applies IntersectRangelists to every path and drops empty results.
func Intersect(first, second Mergeinfo, considerInheritance bool) Mergeinfo {
	if len(first) == 0 || len(second) == 0 {
		return make(Mergeinfo)
	}
	// Iterate the smaller map so disjoint paths are skipped without allocating a key union.
	iter, other := first, second
	if len(second) < len(first) {
		iter, other = second, first
	}
	result := make(Mergeinfo)
	for key, r := range iter {
		otherRanges, ok := other[key]
		if !ok {
			continue
		}
		if ranges := IntersectRangelists(r, otherRanges, considerInheritance); len(ranges) > 0 {
			result[key] = ranges
		}
	}
	return result
}

// Remove applies RemoveRangelist to every path and drops empty results.
func Remove(eraser, whiteboard Mergeinfo, considerInheritance bool) Mergeinfo {
	result := make(Mergeinfo)
	for key, wb := range whiteboard {
		if ranges := RemoveRangelist(eraser[key], wb, considerInheritance); len(ranges) > 0 {
			result[key] = ranges
		}
	}
	return result
}

// CombineForked applies both sides' range changes to a common property value.
// Invalid mergeinfo must fall back to normal property conflict handling.
// Apache libsvn_wc/props.c:combine_forked_mergeinfo_props.
func CombineForked(base, mine, theirs []byte) ([]byte, bool) {
	original, err := Parse(string(base))
	if err != nil {
		return nil, false
	}
	local, err := Parse(string(mine))
	if err != nil {
		return nil, false
	}
	incoming, err := Parse(string(theirs))
	if err != nil {
		return nil, false
	}
	ld, la := Diff(original, local, true)
	rd, ra := Diff(original, incoming, true)
	combined := Merge(original, Merge(la, ra))
	return []byte(String(Remove(Merge(ld, rd), combined, true))), true
}

// Diff applies DiffRangelists to every path and drops empty results.
func Diff(from, to Mergeinfo, considerInheritance bool) (Mergeinfo, Mergeinfo) {
	return Remove(to, from, considerInheritance), Remove(from, to, considerInheritance)
}

// ReverseMergeinfo applies Reverse to every path.
func ReverseMergeinfo(info Mergeinfo) Mergeinfo {
	result := make(Mergeinfo, len(info))
	for path, ranges := range info {
		result[path] = Reverse(ranges)
	}
	return result
}

// InheritableMergeinfo applies Inheritable to every path and drops empty results.
func InheritableMergeinfo(info Mergeinfo) Mergeinfo {
	result := make(Mergeinfo)
	for path, ranges := range info {
		if filtered := Inheritable(ranges); len(filtered) > 0 {
			result[path] = filtered
		}
	}
	return result
}

// MergeCatalogs returns the union of both catalogs without modifying either.
func MergeCatalogs(first, second Catalog) Catalog {
	result := cloneCatalog(first)
	for path, info := range second {
		result[path] = Merge(result[path], info)
	}
	return result
}

// combineNormalized sweeps two already-normalized (sorted, disjoint) rangelists
// with two monotonic cursors so each boundary interval evaluates in O(1)
// amortized time without re-normalizing inputs inside the loop.
func combineNormalized(first, second Rangelist, predicate func(bool, bool, bool, bool) (bool, bool)) Rangelist {
	if len(first) == 0 && len(second) == 0 {
		return nil
	}
	boundaries := make([]svn.Revnum, 0, (len(first)+len(second))*2)
	for _, item := range first {
		boundaries = append(boundaries, item.Start, item.End)
	}
	for _, item := range second {
		boundaries = append(boundaries, item.Start, item.End)
	}
	slices.Sort(boundaries)
	unique := slices.Compact(boundaries)
	var result Rangelist
	idxA, idxB := 0, 0
	for index := 0; index+1 < len(unique); index++ {
		start, end := unique[index], unique[index+1]
		pa, ia := advanceCover(first, &idxA, start, end)
		pb, ib := advanceCover(second, &idxB, start, end)
		present, inherited := predicate(pa, ia, pb, ib)
		if !present {
			continue
		}
		if len(result) > 0 && result[len(result)-1].End == start && result[len(result)-1].Inheritable == inherited {
			result[len(result)-1].End = end
		} else {
			result = append(result, Range{Start: start, End: end, Inheritable: inherited})
		}
	}
	return result
}

func advanceCover(norm Rangelist, idx *int, start, end svn.Revnum) (bool, bool) {
	for *idx < len(norm) && norm[*idx].End <= start {
		*idx++
	}
	if *idx < len(norm) && norm[*idx].Start <= start && norm[*idx].End >= end {
		return true, norm[*idx].Inheritable
	}
	return false, false
}

func parseRevision(value string) (svn.Revnum, error) {
	number, err := strconv.ParseInt(value, decimalBase, revnumBitSize)
	if err != nil || number <= 0 {
		return 0, svn.Wrap(svn.ErrMergeinfoParseError, fmt.Sprintf("Could not parse mergeinfo string '%s'", value), svn.NewError(svn.ErrRevnumParseFailure, fmt.Sprintf("Invalid revision number found parsing '%s'", value)))
	}
	return svn.Revnum(number), nil
}

func hasDotSegment(path string) bool {
	for segment := range strings.SplitSeq(path, "/") {
		if segment == "." || segment == ".." {
			return true
		}
	}
	return false
}

func cloneCatalog(catalog Catalog) Catalog {
	result := make(Catalog, len(catalog))
	for path, info := range catalog {
		copied := make(Mergeinfo, len(info))
		for source, ranges := range info {
			copied[source] = slices.Clone(ranges)
		}
		result[path] = copied
	}
	return result
}
