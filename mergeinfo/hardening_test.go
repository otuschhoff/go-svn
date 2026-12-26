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
	cases := []struct {
		rl   Rangelist
		want string
	}{
		{Rangelist{{Start: math.MinInt64, End: math.MinInt64 + 1, Inheritable: true}}, "-9223372036854775807"},
		{Rangelist{{Start: math.MinInt64 + 1, End: math.MinInt64, Inheritable: true}}, "--9223372036854775807"},
		{Rangelist{{Start: math.MaxInt64 - 1, End: math.MaxInt64, Inheritable: true}}, "9223372036854775807"},
		{Rangelist{{Start: math.MaxInt64, End: math.MaxInt64 - 1, Inheritable: false}}, "-9223372036854775807*"},
		{Rangelist{{Start: math.MaxInt64, End: math.MinInt64, Inheritable: true}}, "9223372036854775807--9223372036854775807"},
		{Rangelist{{Start: math.MinInt64, End: math.MaxInt64, Inheritable: true}}, "-9223372036854775807-9223372036854775807"},
	}
	for _, tc := range cases {
		if got := tc.rl.String(); got != tc.want {
			t.Errorf("Rangelist(%+v).String() = %q, want %q", tc.rl, got, tc.want)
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
