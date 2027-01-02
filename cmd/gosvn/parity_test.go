package main

import (
	"bytes"
	"context"
	"encoding/xml"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
)

func TestParityDepthAndChanges(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ command, flag, depth string }{
		{"st", "-N", "immediates"}, {"co", "-N", "files"}, {"add", "--non-recursive", "empty"}, {"ci", "-N", "empty"}, {"revert", "-R", "infinity"}, {"pg", "--recursive", "infinity"},
	} {
		_, args, err := parseGlobalOptions([]string{tc.command, tc.flag})
		if err != nil || len(args) < 2 || args[1] != "--depth="+tc.depth {
			t.Errorf("%v -> %v %v", tc, args, err)
		}
	}
	ranges, err := parseChangeRanges([]string{"r2-4,7-r6 -r9"})
	if err != nil || len(ranges) != 3 {
		t.Fatalf("%v: %v", ranges, err)
	}
	for i, want := range [][2]int64{{1, 4}, {7, 5}, {9, 8}} {
		if int64(ranges[i].Start.Number) != want[0] || int64(ranges[i].End.Number) != want[1] {
			t.Errorf("%d: %v", i, ranges[i])
		}
	}
	for _, v := range []string{"-2-4", "0-3", "3-0", "--1", "-9223372036854775808"} {
		if _, err := parseChangeRanges([]string{v}); err == nil {
			t.Errorf("accepted %q", v)
		}
	}
}

func TestParityValidation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		args []string
		code string
	}{
		{[]string{"pg", "--revprop", "svn:log"}, "E205000"},
		{[]string{"pl", "--revprop", "-rBASE"}, "E205000"},
		{[]string{"ps", "--revprop", "-r1", "bad name", "value"}, "E195011"},
		{[]string{"ps", "--revprop", "-r1", "svn:author", "a\nb"}, "E195010"},
		{[]string{"pd", "--revprop", "-r1", "x", "a", "b"}, "E205000"},
		{[]string{"ps", "--revprop", "-rHEAD", "x", "value", "a@1"}, "E200009"},
		{[]string{"pd", "--revprop", "-r1", "x", "a@HEAD"}, "E200009"},
		{[]string{"merge", "--reintegrate", "-c2", "a"}, "E205000"},
		{[]string{"diff", "--new", "a"}, "E205000"},
	} {
		var stderr bytes.Buffer
		if run(context.Background(), tc.args, strings.NewReader(""), &bytes.Buffer{}, &stderr) == 0 || !strings.Contains(stderr.String(), tc.code) {
			t.Errorf("%v: %q", tc.args, stderr.String())
		}
	}
}

func TestParityBranches(t *testing.T) {
	t.Parallel()
	repo, err := repos.Create(context.Background(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	trunk, branch := repo.URL()+"/trunk", repo.URL()+"/branch"
	runCLI(t, "mkdir", "-m", "seed", trunk)
	runCLI(t, "copy", "-m", "copy", trunk, branch)
	runCLI(t, "mkdir", "-m", "new", branch+"/new")
	dir := filepath.Join(t.TempDir(), "wc")
	runCLI(t, "co", trunk, dir)
	if got := runCLI(t, "log", "-c3", branch); !strings.Contains(got, "r3 |") || strings.Contains(got, "r2 |") {
		t.Fatal(got)
	}
	if got := runCLI(t, "diff", "--summarize", "-c3", branch); !strings.Contains(got, "new") {
		t.Fatal(got)
	}
	if got := runCLI(t, "diff", "--summarize", "--old", branch+"@2", "--new", branch+"@3"); !strings.Contains(got, "new") {
		t.Fatal(got)
	}
	if got := runCLI(t, "mergeinfo", "--show-revs", "eligible", "-r3", branch, dir); got != "r3\n" {
		t.Fatal(got)
	}
	runCLI(t, "merge", "--reintegrate", "--dry-run", branch, dir)
	if _, err := os.Stat(filepath.Join(dir, "new")); !os.IsNotExist(err) {
		t.Fatalf("dry run changed working tree: %v", err)
	}
	runCLI(t, "switch", branch, dir)
	if got := runCLI(t, "info", "--show-item=url", "--no-newline", dir); got != branch {
		t.Fatal(got)
	}
}

func TestRevpropLiteralTarget(t *testing.T) {
	t.Parallel()
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo@1"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	dir := repo.URL() + "/dir"
	runCLI(t, "mkdir", "-mseed", dir)
	runCLI(t, "rm", "-mremoved", dir)
	if got := runCLI(t, "pg", "--revprop", "-r1", "svn:log", dir+"@1"); got != "seed\n" {
		t.Fatal(got)
	}
	if got := runCLI(t, "pg", "--revprop", "-r1", "-R", "--no-newline", "svn:log", repo.URL()); got != "seed" {
		t.Fatalf("raw revision property: %q", got)
	}
	if got := runCLI(t, "pl", "--revprop", "-v", "-rHEAD", repo.URL()); !strings.Contains(got, "removed") {
		t.Fatal(got)
	}
	if runtime.GOOS != "windows" {
		runCLI(t, "pe", "--editor-cmd", "true", "--revprop", "-rHEAD", "svn:log", repo.URL())
	}
}

func TestNodePropertyPegs(t *testing.T) {
	t.Parallel()
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	url := repo.URL() + "/a"
	runCLI(t, "mkdir", "-mseed", url, url+"@1@", url+"@@")
	wc := filepath.Join(t.TempDir(), "wc")
	runCLI(t, "co", repo.URL(), wc)
	a := filepath.Join(wc, "a")
	for _, args := range [][]string{
		{"ps", "test", "value", a, a + "@1"},
		{"pd", "test", a + "@HEAD"},
		{"pe", "test", url + "%401"},
	} {
		var stderr bytes.Buffer
		if run(t.Context(), args, nil, &bytes.Buffer{}, &stderr) == 0 || !strings.Contains(stderr.String(), "E200009") {
			t.Errorf("%v: %s", args, stderr.String())
		}
	}
	if got := runCLI(t, "pl", a); got != "" {
		t.Fatalf("invalid later target caused a partial write: %s", got)
	}
	for _, target := range []string{a + "@", a + "@1@", a + "@@"} {
		runCLI(t, "ps", "test", "value@1", target)
		if got := runCLI(t, "pg", "test", target); got != "value@1\n" {
			t.Fatal(got)
		}
		runCLI(t, "pd", "test", target)
		if got := runCLI(t, "pl", target); got != "" {
			t.Fatal(got)
		}
	}
	if runtime.GOOS != "windows" {
		for _, target := range []string{a + "@1", url + "@1"} {
			if got := runCLI(t, "pe", "--editor-cmd", "true", "test", target+"@"); got != "No changes to property 'test' on '"+target+"'\n" {
				t.Fatal(got)
			}
		}
	}
}

func TestParityPropertyDepth(t *testing.T) {
	t.Parallel()
	repo, err := repos.Create(context.Background(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	url := repo.URL() + "/a"
	runCLI(t, "mkdir", "-m", "seed", "--parents", url+"/b/c")
	dir := filepath.Join(t.TempDir(), "wc")
	runCLI(t, "co", url, dir)
	runCLI(t, "ps", "-R", "test", "before", dir)
	runCLI(t, "ps", "--depth=immediates", "test", "after", dir)
	if value := runCLI(t, "pg", "--no-newline", "--depth=empty", "test", dir); value != "after" {
		t.Fatalf("raw node property: %q", value)
	}
	got := runCLI(t, "pg", "-R", "test", dir)
	if strings.Count(got, " - after\n") != 2 || strings.Count(got, " - before\n") != 1 {
		t.Fatal(got)
	}
	runCLI(t, "pd", "-R", "test", dir)
	if got := runCLI(t, "pl", "-R", dir); got != "" {
		t.Fatal(got)
	}
	runCLI(t, "switch", "--relocate", url, url, dir)
}

func TestParityOptions(t *testing.T) {
	repo, err := repos.Create(context.Background(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	root := repo.URL()
	a, b := root+"/a", root+"/b"
	runCLI(t, "mkdir", "-m", "seed", a, b)
	working := filepath.Join(t.TempDir(), "wc")
	runCLI(t, "co", a, working)
	for name, args := range map[string][]string{
		"revprop":      {"pg", "--revprop", "-r1", "svn:log", root},
		"recursive":    {"revert", "-R", working},
		"nonrecursive": {"st", "-N", working},
		"depth":        {"st", "--depth", "files", working},
		"change":       {"log", "-c1", a},
		"diff":         {"diff", "--old", a + "@1", "--new", b + "@1"},
		"mergeinfo":    {"mergeinfo", "--show-revs", "merged", a, b},
		"relocate":     {"relocate", a, working},
		"mixed":        {"merge", "--allow-mixed-revisions", "--dry-run", "-r1:1", a, working},
	} {
		t.Run(name, func(t *testing.T) {
			got := runCLI(t, args...)
			if name == "revprop" && got != "seed\n" {
				t.Fatal(got)
			}
		})
	}
	t.Run("item", func(t *testing.T) {
		if got := runCLI(t, "info", "--show-item", "revision", "--no-newline", working); got != "1" {
			t.Fatal(got)
		}
	})
	t.Run("with", func(t *testing.T) {
		runCLI(t, "mkdir", "--with-revprop", "test=x=y", "-m", "test", root+"/c")
		if got := runCLI(t, "pg", "--revprop", "-rHEAD", "test", root); got != "x=y\n" {
			t.Fatal(got)
		}
	})
	t.Run("propedit", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip()
		}
		runCLI(t, "pe", "--editor-cmd", "true", "test", working)
	})
	t.Run("editAndHooks", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip()
		}
		var stderr bytes.Buffer
		args := []string{"--non-interactive", "ps", "--revprop", "-r1", "test", "foo", root}
		if run(context.Background(), args, nil, &bytes.Buffer{}, &stderr) == 0 || !strings.Contains(stderr.String(), "pre-revprop-change") {
			t.Fatal(stderr.String())
		}
		if err := os.WriteFile(filepath.Join(repo.Path(), "hooks", "pre-revprop-change"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		runCLI(t, args...)
		editor := filepath.Join(t.TempDir(), "editor")
		if err := os.WriteFile(editor, []byte("#!/bin/sh\nprintf bar > \"$1\"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("SVN_EDITOR", editor)
		runCLI(t, "pe", "--revprop", "-r1", "test", root)
		if got := runCLI(t, "pg", "--revprop", "-r1", "test", root); got != "bar\n" {
			t.Fatal(got)
		}
		runCLI(t, "pd", "--revprop", "-r1", "test", root)
		stderr.Reset()
		if run(context.Background(), []string{"--non-interactive", "pg", "--revprop", "-r1", "test", root}, nil, &bytes.Buffer{}, &stderr) == 0 || !strings.Contains(stderr.String(), "E200017") {
			t.Fatal(stderr.String())
		}
		if got := runCLI(t, "pl", "--revprop", "-r1", root); strings.Contains(got, "test") {
			t.Fatal(got)
		}
		runCLI(t, "pe", "test", working)
		if got := runCLI(t, "pg", "test", working); got != "bar\n" {
			t.Fatal(got)
		}
		runCLI(t, "pe", "-m", "edit", "test", a)
		if got := runCLI(t, "pg", "test", a); got != "bar\n" {
			t.Fatal(got)
		}
	})
	t.Run("switch", func(t *testing.T) {
		var stderr bytes.Buffer
		if run(context.Background(), []string{"switch", b, working}, nil, &bytes.Buffer{}, &stderr) == 0 || !strings.Contains(stderr.String(), "E195012") {
			t.Errorf("error %q", stderr.String())
		}
		runCLI(t, "switch", "--ignore-ancestry", b, working)
	})
}

func TestPropertyReadOptions(t *testing.T) {
	t.Parallel()
	const (
		single    = "--no-newline is only available for single-target, non-recursive propget operations"
		inherited = "--show-inherited-props can't be used with --revprop"
	)
	get := "E205000: Try '" + programName() + " help propget' for more information\ngosvn: E205000: "
	list := "E205000: Try '" + programName() + " help proplist' for more information\ngosvn: E205000: "
	for _, tc := range []struct{ args, out, diagnostic string }{
		{"pg p --strict a b", "", get + single},
		{"pg p --no-newline --depth files a", "", get + single},
		{"pg p --no-newline --show-inherited-props a", "", get + single},
		{"pg p --xml --no-newline -R", xml.Header + "<properties>\n", get + single},
		{"pg p --revprop --no-newline -r1 a b", "", get + "Wrong number of targets specified"},
		{"pg p --revprop --show-inherited-props", "", get + inherited},
		{"pl --revprop --show-inherited-props", "", list + inherited},
		{"pg --revprop --show-inherited-props -v bad!", "", "E205002: --verbose cannot be used with --revprop or --no-newline or --xml"},
		{"pg --no-newline --xml -r1:2 p a b", "", "E195008: Revision range is not allowed"},
	} {
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), strings.Fields(tc.args), nil, &stdout, &stderr)
		if code != 1 || stdout.String() != tc.out || stderr.String() != "gosvn: "+tc.diagnostic+"\n" {
			t.Errorf("%s: exit %d, stdout %q, stderr %q, want %q and %q", tc.args, code, stdout.String(), stderr.String(), tc.out, tc.diagnostic)
		}
	}
}
