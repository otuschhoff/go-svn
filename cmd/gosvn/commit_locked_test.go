package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestCommitLockedFile(t *testing.T) {
	f := newMergeFixture(t, map[string]string{"f": "1\n"})
	runCLI(t, "lock", f.u+"/trunk/f")
	f.write("wc/trunk/f", "2\n")
	var stdout, stderr bytes.Buffer
	if run(t.Context(), []string{"ci", "-mx", "wc"}, strings.NewReader(""), &stdout, &stderr) == 0 {
		t.Fatalf("committed a locked file: %s", stdout.String())
	}
	for _, want := range []string{"E195022: Commit failed", "f' is locked in another working copy\n", "E160037: Cannot verify lock on path '/trunk/f'; no matching lock-token available\n"} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("%q is not in %s", want, stderr.String())
		}
	}
}
