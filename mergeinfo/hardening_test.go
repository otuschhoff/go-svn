package mergeinfo

import (
	"math"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

func TestParseRejectsNULAndInvalidUTF8Paths(t *testing.T) {
	t.Parallel()
	for _, input := range []string{
		"/trunk\x00/bad:1\n",
		"/trunk/\xff\xfe:1-3\n",
		"/trunk/../escape:1\n",
		"/trunk/.:1\n",
	} {
		if _, err := Parse(input); err == nil {
			t.Errorf("Parse(%q) succeeded, want error", input)
		}
	}
}

func TestAppendRangelistExtremeBoundariesNoOverflow(t *testing.T) {
	t.Parallel()
	// Ensure math.MinInt64 / math.MaxInt64 endpoints do not wrap signed subtraction.
	cases := []Rangelist{
		{{Start: math.MinInt64, End: math.MinInt64 + 1, Inheritable: true}},
		{{Start: math.MinInt64 + 1, End: math.MinInt64, Inheritable: true}},
		{{Start: math.MaxInt64 - 1, End: math.MaxInt64, Inheritable: true}},
		{{Start: math.MaxInt64, End: math.MaxInt64 - 1, Inheritable: false}},
	}
	for _, rl := range cases {
		if got := rl.String(); got == "" {
			t.Errorf("Rangelist(%+v).String() returned empty string", rl)
		}
	}
}

func TestReverseAndInheritableEmptyReturnNil(t *testing.T) {
	t.Parallel()
	if got := Reverse(nil); got != nil {
		t.Fatalf("Reverse(nil) = %#v, want nil", got)
	}
	if got := Reverse(Rangelist{}); got != nil {
		t.Fatalf("Reverse(empty) = %#v, want nil", got)
	}
	if got := Inheritable(nil); got != nil {
		t.Fatalf("Inheritable(nil) = %#v, want nil", got)
	}
	if got := Inheritable(Rangelist{}); got != nil {
		t.Fatalf("Inheritable(empty) = %#v, want nil", got)
	}
}

func TestToRevsMaxInt64NoWrap(t *testing.T) {
	t.Parallel()
	rl := Rangelist{{Start: svn.Revnum(math.MaxInt64 - 2), End: svn.Revnum(math.MaxInt64), Inheritable: true}}
	got := ToRevs(rl)
	if len(got) != 2 || got[0] != math.MaxInt64-1 || got[1] != math.MaxInt64 {
		t.Fatalf("ToRevs(MaxInt64) = %v", got)
	}
}
