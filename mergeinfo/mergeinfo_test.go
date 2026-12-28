package mergeinfo

import (
	"math"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

func TestParseAndStringCanonical(t *testing.T) {
	info, err := Parse("/trunk:1-3,3-5,7*\n/branch:9,10")
	if err != nil {
		t.Fatal(err)
	}
	want := "/branch:9-10\n/trunk:1-5,7*"
	if got := String(info); got != want {
		t.Fatalf("String = %q, want %q", got, want)
	}
}

func TestToRevsMaxInt64Endpoint(t *testing.T) {
	got := ToRevs(Rangelist{{Start: svn.Revnum(math.MaxInt64 - 2), End: svn.Revnum(math.MaxInt64), Inheritable: true}})
	want := []svn.Revnum{svn.Revnum(math.MaxInt64 - 1), svn.Revnum(math.MaxInt64)}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ToRevs = %v, want %v", got, want)
	}
}

func TestRangelistAlgebra(t *testing.T) {
	first, _ := ParseRangelist("1-5,8-10*")
	second, _ := ParseRangelist("4-8")
	if got := MergeRangelists(first, second).String(); got != "1-8,9-10*" {
		t.Errorf("merge = %q", got)
	}
	if got := IntersectRangelists(first, second, false).String(); got != "4-5,8" {
		t.Errorf("intersection = %q", got)
	}
	if got := RemoveRangelist(second, first, false).String(); got != "1-3,9-10*" {
		t.Errorf("remove = %q", got)
	}
	deleted, added := DiffRangelists(first, second, false)
	if deleted.String() != "1-3,9-10*" || added.String() != "6-7" {
		t.Errorf("diff = %q, %q", deleted.String(), added.String())
	}
}

func TestMergeinfoInternalPredicates(t *testing.T) {
	if !hasDotSegment("/a/../b") {
		t.Fatal("dot segment was not detected")
	}
	first, _ := ParseRangelist("1-5,8-10*")
	second, _ := ParseRangelist("4-8")
	if got := RemoveRangelist(second, first, false).String(); got != "1-3,9-10*" {
		t.Fatalf("from minus to = %q", got)
	}
}

func TestInheritanceAndReverse(t *testing.T) {
	ranges, _ := ParseRangelist("1-2*,3-4")
	if got := Inheritable(ranges).String(); got != "3-4" {
		t.Fatalf("inheritable = %q", got)
	}
	reversed := Reverse(ranges)
	want := Rangelist{{Start: 4, End: 2, Inheritable: true}, {Start: 2, End: 0, Inheritable: false}}
	if !reflect.DeepEqual(reversed, want) {
		t.Fatalf("reverse = %#v", reversed)
	}
	if got := reversed.String(); got != "4-3,2-1*" {
		t.Fatalf("reversed string = %q", got)
	}
	if got := ToRevs(ranges); !reflect.DeepEqual(got, []svn.Revnum{1, 2, 3, 4}) {
		t.Fatalf("revisions = %v", got)
	}
}

func TestReferenceInheritanceAlgebra(t *testing.T) {
	first, _ := ParseRangelist("1-6,12-16,30-32*,40-42")
	second, _ := ParseRangelist("1,3-4*,7,9,11-12,31-34*,38-44")
	if got := IntersectRangelists(first, second, true).String(); got != "1,12,31-32*,40-42" {
		t.Fatalf("inheritance-aware intersection = %q", got)
	}
	if got := IntersectRangelists(first, second, false).String(); got != "1,3-4,12,31-32*,40-42" {
		t.Fatalf("inheritance-agnostic intersection = %q", got)
	}
	whiteboard, _ := ParseRangelist("1-44*")
	eraser, _ := ParseRangelist("5")
	if got := RemoveRangelist(eraser, whiteboard, true).String(); got != "1-44*" {
		t.Fatalf("inheritance-aware removal = %q", got)
	}
	if got := RemoveRangelist(eraser, whiteboard, false).String(); got != "1-4*,6-44*" {
		t.Fatalf("inheritance-agnostic removal = %q", got)
	}
}

func TestCombineForked(t *testing.T) {
	got, ok := CombineForked([]byte("/A:3*"), []byte("/A:3"), []byte("/A:3*,5"))
	if !ok || string(got) != "/A:3,5" {
		t.Fatalf("combined mergeinfo = %q, ok=%v", got, ok)
	}
	if _, ok := CombineForked(nil, []byte("bad"), []byte("/A:5")); ok {
		t.Fatal("accepted invalid property")
	}
}

func TestMergeinfoMapDiffIntersectAndRemove(t *testing.T) {
	from, _ := Parse("/trunk:1,3-4,7,9,11-12,31-34\n/old:2")
	to, _ := Parse("/trunk:1-6,12-16,30-32\n/new:4")
	deleted, added := Diff(from, to, false)
	if got := String(deleted); got != "/old:2\n/trunk:7,9,11,33-34" {
		t.Fatalf("deleted = %q", got)
	}
	if got := String(added); got != "/new:4\n/trunk:2,5-6,13-16,30" {
		t.Fatalf("added = %q", got)
	}
	if got := String(Intersect(from, to, false)); got != "/trunk:1,3-4,12,31-32" {
		t.Fatalf("intersection = %q", got)
	}
	if got := String(Remove(to, from, false)); got != String(deleted) {
		t.Fatalf("remove = %q", got)
	}
}

func TestMergeinfoAndCatalogOperations(t *testing.T) {
	first, _ := Parse("/trunk:1-3")
	second, _ := Parse("/trunk:3-5\n/branch:7")
	if got := String(Merge(first, second)); got != "/branch:7\n/trunk:1-5" {
		t.Fatalf("merge = %q", got)
	}
	catalog := MergeCatalogs(Catalog{"/wc": first}, Catalog{"/wc": second, "/other": first})
	if len(catalog) != 2 || String(catalog["/wc"]) != "/branch:7\n/trunk:1-5" {
		t.Fatalf("catalog = %#v", catalog)
	}
}

func TestMergeinfoDiagnostics(t *testing.T) {
	for value, want := range map[string]string{
		"/a":      "Pathname not terminated by ':'",
		"/a:one":  "Could not parse mergeinfo string 'one'",
		"/a:4-1":  "Unable to parse reversed revision range '4-1'",
		"/a:":     "Mergeinfo for '/a' maps to an empty revision range",
		"/a:3,3*": "Unable to parse overlapping revision ranges '3' and '3*' with different inheritance types",
	} {
		if _, err := Parse(value); err == nil || err.Error() != want {
			t.Errorf("%q: %v", value, err)
		}
	}
}

func TestParseRejectsInvalidMergeinfo(t *testing.T) {
	for _, value := range []string{
		"\n",
		"\r\n",
		"\n/trunk:1",
		"/trunk:1\n\n/branch:2",
		"/trunk:1\n\n",
		"/trunk:0",
		"/trunk:3-1",
		"/trunk:3-3",
		"/trunk:3-7*,4-8",
		"/trunk:",
		"/a/../b:1",
		"a/../b:1",
		"/trunk:1 ,2",
		"/trunk:1, 2",
		"/trunk:1,2 ",
		"/trunk:1 -2",
		"/trunk:1- 2",
		"/trunk:1-2 *",
		"/trunk:1\v",
		"/trunk:1\f",
		"/trunk:\r1",
		"/trunk:1,",
		"/trunk:1,\r\n",
		"/trunk:,\n",
	} {
		if _, err := Parse(value); err == nil {
			t.Errorf("Parse(%q) succeeded", value)
		}
	}
	if empty, err := Parse(""); err != nil || len(empty) != 0 {
		t.Fatalf("Parse(\"\") = (%v, %v), want empty", empty, err)
	}
	// Apache libsvn_subr/mergeinfo.c:parse_pathname canonicalizes relative paths,
	// trailing slashes, and redundant slashes; parse_revlist allows leading ASCII
	// whitespace (' ', '\t', '\v', '\f'), a trailing comma immediately before LF,
	// and a single optional terminal newline.
	canon, err := Parse("trunk:1,\n/trunk/:2\n//trunk: \t\v\f3\nbranches/a:\v3-4\nbranches/b:\f5,\n:6\n")
	if err != nil {
		t.Fatalf("Parse(canonicalized paths) = %v", err)
	}
	if got := String(canon); got != "/:6\n/branches/a:3-4\n/branches/b:5\n/trunk:1-3" {
		t.Fatalf("String(canonicalized paths) = %q, want %q", got, "/:6\n/branches/a:3-4\n/branches/b:5\n/trunk:1-3")
	}
	if info, err := Parse("/:path:3"); err != nil || info["/:path"].String() != "3" {
		t.Fatalf("colon path = %#v, %v", info, err)
	}
}

func TestLargeCherryPickRangelistScaling(t *testing.T) {
	t.Parallel()
	const count = 2500
	var bA, bB strings.Builder
	for i := range count {
		if i > 0 {
			bA.WriteByte(',')
			bB.WriteByte(',')
		}
		revA := int64(i*4 + 1)
		bA.WriteString(strconv.FormatInt(revA, 10))
		bA.WriteByte('-')
		bA.WriteString(strconv.FormatInt(revA+1, 10))
		if i%2 == 0 {
			bA.WriteByte('*')
		}
		revB := int64(i*4 + 2)
		bB.WriteString(strconv.FormatInt(revB, 10))
		bB.WriteByte('-')
		bB.WriteString(strconv.FormatInt(revB+2, 10))
	}
	first, err := ParseRangelist(bA.String())
	if err != nil {
		t.Fatalf("ParseRangelist first: %v", err)
	}
	second, err := ParseRangelist(bB.String())
	if err != nil {
		t.Fatalf("ParseRangelist second: %v", err)
	}
	merged := MergeRangelists(first, second)
	if len(merged) == 0 {
		t.Fatal("expected non-empty merged rangelist")
	}
	inter := IntersectRangelists(first, second, false)
	if len(inter) != count {
		t.Fatalf("intersection count = %d, want %d", len(inter), count)
	}
	rem := RemoveRangelist(second, first, false)
	if len(rem) != count {
		t.Fatalf("remaining count = %d, want %d", len(rem), count)
	}
}

func TestEmptySideFastPathsAndIsolation(t *testing.T) {
	t.Parallel()
	unnorm := Rangelist{{Start: 4, End: 6, Inheritable: true}, {Start: 1, End: 3, Inheritable: true}}
	merged := MergeRangelists(nil, unnorm)
	if merged.String() != "2-3,5-6" {
		t.Fatalf("MergeRangelists(nil, unnorm) = %q", merged.String())
	}
	merged[0].End = 99
	if unnorm[1].End != 3 {
		t.Fatal("MergeRangelists aliased input slice")
	}
	if got := MergeRangelists(unnorm, nil); got.String() != "2-3,5-6" {
		t.Fatalf("MergeRangelists(unnorm, nil) = %q", got.String())
	}
	if got := IntersectRangelists(nil, unnorm, true); len(got) != 0 {
		t.Fatalf("IntersectRangelists(nil, unnorm) = %v, want empty", got)
	}
	if got := IntersectRangelists(unnorm, nil, false); len(got) != 0 {
		t.Fatalf("IntersectRangelists(unnorm, nil) = %v, want empty", got)
	}
	if got := RemoveRangelist(unnorm, nil, true); len(got) != 0 {
		t.Fatalf("RemoveRangelist(unnorm, nil) = %v, want empty", got)
	}
	if got := RemoveRangelist(nil, unnorm, true); got.String() != "2-3,5-6" {
		t.Fatalf("RemoveRangelist(nil, unnorm) = %q", got.String())
	}
	if got := String(nil); got != "" {
		t.Fatalf("String(nil) = %q, want empty", got)
	}

	// Asymmetric Mergeinfo Intersect, Merge, and Remove.
	small := Mergeinfo{"/a": {{Start: 0, End: 5, Inheritable: true}}}
	large := Mergeinfo{
		"/a": {{Start: 2, End: 7, Inheritable: true}},
		"/b": {{Start: 0, End: 2, Inheritable: true}},
		"/c": {{Start: 1, End: 3, Inheritable: false}},
	}
	if got := String(Intersect(small, large, true)); got != "/a:3-5" {
		t.Fatalf("Intersect(small, large) = %q, want /a:3-5", got)
	}
	if got := String(Intersect(large, small, true)); got != "/a:3-5" {
		t.Fatalf("Intersect(large, small) = %q, want /a:3-5", got)
	}
	if got := String(Intersect(nil, large, true)); got != "" {
		t.Fatalf("Intersect(nil, large) = %q, want empty", got)
	}
	if got := String(Remove(large, small, true)); got != "/a:1-2" {
		t.Fatalf("Remove(large, small) = %q, want /a:1-2", got)
	}
	if got := String(Merge(small, large)); got != "/a:1-7\n/b:1-2\n/c:2-3*" {
		t.Fatalf("Merge(small, large) = %q", got)
	}
	revs := ToRevs(Rangelist{{Start: 0, End: 2, Inheritable: true}, {Start: 4, End: 6, Inheritable: true}})
	if len(revs) != 4 || revs[0] != 1 || revs[1] != 2 || revs[2] != 5 || revs[3] != 6 {
		t.Fatalf("ToRevs = %v, want [1 2 5 6]", revs)
	}
}

func TestReverseMergeinfo(t *testing.T) {
	t.Parallel()
	info := Mergeinfo{
		"/trunk":    {{Start: 1, End: 3, Inheritable: true}, {Start: 5, End: 8, Inheritable: false}},
		"/branches": {{Start: 0, End: 2, Inheritable: true}},
	}
	rev := ReverseMergeinfo(info)
	if len(rev["/trunk"]) != 2 || rev["/trunk"][0] != (Range{Start: 8, End: 5, Inheritable: false}) || rev["/trunk"][1] != (Range{Start: 3, End: 1, Inheritable: true}) {
		t.Fatalf("ReverseMergeinfo(/trunk) = %#v", rev["/trunk"])
	}
	if len(rev["/branches"]) != 1 || rev["/branches"][0] != (Range{Start: 2, End: 0, Inheritable: true}) {
		t.Fatalf("ReverseMergeinfo(/branches) = %#v", rev["/branches"])
	}
	if info["/trunk"][0].Start != 1 {
		t.Fatal("ReverseMergeinfo mutated input")
	}
}

func FuzzParse(f *testing.F) {
	f.Add("/trunk:1-3,5*\n/branch:7")
	f.Add("invalid")
	f.Fuzz(func(t *testing.T, value string) {
		parsed, err := Parse(value)
		if err != nil {
			return
		}
		reparsed, err := Parse(String(parsed))
		if err != nil {
			t.Fatal(err)
		}
		if String(reparsed) != String(parsed) {
			t.Fatal("canonical mergeinfo is unstable")
		}
	})
}

func BenchmarkParseAndString(b *testing.B) {
	const sample = "/branches/1.0:2-15,19,22-30*\r\n/branches/2.0:40-55,60\r\n/trunk:1-100,105-120*\r\n"
	b.ReportAllocs()
	for b.Loop() {
		parsed, err := Parse(sample)
		if err != nil {
			b.Fatal(err)
		}
		_ = String(parsed)
	}
}
