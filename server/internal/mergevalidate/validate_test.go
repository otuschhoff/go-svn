package mergevalidate

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

func TestValidateDotSegmentsAndCancellation(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	for _, bad := range []string{"/a/../b:1\n", "/a/./b:1\n", "..:1\n", ".:1\n"} {
		if err := Validate(ctx, bad); !errors.Is(err, svn.ErrMergeinfoParseError) {
			t.Errorf("Validate(%q) = %v, want ErrMergeinfoParseError", bad, err)
		}
	}
	for _, good := range []string{"", "/trunk:1,\n", "/a..b/c.d:1-3,5*\n"} {
		if err := Validate(ctx, good); err != nil {
			t.Errorf("Validate(%q) = %v, want nil", good, err)
		}
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := Validate(canceledCtx, "/trunk:1-5\n"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Validate(canceled) = %v, want context.Canceled", err)
	}
}

func TestAppendRangelistCompactionBounds(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	repeatedOne := strings.Repeat("1,", 100000) + "1"
	gotOne, err := appendRangelist(ctx, nil, repeatedOne, 4)
	if err != nil || len(gotOne) != 1 || gotOne[0] != (mergeRange{start: 0, end: 1, inheritable: true}) {
		t.Fatalf("appendRangelist(100k repeated '1') = (%+v, %v), want single coalesced range", gotOne, err)
	}

	unsortedDup := strings.Repeat("3,1,", 64) + "3,1"
	gotUnsorted, err := appendRangelist(ctx, nil, unsortedDup, 4)
	if err != nil || len(gotUnsorted) != 2 {
		t.Fatalf("appendRangelist(unsorted duplicates) = (%+v, %v), want 2 ranges", gotUnsorted, err)
	}

	const nearBudget = 2048
	var altDup strings.Builder
	for i := range nearBudget - 1 {
		if i > 0 {
			altDup.WriteByte(',')
		}
		altDup.WriteString(strconv.Itoa(i*2 + 1))
	}
	for range 25000 {
		altDup.WriteString(",1,3")
	}
	gotAlt, err := appendRangelist(ctx, nil, altDup.String(), nearBudget)
	if err != nil || len(gotAlt) != nearBudget-1 {
		t.Fatalf("appendRangelist(near-budget alternating duplicates) = (len=%d, %v), want (%d, nil)", len(gotAlt), err, nearBudget-1)
	}

	if _, err = appendRangelist(ctx, nil, "1,3,5,7,9", 4); !errors.Is(err, svn.ErrMergeinfoParseError) {
		t.Fatalf("appendRangelist(exceeds limit) = %v, want ErrMergeinfoParseError", err)
	}
}
