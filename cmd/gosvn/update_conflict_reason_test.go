package main

import (
	"os"
	"strings"
	"testing"
)

// The expected descriptions come from svn 1.15.0.
func TestUpdateConflictReasons(t *testing.T) {
	replaceFile := func(f mergeFixture) {
		runCLI(t, "rm", "wc/trunk/f")
		f.write("wc/trunk/f", "new\n")
		runCLI(t, "add", "wc/trunk/f")
	}
	replaceDir := func(mergeFixture) {
		runCLI(t, "rm", "wc/trunk/d")
		runCLI(t, "mkdir", "wc/trunk/d")
	}
	obstruct := func(name string, dir bool) func(mergeFixture) {
		return func(f mergeFixture) {
			if err := os.RemoveAll(name); err != nil {
				t.Fatal(err)
			}
			if !dir {
				f.write(name, "x\n")
			} else if err := os.Mkdir(name, 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	edit := func(name string) func(mergeFixture) {
		return func(f mergeFixture) { f.write("other/trunk/"+name, "incoming\n") }
	}
	run := func(args ...string) func(mergeFixture) { return func(mergeFixture) { runCLI(t, args...) } }
	for name, test := range map[string]struct {
		local, incoming func(mergeFixture)
		want            string
	}{
		"replaced file, text":       {replaceFile, edit("f"), "local file replace, incoming file edit"},
		"replaced file, property":   {replaceFile, run("ps", "p", "v", "other/trunk/f"), "local file replace, incoming file edit"},
		"replaced directory":        {replaceDir, edit("d/g"), "local dir replace, incoming dir edit"},
		"obstructed file":           {obstruct("wc/trunk/f", true), edit("f"), "local dir obstruction, incoming file edit"},
		"obstructed directory":      {obstruct("wc/trunk/d", false), edit("d/g"), "local file obstruction, incoming dir edit"},
		"obstructed file, gone":     {obstruct("wc/trunk/f", true), run("rm", "other/trunk/f"), "local file edit, incoming file delete or move"},
		"obstructed directory gone": {obstruct("wc/trunk/d", false), run("rm", "other/trunk/d"), "local dir edit, incoming dir delete or move"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMergeFixture(t, map[string]string{"f": "1\n", "d/g": "1\n"})
			runCLI(t, "co", f.u, "other")
			test.local(f)
			test.incoming(f)
			runCLI(t, "ci", "-mx", "other")
			runCLI(t, "up", "--accept=postpone", "wc")
			if got := runCLI(t, "st", "wc"); !strings.Contains(got, ">   "+test.want+" upon update\n") {
				t.Errorf("want %q in\n%s", test.want, got)
			}
		})
	}
}

// A mixed-revision directory that was replaced keeps no old children when the repository deletes it.
func TestUpdateDeletesReplacedDirectory(t *testing.T) {
	f := newMergeFixture(t, map[string]string{"d/s/f": "1\n"})
	f.write("wc/trunk/d/s/f", "2\n")
	runCLI(t, "ci", "-mx", "wc")
	runCLI(t, "rm", "wc/trunk/d")
	runCLI(t, "mkdir", "wc/trunk/d")
	runCLI(t, "rm", f.u+"/trunk/d", "-mx")
	runCLI(t, "up", "--accept=postpone", "wc")
	if got := runCLI(t, "st", "wc"); strings.Contains(got, "!") || !strings.Contains(got, "local dir replace, incoming dir delete or move") {
		t.Error(got)
	}
}

func TestResolveReplacedDirectoryFollowsMove(t *testing.T) {
	f := newMergeFixture(t, map[string]string{"d/f": "1\n"})
	runCLI(t, "co", f.u, "other")
	runCLI(t, "mv", "wc/trunk/d/f", "wc/trunk/e")
	runCLI(t, "rm", "wc/trunk/d")
	runCLI(t, "mkdir", "wc/trunk/d")
	f.write("other/trunk/d/f", "1\n2\n")
	runCLI(t, "ci", "-mx", "other")
	runCLI(t, "up", "--accept=postpone", "wc")
	runCLI(t, "resolve", "--accept=mine-conflict", "wc/trunk/d")
	if got := runCLI(t, "st", "wc"); !strings.Contains(got, "local file moved away, incoming file edit") {
		t.Error(got)
	}
	runCLI(t, "resolve", "-R", "--accept=mine-conflict", "wc")
	f.text("wc/trunk/e", "1\n2\n")
}

func TestResolveDeletedDirectoryWithMove(t *testing.T) {
	setup := func(t *testing.T) mergeFixture {
		f := newMergeFixture(t, map[string]string{"d/f": "1\n"})
		runCLI(t, "co", f.u, "other")
		runCLI(t, "mv", "wc/trunk/d/f", "wc/trunk/e")
		runCLI(t, "rm", "wc/trunk/d")
		f.write("other/trunk/d/f", "1\n2\n")
		runCLI(t, "ci", "-mx", "other")
		runCLI(t, "up", "--accept=postpone", "wc")
		return f
	}
	t.Run("working breaks the move", func(t *testing.T) {
		f := setup(t)
		if got := runCLI(t, "resolve", "--accept=working", "wc/trunk/d"); !strings.Contains(got, "Breaking move with source path") {
			t.Error(got)
		}
		if got := runCLI(t, "st", "wc"); strings.Contains(got, "moved") {
			t.Error(got)
		}
		f.text("wc/trunk/e", "1\n")
	})
	t.Run("recursive mine-conflict updates the move", func(t *testing.T) {
		f := setup(t)
		runCLI(t, "resolve", "-R", "--accept=mine-conflict", "wc")
		if got := runCLI(t, "st", "wc"); !strings.Contains(got, "moved to") || strings.Contains(got, "conflict") {
			t.Error(got)
		}
		f.text("wc/trunk/e", "1\n2\n")
	})
}
