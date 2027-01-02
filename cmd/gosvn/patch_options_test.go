package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestPatchStripValidation(t *testing.T) {
	t.Parallel()
	const negative = "E200004: Argument to --strip must be positive"
	missing := "E205001: Try '" + programName() + " help patch' for more information\ngosvn: E205001: Not enough arguments provided"
	for _, tc := range []struct{ args, diagnostic string }{
		{"--strip 0", missing},
		{"--strip 2147483647", missing},
		{"--strip -1 --strip 0", negative},
		{"--strip=-2147483648", negative},
		{"--strip=2147483648", "E205000: Invalid strip count '2147483648'\ngosvn: E200004: Number '2147483648' is out of range '[-2147483648, 2147483647]'"},
		{"--strip=0x1", "E205000: Invalid strip count '0x1'\ngosvn: E200004: Could not convert '0x1' into a number"},
	} {
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), strings.Fields("patch "+tc.args), nil, &stdout, &stderr)
		if code != 1 || stdout.Len() != 0 || stderr.String() != "gosvn: "+tc.diagnostic+"\n" {
			t.Errorf("%s: exit %d, stdout %q, stderr %q, want %q", tc.args, code, stdout.String(), stderr.String(), tc.diagnostic)
		}
	}
}

func TestPatchDecimalStrip(t *testing.T) {
	f := newMergeFixture(t, map[string]string{"f": "before\n"})
	const target = "a/b/c/d/e/f/g/h/i/j/f"
	f.write("edit.patch", "--- "+target+"\n+++ "+target+"\n@@ -1 +1 @@\n-before\n+after\n")
	runCLI(t, "patch", "--strip=08", "--strip=010", "edit.patch", "wc/trunk")
	f.text("wc/trunk/f", "after\n")
}
