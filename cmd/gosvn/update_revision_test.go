package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestUpdateAndSwitchRevisions(t *testing.T) {
	f := newMergeFixture(t, map[string]string{"f": "1\n"}) // r2, copied to branch in r3
	f.write("wc/trunk/f", "1\n2\n")
	f.commit("wc") // r4
	f.write("wc/trunk/f", "1\n2\n3\n")
	f.commit("wc") // r5
	const file = "wc/trunk/f"
	runCLI(t, "up", "-rPREV", file)
	f.text(file, "1\n2\n")
	runCLI(t, "up", "-r{2099-01-01}", file)
	f.text(file, "1\n2\n3\n")
	f.check("Updating 'wc/trunk/f':\nD    wc/trunk/f\nUpdated to revision 0.\n", "up", "-r{2001-01-01}", file)
	runCLI(t, "up", "wc")

	for _, ignore := range []string{"", "--ignore-ancestry"} {
		args := strings.Fields("switch " + ignore)
		runCLI(t, append(args, f.u+"/trunk/f@4", file)...)
		f.text(file, "1\n2\n")
		runCLI(t, append(args, "-rHEAD", f.u+"/trunk/f@4", file)...)
		f.text(file, "1\n2\n3\n")
		var stdout, stderr bytes.Buffer
		if code := run(t.Context(), append(args, "-r{2001-01-01}", f.u+"/trunk/f", file), strings.NewReader(""), &stdout, &stderr); code == 0 {
			t.Errorf("switch %s to a revision without the file: %s", ignore, stdout.String())
		}
		f.text(file, "1\n2\n3\n")
	}
}
