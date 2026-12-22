package mergeinfo

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

// Inheritance selects which paths to search for mergeinfo.
type Inheritance uint8

// Mergeinfo lookup modes search the target only, the target and its ancestors,
// or only the ancestors, respectively.
const (
	InheritanceExplicit Inheritance = iota
	InheritanceInherited
	InheritanceNearestAncestor
)

// Range describes a merge from Start to End. A forward range covers (Start, End].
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

// Parse reads an svn:mergeinfo value, combining repeated source paths.
func Parse(value string) (Mergeinfo, error) {
	result := make(Mergeinfo)
	for lineNumber, line := range strings.Split(strings.ReplaceAll(value, "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		separator := strings.LastIndexByte(line, ':')
		if separator < 0 {
			return nil, &svn.Error{Code: svn.ErrMergeinfoParseError, Message: "Pathname not terminated by ':'"}
		}
		path, ranges := line[:separator], line[separator+1:]
		if strings.TrimSpace(ranges) == "" {
			return nil, &svn.Error{
				Code:    svn.ErrMergeinfoParseError,
				Message: fmt.Sprintf("Mergeinfo for '%s' maps to an empty revision range", path),
			}
		}
		if !svnpath.FspathIsCanonical(path) || hasDotSegment(path) {
			return nil, fmt.Errorf("%w: invalid mergeinfo line %d", svn.ErrMergeinfoParseError, lineNumber+1)
		}
		parsed, err := ParseRangelist(ranges)
		if err != nil {
			return nil, err
		}
		result[path] = MergeRangelists(result[path], parsed)
	}
	return result, nil
}

// ParseRangelist parses comma-separated revisions and ranges, where * marks non-inheritable revisions.
func ParseRangelist(value string) (Rangelist, error) {
	if strings.TrimSpace(value) == "" {
		return nil, fmt.Errorf("%w: empty rangelist", svn.ErrMergeinfoParseError)
	}
	ranges := make(Rangelist, 0)
	for _, field := range strings.Split(value, ",") {
		item, err := parseRange(strings.TrimSpace(field))
		if err != nil {
			return nil, err
		}
		ranges = append(ranges, item)
	}
	for index, first := range ranges {
		for _, second := range ranges[index+1:] {
			if first.Start < second.End && second.Start < first.End && first.Inheritable != second.Inheritable {
				return nil, &svn.Error{
					Code:    svn.ErrMergeinfoParseError,
					Message: fmt.Sprintf("Unable to parse overlapping revision ranges '%s' and '%s' with different inheritance types", Rangelist{first}, Rangelist{second}),
				}
			}
		}
	}
	return Normalize(ranges), nil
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
			return Range{}, &svn.Error{
				Code:    svn.ErrMergeinfoParseError,
				Message: fmt.Sprintf("Unable to parse reversed revision range '%s'", field),
			}
		}
	}
	return Range{Start: start - 1, End: end, Inheritable: inheritable}, nil
}

// String formats normalized mergeinfo in sorted source-path order.
func String(info Mergeinfo) string {
	paths := make([]string, 0, len(info))
	for path := range info {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	var result strings.Builder
	for _, path := range paths {
		ranges := Normalize(info[path])
		if len(ranges) == 0 {
			continue
		}
		if result.Len() > 0 {
			result.WriteByte('\n')
		}
		result.WriteString(path)
		result.WriteByte(':')
		result.WriteString(ranges.String())
	}
	return result.String()
}

func (ranges Rangelist) String() string {
	parts := make([]string, 0, len(ranges))
	for _, item := range ranges {
		var text string
		switch {
		case item.Start == item.End-1:
			text = strconv.FormatInt(int64(item.End), 10)
		case item.Start-1 == item.End:
			text = "-" + strconv.FormatInt(int64(item.Start), 10)
		case item.Start < item.End:
			text = strconv.FormatInt(int64(item.Start+1), 10) + "-" + strconv.FormatInt(int64(item.End), 10)
		case item.Start > item.End:
			text = strconv.FormatInt(int64(item.Start), 10) + "-" + strconv.FormatInt(int64(item.End+1), 10)
		default:
			continue
		}
		if !item.Inheritable {
			text += "*"
		}
		parts = append(parts, text)
	}
	return strings.Join(parts, ",")
}

// Normalize coalesces forward ranges, giving inheritable ranges precedence on overlap.
func Normalize(ranges Rangelist) Rangelist {
	boundaries := make([]svn.Revnum, 0, len(ranges)*2)
	for _, item := range ranges {
		if item.Start < 0 || item.End <= item.Start {
			continue
		}
		boundaries = append(boundaries, item.Start, item.End)
	}
	return combine(boundaries, func(start, end svn.Revnum) (bool, bool) {
		present, inheritable := false, false
		for _, item := range ranges {
			if item.Start <= start && item.End >= end {
				present = true
				inheritable = inheritable || item.Inheritable
			}
		}
		return present, inheritable
	})
}

// MergeRangelists returns the union of two revision sets.
func MergeRangelists(first, second Rangelist) Rangelist {
	boundaries := collectBoundaries(first, second)
	return combine(boundaries, func(start, end svn.Revnum) (bool, bool) {
		pa, ia := covers(first, start, end)
		pb, ib := covers(second, start, end)
		return pa || pb, ia || ib
	})
}

// IntersectRangelists returns common revisions, optionally requiring matching inheritance.
func IntersectRangelists(first, second Rangelist, considerInheritance bool) Rangelist {
	boundaries := collectBoundaries(first, second)
	return combine(boundaries, func(start, end svn.Revnum) (bool, bool) {
		pa, ia := covers(first, start, end)
		pb, ib := covers(second, start, end)
		if considerInheritance && ia != ib {
			return false, false
		}
		return pa && pb, ia || ib
	})
}

// DiffRangelists returns the revisions removed and added when changing from one list to another.
func DiffRangelists(from, to Rangelist, considerInheritance bool) (Rangelist, Rangelist) {
	return RemoveRangelist(to, from, considerInheritance), RemoveRangelist(from, to, considerInheritance)
}

// RemoveRangelist subtracts eraser from whiteboard, optionally requiring matching inheritance.
func RemoveRangelist(eraser, whiteboard Rangelist, considerInheritance bool) Rangelist {
	boundaries := collectBoundaries(eraser, whiteboard)
	return combine(boundaries, func(start, end svn.Revnum) (bool, bool) {
		white, whiteInherited := covers(whiteboard, start, end)
		erase, eraseInherited := covers(eraser, start, end)
		if considerInheritance && whiteInherited != eraseInherited {
			erase = false
		}
		return white && !erase, whiteInherited
	})
}

// Reverse reverses the order and direction of the ranges for a reverse merge.
func Reverse(ranges Rangelist) Rangelist {
	result := make(Rangelist, len(ranges))
	for index := range ranges {
		item := ranges[len(ranges)-1-index]
		result[index] = Range{Start: item.End, End: item.Start, Inheritable: item.Inheritable}
	}
	return result
}

// Inheritable returns the normalized ranges that apply to descendants.
func Inheritable(ranges Rangelist) Rangelist {
	result := make(Rangelist, 0, len(ranges))
	for _, item := range Normalize(ranges) {
		if item.Inheritable {
			result = append(result, item)
		}
	}
	return result
}

// ToRevs expands normalized ranges into distinct revisions in ascending order.
func ToRevs(ranges Rangelist) []svn.Revnum {
	var revisions []svn.Revnum
	for _, item := range Normalize(ranges) {
		for revision := item.Start + 1; revision <= item.End; revision++ {
			revisions = append(revisions, revision)
		}
	}
	return revisions
}

// Merge unions the revision sets for each source path.
func Merge(first, second Mergeinfo) Mergeinfo {
	return combineMergeinfo(first, second, MergeRangelists)
}

// Intersect returns the revisions shared by both inputs at each source path.
func Intersect(first, second Mergeinfo, considerInheritance bool) Mergeinfo {
	return combineMergeinfo(first, second, func(a, b Rangelist) Rangelist { return IntersectRangelists(a, b, considerInheritance) })
}

// Remove subtracts eraser from whiteboard for each source path.
func Remove(eraser, whiteboard Mergeinfo, considerInheritance bool) Mergeinfo {
	return combineMergeinfo(whiteboard, eraser, func(a, b Rangelist) Rangelist { return RemoveRangelist(b, a, considerInheritance) })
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

// Diff returns the mergeinfo deleted and added when changing from one value to another.
func Diff(from, to Mergeinfo, considerInheritance bool) (Mergeinfo, Mergeinfo) {
	return Remove(to, from, considerInheritance), Remove(from, to, considerInheritance)
}

// ReverseMergeinfo reverses the ranges for every source path.
func ReverseMergeinfo(info Mergeinfo) Mergeinfo {
	result := make(Mergeinfo, len(info))
	for path, ranges := range info {
		result[path] = Reverse(ranges)
	}
	return result
}

// InheritableMergeinfo keeps only source paths and revisions that apply to descendants.
func InheritableMergeinfo(info Mergeinfo) Mergeinfo {
	result := make(Mergeinfo)
	for path, ranges := range info {
		if filtered := Inheritable(ranges); len(filtered) > 0 {
			result[path] = filtered
		}
	}
	return result
}

// MergeCatalogs combines the mergeinfo for each path in either catalog.
func MergeCatalogs(first, second Catalog) Catalog {
	result := cloneCatalog(first)
	for path, info := range second {
		result[path] = Merge(result[path], info)
	}
	return result
}

func combineMergeinfo(first, second Mergeinfo, operation func(Rangelist, Rangelist) Rangelist) Mergeinfo {
	result := make(Mergeinfo)
	keys := make(map[string]struct{}, len(first)+len(second))
	for key := range first {
		keys[key] = struct{}{}
	}
	for key := range second {
		keys[key] = struct{}{}
	}
	for key := range keys {
		if ranges := operation(first[key], second[key]); len(ranges) > 0 {
			result[key] = ranges
		}
	}
	return result
}

func collectBoundaries(lists ...Rangelist) []svn.Revnum {
	var values []svn.Revnum
	for _, list := range lists {
		for _, item := range Normalize(list) {
			values = append(values, item.Start, item.End)
		}
	}
	return values
}

func combine(boundaries []svn.Revnum, predicate func(svn.Revnum, svn.Revnum) (bool, bool)) Rangelist {
	if len(boundaries) == 0 {
		return nil
	}
	sort.Slice(boundaries, func(i, j int) bool { return boundaries[i] < boundaries[j] })
	unique := boundaries[:0]
	for _, value := range boundaries {
		if len(unique) == 0 || unique[len(unique)-1] != value {
			unique = append(unique, value)
		}
	}
	var result Rangelist
	for index := 0; index+1 < len(unique); index++ {
		start, end := unique[index], unique[index+1]
		present, inherited := predicate(start, end)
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

func covers(ranges Rangelist, start, end svn.Revnum) (bool, bool) {
	for _, item := range Normalize(ranges) {
		if item.Start <= start && item.End >= end {
			return true, item.Inheritable
		}
	}
	return false, false
}

func parseRevision(value string) (svn.Revnum, error) {
	number, err := strconv.ParseInt(value, 10, 64)
	if err != nil || number <= 0 {
		return 0, svn.Wrap(svn.ErrMergeinfoParseError, fmt.Sprintf("Could not parse mergeinfo string '%s'", value), svn.NewError(svn.ErrRevnumParseFailure, fmt.Sprintf("Invalid revision number found parsing '%s'", value)))
	}
	return svn.Revnum(number), nil
}

func hasDotSegment(path string) bool {
	for _, segment := range strings.Split(path, "/") {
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
			copied[source] = append(Rangelist(nil), ranges...)
		}
		result[path] = copied
	}
	return result
}
