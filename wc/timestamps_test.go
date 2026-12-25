package wc

import (
	"testing"
	"time"
)

func TestTimestampWait(t *testing.T) {
	t.Parallel()
	const ms = time.Millisecond
	fine := time.Date(2026, 1, 2, 3, 4, 5, int(500*ms), time.UTC)
	seconds := fine.Truncate(time.Second)
	for name, test := range map[string]struct {
		newest, now time.Time
		want        time.Duration
	}{
		"just written":     {fine, fine.Add(5 * ms), 15 * ms},
		"old":              {fine, fine.Add(time.Hour), 0},
		"nothing recorded": {time.Time{}, fine, 0},
		"in the future":    {fine.Add(time.Hour), fine, 0},
		"whole seconds":    {seconds, seconds.Add(300 * ms), 700 * ms},
	} {
		if got := max(0, timestampWait(test.newest, test.now)); got != test.want {
			t.Errorf("%s: %v, want %v", name, got, test.want)
		}
	}
}
