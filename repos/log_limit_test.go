package repos_test

import (
	"context"
	"slices"
	"testing"

	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

func TestLogLimitHistory(t *testing.T) {
	repo := historyRepo(t)
	for _, tc := range []struct {
		start, end svn.Revnum
		limit      int
		strict     bool
		want       []svn.Revnum
	}{
		{6, 0, 1, false, []svn.Revnum{4}},
		{6, 3, 0, false, []svn.Revnum{4, 3}},
		{0, 6, 1, false, []svn.Revnum{2}},
		{0, 6, 2, false, []svn.Revnum{2, 3}},
		{0, 6, 3, false, []svn.Revnum{2, 3, 4}},
		{0, 6, 9, false, []svn.Revnum{2, 3, 4}},
		{0, 6, 0, false, []svn.Revnum{2, 3, 4}},
		{6, 0, 0, true, []svn.Revnum{4}},
	} {
		var got []svn.Revnum
		older := 0
		r := repo.WithHistoryAuthz(func(_ context.Context, p string) (bool, error) {
			if p == "/old/f" {
				older++
			}
			return true, nil
		})
		opts := ra.LogOptions{Paths: []string{"copy/f"}, Start: tc.start, End: tc.end, Limit: tc.limit, StrictNodeHistory: tc.strict}
		err := r.Log(t.Context(), opts, func(e *svn.LogEntry) error {
			got = append(got, e.Revision)
			return nil
		})
		mustHistory(t, err)
		if !slices.Equal(got, tc.want) || tc.limit == 1 && tc.start == 6 && older > 1 {
			t.Errorf("%+v: got %v; %d historical checks", tc, got, older)
		}
	}
}
