package client

import (
	"testing"

	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/wc"
)

func TestUnlockTokenForceIgnoresRecordedToken(t *testing.T) {
	target := &resolvedTarget{workingInfo: &wc.Info{Lock: &svn.Lock{Token: "stale"}}}
	for force, want := range map[bool]string{false: "stale", true: ""} {
		if token, err := unlockToken(t.Context(), target, "f", force); err != nil || token != want {
			t.Errorf("force=%v: token=%q error=%v, want %q", force, token, err, want)
		}
	}
}
