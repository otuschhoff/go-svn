package main

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
	"github.com/otuschhoff/go-svn/wc"
)

func TestPartialWCCopy(t *testing.T) {
	t.Chdir(t.TempDir())
	r, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	runCLI(t, "co", r.URL(), "wc")
	runCLI(t, "mkdir", "wc/d", "wc/d/e", "wc/d/f")
	runCLI(t, "ci", "-mseed", "wc")
	runCLI(t, "up", "wc")
	runCLI(t, "ps", "p", "value", "wc/d/e")
	db, err := sql.Open("sqlite", filepath.Join("wc", ".svn", "wc.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("UPDATE nodes SET presence='incomplete' WHERE local_relpath IN ('d/e','d/f')"); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	if got := filepath.ToSlash(runCLI(t, "ci", "-mprop", "wc")); !strings.Contains(got, "wc/d/e") || strings.Contains(got, "wc/d/f") {
		t.Fatal(got)
	}
	var out bytes.Buffer
	if run(t.Context(), []string{"cp", "wc/d", "wc/c"}, strings.NewReader(""), &out, &out) == 0 || !strings.Contains(out.String(), "E155035") {
		t.Fatal(out.String())
	}
	if got := runCLI(t, "st", "wc"); !strings.Contains(filepath.ToSlash(got), "wc/c/e") {
		t.Fatal(got)
	}
	runCLI(t, "ci", "-mcopy", "wc")
	if got := runCLI(t, "up", "wc"); !strings.Contains(filepath.ToSlash(got), "wc/c/e") {
		t.Fatal(got)
	}
}

func TestCleanupMissingTarget(t *testing.T) {
	t.Chdir(t.TempDir())
	r, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	runCLI(t, "co", r.URL(), "wc")
	var out bytes.Buffer
	if run(t.Context(), []string{"cleanup", "wc/missing"}, strings.NewReader(""), &out, &out) == 0 || !strings.Contains(out.String(), "is not a working copy directory") {
		t.Fatal(out.String())
	}
}

func TestRemoteExternalOverlap(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	inDir := func(rel string) string { return filepath.Join(dir, filepath.FromSlash(rel)) }
	create := func() string {
		r, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return r.URL()
	}
	url, other := create(), create()
	runCLI(t, "mkdir", other+"/e", "-mext")
	runCLI(t, "co", url, inDir("w"))
	runCLI(t, "ps", "svn:externals", other+" x", inDir("w"))
	runCLI(t, "ci", "-mext", inDir("w"))
	runCLI(t, "pd", "svn:externals", inDir("w"))
	runCLI(t, "mkdir", inDir("w/x"), inDir("w/x/e"))
	runCLI(t, "ci", "-mtree", inDir("w"))
	runCLI(t, "up", inDir("w"))
	runCLI(t, "up", "-r1", inDir("w"))
	if got := filepath.ToSlash(runCLI(t, "st", "-uvq", inDir("w"))); strings.Count(got, "w/x/e") != 2 {
		t.Fatal(got)
	}
}

func TestSubtreeSyncGap(t *testing.T) {
	t.Parallel()
	w := filepath.Join(t.TempDir(), "w")
	r, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	runCLI(t, "co", r.URL(), w)
	runCLI(t, "mkdir", filepath.Join(w, "a"), filepath.Join(w, "a", "d"), filepath.Join(w, "a", "e"))
	runCLI(t, "ci", "-mseed", w)
	runCLI(t, "cp", r.URL()+"/a", r.URL()+"/b", "-mbranch")
	runCLI(t, "up", w)
	for _, p := range []string{"a/d/x", "a/e/y", "a/d/z", "b/n"} {
		runCLI(t, "mkdir", filepath.Join(w, filepath.FromSlash(p)))
		runCLI(t, "ci", "-medit", w)
		runCLI(t, "up", w)
	}
	runCLI(t, "merge", "^/a/d", filepath.Join(w, "b", "d"))
	runCLI(t, "ci", "-msync", w)
	runCLI(t, "up", w)
	var out bytes.Buffer
	if run(t.Context(), []string{"merge", "^/b", filepath.Join(w, "a")}, strings.NewReader(""), &out, &out) == 0 || !strings.Contains(out.String(), "Missing ranges: /a:4") {
		t.Fatal(out.String())
	}
}

func TestMergeDeleteReplacement(t *testing.T) {
	t.Chdir(t.TempDir())
	r, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	runCLI(t, "co", r.URL(), "w")
	runCLI(t, "mkdir", "w/a", "w/a/d")
	runCLI(t, "ci", "-mseed", "w")
	runCLI(t, "cp", r.URL()+"/a", r.URL()+"/b", "-mbranch")
	runCLI(t, "up", "w")
	runCLI(t, "rm", "w/b/d")
	if err := os.WriteFile("w/b/d", []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCLI(t, "add", "w/b/d")
	runCLI(t, "ci", "-mreplace", "w")
	runCLI(t, "up", "w")
	runCLI(t, "rm", "w/a/d")
	got := runCLI(t, "merge", r.URL()+"/a", r.URL()+"/b", "w/a")
	if !strings.Contains(filepath.ToSlash(got), "A    w/a/d") {
		t.Fatal(got)
	}
	if got := runCLI(t, "info", "w/a/d"); !strings.Contains(got, "Tree conflict:") {
		t.Fatal(got)
	}
}

func TestReplayMovedObstructions(t *testing.T) {
	t.Chdir(t.TempDir())
	r, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	runCLI(t, "co", r.URL(), "w")
	runCLI(t, "mkdir", "w/a", "w/a/d")
	runCLI(t, "ci", "-mseed", "w")
	runCLI(t, "rm", "w/a/d")
	runCLI(t, "mkdir", "w/a/e")
	runCLI(t, "ps", "p", "incoming", "w/a")
	runCLI(t, "ci", "-mchange", "w")
	runCLI(t, "up", "-r1", "w")
	runCLI(t, "mv", "w/a", "w/b")
	runCLI(t, "up", "w")
	runCLI(t, "ps", "p", "local", "w/b", "w/b/d")
	runCLI(t, "mkdir", "w/b/e")
	got := runCLI(t, "resolve", "--accept=mine-conflict", "w/a")
	if !strings.Contains(got, "Updated to revision 2.") {
		t.Error(got)
	}
	for _, p := range []string{"w/b/d", "w/b/e"} {
		if got := runCLI(t, "info", p); !strings.Contains(got, "Tree conflict:") {
			t.Error(got)
		}
	}
}

func TestInteractiveIncomingMove(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	inDir := func(rel string) string { return filepath.Join(dir, filepath.FromSlash(rel)) }
	r, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	runCLI(t, "co", r.URL(), inDir("w"))
	runCLI(t, "mkdir", inDir("w/a"), inDir("w/a/d"))
	write := func(name, text string) {
		if err := os.WriteFile(name, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(inDir("w/a/d/f"), "before")
	runCLI(t, "add", inDir("w/a/d/f"))
	runCLI(t, "ci", "-mseed", inDir("w"))
	runCLI(t, "cp", r.URL()+"/a", r.URL()+"/b", "-mbranch")
	runCLI(t, "up", inDir("w"))
	runCLI(t, "mv", inDir("w/a/d"), inDir("w/a/e"))
	runCLI(t, "ci", "-mmove", inDir("w"))
	write(inDir("w/a/e/f"), "after")
	runCLI(t, "ci", "-medit", inDir("w"))
	runCLI(t, "up", inDir("w"))
	var out bytes.Buffer
	if run(t.Context(), []string{"merge", "--force-interactive", "-c4", "^/a", inDir("w/b")}, strings.NewReader(""), &out, &out) != 0 {
		t.Fatal(out.String())
	}
	if data, err := os.ReadFile(inDir("w/b/d/f")); err != nil || string(data) != "after" {
		t.Fatal(string(data), err, out.String())
	}
}

func TestWorkingCopyVersions(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	inDir := func(rel string) string { return filepath.Join(dir, filepath.FromSlash(rel)) }
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	url := repo.URL()
	runCLI(t, "co", url, inDir("src"))
	write := func(t *testing.T, name, value string) {
		t.Helper()
		if err := os.WriteFile(name, []byte(value), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(t, inDir("src/f"), "one\n")
	runCLI(t, "add", inDir("src/f"))
	runCLI(t, "ci", inDir("src"), "-m", "one")
	write(t, inDir("src/f"), "two\n")
	runCLI(t, "ci", inDir("src"), "-m", "two")
	item := func(t *testing.T, path, key, want string) {
		t.Helper()
		if got := strings.TrimSpace(runCLI(t, "info", "--show-item", key, path)); got != want {
			t.Fatalf("%s: got %q, want %q", key, got, want)
		}
	}
	t.Run("upgrade", func(t *testing.T) {
		item(t, inDir("src"), "wc-format", "31")
		runCLI(t, "upgrade", inDir("src"), "--config-option=config:working-copy:compatible-version=1.15")
		runCLI(t, "upgrade", inDir("src"))
		item(t, inDir("src"), "wc-format", "32")
		item(t, inDir("src"), "wc-compatible-version", "1.15")
		item(t, inDir("src"), "store-pristine", "yes")
		var stderr bytes.Buffer
		if code := run(t.Context(), []string{"upgrade", inDir("src"), "--compatible-version=1.8"}, strings.NewReader(""), &bytes.Buffer{}, &stderr); code == 0 || !strings.Contains(stderr.String(), "E155021") {
			t.Fatalf("downgrade: %s", stderr.String())
		}
		item(t, inDir("src"), "wc-format", "32")
	})
	t.Run("optional", func(t *testing.T) {
		runCLI(t, "co", url, inDir("opt"), "--store-pristine=no", "-r1")
		item(t, inDir("opt"), "store-pristine", "no")
		item(t, inDir("opt"), "wc-format", "32")
		empty := func() {
			t.Helper()
			if paths, err := filepath.Glob(inDir("opt/.svn/pristine/*/*.svn-base")); err != nil || len(paths) != 0 {
				t.Fatalf("pristine files: %v (%v)", paths, err)
			}
		}
		empty()
		runCLI(t, "up", inDir("opt"))
		empty()
		write(t, inDir("opt/f"), "local\n")
		if diff := runCLI(t, "diff", inDir("opt/f")); !strings.Contains(diff, "-two\n+local") {
			t.Fatal(diff)
		}
		runCLI(t, "revert", inDir("opt/f"))
		if data, _ := os.ReadFile(inDir("opt/f")); string(data) != "two\n" {
			t.Fatalf("reverted to %q", data)
		}
		empty()
	})
}

func TestTargetPreflight(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"add", "@tau"}, "just a peg"},
		{[]string{"mkdir", "a@x"}, "peg revision is not allowed"},
		{[]string{"rm", "iota", "^/"}, "Cannot mix"},
		{[]string{"commit", "file:///"}, "not a local path"},
		{[]string{"copy", "^/", "a", "b"}, "copy sources"},
		{[]string{"add", "a\tb"}, "Invalid control"},
		{[]string{"mkdir", "--with-revprop", "svn:author=x", "a"}, "Standard properties"},
	} {
		var stderr bytes.Buffer
		if _, _, err := parseGlobalOptions(tc.args); err != nil {
			reportRunError(&stderr, err)
		}
		if !strings.Contains(stderr.String(), tc.want) {
			t.Errorf("%q: %q", tc.args, &stderr)
		}
	}
	_, args, err := parseGlobalOptions([]string{"remove", "@/@@", "f@"})
	if err != nil || strings.Join(args, " ") != "remove @/@ f" {
		t.Fatalf("%q: %v", args, err)
	}
}

func TestLogMessagePresence(t *testing.T) {
	t.Parallel()
	entry := &svn.LogEntry{RevProps: svn.Props{}}
	if makeLogXMLEntry(entry, false, false).Message != nil {
		t.Fatal("absent message emitted")
	}
	entry.RevProps["svn:log"] = []byte{}
	if makeLogXMLEntry(entry, false, false).Message == nil {
		t.Fatal("empty message omitted")
	}
}

func TestDisplayNotifications(t *testing.T) {
	t.Parallel()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	cmd := command{stdout: &out}
	for _, path := range []string{cwd, filepath.Join(cwd, "a"), cwd + "-other", "https://host/a%20b"} {
		cmd.notify(notify.Notify{Action: notify.ActionUpdateAdd, Path: path})
	}
	cmd.notify(notify.Notify{Action: notify.ActionLocked, Path: cwd, Lock: &svn.Lock{Owner: "alice"}})
	if got, want := out.String(), "A    .\nA    a\nA    "+cwd+"-other\nA    https://host/a%20b\n'.' locked by user 'alice'.\n"; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestDisplayWCPaths(t *testing.T) {
	t.Chdir(t.TempDir())
	repo, err := repos.Create(context.Background(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	runCLI(t, "mkdir", repo.URL()+"/dir", "-mseed")
	if got := runCLI(t, "co", repo.URL(), "wc"); !strings.Contains(got, "A    "+filepath.Join("wc", "dir")+"\n") {
		t.Fatal(got)
	}
	t.Chdir("wc")
	if got := runCLI(t, "mkdir", "--", "-new"); got != "A         -new\n" {
		t.Fatal(got)
	}
	if got := runCLI(t, "st"); !strings.Contains(got, "A       -new\n") {
		t.Fatal(got)
	}
	if got := runCLI(t, "st", ".", "--xml"); !strings.Contains(got, "<entry\n   path=\"-new\">") {
		t.Fatal(got)
	}
}

func TestRepositoryTargetsAndMoves(t *testing.T) {
	t.Chdir(t.TempDir())
	create := func(name string) string {
		r, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), name), repos.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return r.URL()
	}
	reject := func(code string, args ...string) {
		t.Helper()
		var out bytes.Buffer
		if run(t.Context(), append(args, "--non-interactive"), strings.NewReader(""), &out, &out) == 0 || !strings.Contains(out.String(), code) {
			t.Errorf("%v: %s", args, out.String())
		}
	}
	a, b := create("a"), create("b")
	t.Run("remote", func(t *testing.T) {
		reject("E170000", "rm", "-mroot", a)
		runCLI(t, "mkdir", "-mone", a+"/C# hi")
		if !strings.Contains(runCLI(t, "ls", a), "C# hi") {
			t.Error("truncated URL")
		}
		runCLI(t, "mkdir", "-mtwo", b+"/B")
		if got := runCLI(t, "rm", "-mboth", a+"/C# hi", b+"/B"); strings.Count(got, "Committed revision") != 2 {
			t.Error(got)
		}
	})
	runCLI(t, "co", b, "wc")
	if err := os.MkdirAll("wc/d/child", 0o755); err != nil {
		t.Fatal(err)
	}
	runCLI(t, "mkdir", "--parents", "wc/d")
	if got := runCLI(t, "st", "wc"); !strings.Contains(got, "?       "+filepath.FromSlash("wc/d/child")) {
		t.Error(got)
	}
	runCLI(t, "mkdir", "wc/sub")
	if err := os.WriteFile("wc/file", []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCLI(t, "add", "wc/file")
	runCLI(t, "ci", "-mseed", "wc")
	runCLI(t, "up", "wc")
	t.Run("history", func(t *testing.T) {
		runCLI(t, "co", b, "old")
		runCLI(t, "rm", "-mdel", b+"/file")
		runCLI(t, "mkdir", "-mreplace", b+"/file")
		reject("E195012", "cat", "-rHEAD", "old/file")
	})
	t.Run("nested", func(t *testing.T) {
		runCLI(t, "mv", "wc/file", "wc/d/f")
		runCLI(t, "mv", "wc/d", "wc/sub/d")
		runCLI(t, "mv", "wc/sub/d/f", "wc/f")
		reject("E200009", "ci", "-mpartial", "wc/f")
	})
}

func TestImplicitFileMergeAndPegExport(t *testing.T) {
	t.Chdir(t.TempDir())
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	u := repo.URL()
	runCLI(t, "co", u, "wc")
	t.Chdir("wc")
	runCLI(t, "mkdir", "a", "b")
	for p, v := range map[string]string{"f": "old", "a/f": "old", "b/f": "new"} {
		if err := os.WriteFile(p, []byte(v), 0o644); err != nil {
			t.Fatal(err)
		}
		runCLI(t, "add", p)
	}
	runCLI(t, "ci", "-mseed")
	runCLI(t, "up")
	t.Run("merge", func(t *testing.T) {
		runCLI(t, "merge", u+"/a/f", u+"/b/f")
		if data, err := os.ReadFile("f"); err != nil || string(data) != "new" {
			t.Fatalf("f=%q %v", data, err)
		}
	})
	runCLI(t, "rm", "-mgone", u+"/a")
	runCLI(t, "export", u+"/a@1", "old")
}

func TestMergeinfoRenamedSource(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	inDir := func(rel string) string { return filepath.Join(dir, filepath.FromSlash(rel)) }
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	u := repo.URL()
	runCLI(t, "mkdir", "-mseed", u+"/src")
	runCLI(t, "cp", "-mbranch", u+"/src", u+"/branch")
	runCLI(t, "mkdir", "-mchange", u+"/src/d")
	runCLI(t, "mv", "-mrename", u+"/src", u+"/new")
	if got := runCLI(t, "mergeinfo", "-R", "--show-revs", "eligible", u+"/new", u+"/branch"); got != "r3\n" {
		t.Error(got)
	}
	runCLI(t, "co", u+"/branch", inDir("wc"))
	runCLI(t, "ps", "svn:mergeinfo", "/src:3", inDir("wc"))
	if got := runCLI(t, "mergeinfo", "--show-revs", "merged", u+"/new", inDir("wc")); got != "r3\n" {
		t.Error(got)
	}
}

func TestMergeinfoDeltas(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	inDir := func(rel string) string { return filepath.Join(dir, filepath.FromSlash(rel)) }
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	u := repo.URL()
	runCLI(t, "co", u, inDir("wc"))
	runCLI(t, "mkdir", inDir("wc/src"), inDir("wc/dst"), inDir("wc/src/sub"), inDir("wc/dst/sub"))
	runCLI(t, "ps", "svn:mergeinfo", "/other:1", inDir("wc/src/sub"))
	runCLI(t, "ci", "-mseed", inDir("wc"))
	runCLI(t, "ps", "svn:mergeinfo", "/other:1-2", inDir("wc/src/sub"))
	runCLI(t, "ci", "-mchange", inDir("wc"))
	runCLI(t, "up", inDir("wc"))
	runCLI(t, "merge", "-c2", u+"/src", inDir("wc/dst"))
	if out := runCLI(t, "pg", "svn:mergeinfo", inDir("wc/dst/sub")); !strings.Contains(out, "/other:2\n") {
		t.Error(out)
	}
	runCLI(t, "revert", "-R", inDir("wc/dst"))
	runCLI(t, "ps", "svn:mergeinfo", "/src:1-2", inDir("wc/dst"))
	runCLI(t, "merge", "--record-only", "-c2", u+"/src/sub", inDir("wc/dst/sub"))
	if out := runCLI(t, "pg", "svn:mergeinfo", inDir("wc/dst/sub")); !strings.Contains(out, "/src/sub:2") {
		t.Error(out)
	}
}

func TestMergeChangedEOL(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	inDir := func(rel string) string { return filepath.Join(dir, filepath.FromSlash(rel)) }
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	runCLI(t, "co", repo.URL(), inDir("wc"))
	if err := os.WriteFile(inDir("wc/f"), []byte("original\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCLI(t, "add", inDir("wc/f"))
	runCLI(t, "ci", "-mseed", inDir("wc"))
	runCLI(t, "co", repo.URL(), inDir("other"))
	runCLI(t, "ps", "svn:eol-style", "CRLF", inDir("wc/f"))
	runCLI(t, "ci", "-meol", inDir("wc"))
	if err := os.WriteFile(inDir("other/f"), []byte("original\nlocal\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCLI(t, "merge", "-c2", repo.URL(), inDir("other"))
	if data, err := os.ReadFile(inDir("other/f")); err != nil || string(data) != "original\r\nlocal\r\n" {
		t.Fatalf("%q %v", data, err)
	}
}

func TestFileExternalRefresh(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	inDir := func(rel string) string { return filepath.Join(dir, filepath.FromSlash(rel)) }
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	runCLI(t, "co", repo.URL(), inDir("wc"))
	for _, p := range []string{"a", "b"} {
		if err := os.WriteFile(inDir("wc/"+p), []byte(p+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runCLI(t, "add", inDir("wc/"+p))
	}
	runCLI(t, "ps", "svn:externals", "^/a x", inDir("wc"))
	runCLI(t, "ci", "-mseed", inDir("wc"))
	runCLI(t, "up", inDir("wc"))
	if err := os.WriteFile(inDir("wc/x"), []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCLI(t, "mkdir", "-mnext", repo.URL()+"/d")
	runCLI(t, "up", inDir("wc"))
	if data, err := os.ReadFile(inDir("wc/x")); err != nil || string(data) != "mine\n" {
		t.Fatalf("edited %q %v", data, err)
	}
	runCLI(t, "ps", "svn:externals", "^/b x", inDir("wc"))
	runCLI(t, "ci", "-mswitch", inDir("wc"))
	if out := runCLI(t, "up", inDir("wc")); !strings.Contains(out, "C    "+filepath.Join(inDir("wc"), "x")) {
		t.Error(out)
	}
	if out := runCLI(t, "info", inDir("wc/x")); !strings.Contains(out, "incoming file edit upon switch") || !strings.Contains(out, "^/a@2") || !strings.Contains(out, "^/b@3") {
		t.Error(out)
	}
}

func TestNestedExternalCommit(t *testing.T) {
	t.Chdir(t.TempDir())
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	runCLI(t, "co", repo.URL(), "wc")
	runCLI(t, "mkdir", "wc/a", "wc/b", "wc/c")
	runCLI(t, "ps", "svn:externals", "^/b x", "wc/a")
	runCLI(t, "ps", "svn:externals", "^/c y", "wc/b")
	runCLI(t, "ci", "-mseed", "wc")
	runCLI(t, "up", "wc")
	for _, p := range []string{"wc/a", "wc/a/x", "wc/a/x/y"} {
		runCLI(t, "ps", "custom", "test", p)
	}
	runCLI(t, "ci", "--include-externals", "-mexternal", "wc")
	for _, p := range []string{"a", "b", "c"} {
		if v := runCLI(t, "pg", "-r2", "custom", repo.URL()+"/"+p); strings.TrimSpace(v) != "test" {
			t.Errorf("%s: %q", p, v)
		}
	}
}

func TestCheckoutAndDiffEdges(t *testing.T) {
	t.Chdir(t.TempDir())
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	url := repo.URL()
	runCLI(t, "co", url, "wc")
	runCLI(t, "mkdir", "wc/d")
	if err := os.WriteFile("wc/d/f", []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCLI(t, "add", "wc/d/f")
	runCLI(t, "ci", "-mseed", "wc")
	runCLI(t, "up", "wc")
	t.Run("crop", func(t *testing.T) {
		runCLI(t, "co", url, "crop")
		for _, p := range []string{"crop/d/f", "crop/untracked"} {
			if err := os.WriteFile(p, []byte("keep\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		runCLI(t, "up", "--set-depth=empty", "crop")
		for _, p := range []string{"crop/d/f", "crop/untracked"} {
			if b, err := os.ReadFile(p); err != nil || string(b) != "keep\n" { //nolint:gosec // the test names the file
				t.Fatalf("%q: %v", b, err)
			}
		}
	})
	t.Run("excluded", func(t *testing.T) {
		runCLI(t, "co", url, "sparse")
		runCLI(t, "up", "--set-depth=exclude", "sparse/d")
		var out bytes.Buffer
		if run(t.Context(), []string{"mkdir", "sparse/d"}, nil, &out, &out) == 0 || !strings.Contains(out.String(), "E150002: '") {
			t.Error(out.String())
		}
	})
	t.Run("nested-wc", func(t *testing.T) {
		runCLI(t, "co", "--depth=empty", url, "outer")
		runCLI(t, "co", url, "outer/d")
		runCLI(t, "up", "--set-depth=infinity", "outer")
		if got := runCLI(t, "revert", "-R", "outer"); !strings.Contains(got, "obstructing") {
			t.Error(got)
		}
	})
	t.Run("shadow", func(t *testing.T) {
		if err := os.MkdirAll("blocked/d", 0o755); err != nil {
			t.Fatal(err)
		}
		if got := runCLI(t, "co", url, "blocked"); !strings.Contains(got, "   A "+filepath.FromSlash("blocked/d/f")) {
			t.Error(got)
		}
	})
	t.Run("adopt", func(t *testing.T) {
		runCLI(t, "co", "-r0", url, "other")
		runCLI(t, "mkdir", "other/d")
		if got := runCLI(t, "co", url, "other", "--force"); !strings.Contains(got, "E    "+filepath.FromSlash("other/d")) {
			t.Error(got)
		}
	})
	t.Run("added", func(t *testing.T) { runCLI(t, "diff", "-c1", "wc/d/f"); runCLI(t, "diff", "-c-1", "wc/d/f") })
	t.Run("url", func(t *testing.T) { runCLI(t, "diff", "-rHEAD", url+"/d") })
	t.Run("summary", func(t *testing.T) {
		runCLI(t, "cp", "wc/d/f", "wc/d/g")
		if got := runCLI(t, "diff", "--summarize", "--old=wc/d/f@HEAD", "--new=wc/d/g"); !strings.Contains(got, filepath.FromSlash("wc/d/f")) {
			t.Error(got)
		}
	})
	t.Run("eol", func(t *testing.T) {
		runCLI(t, "ps", "svn:eol-style", "CRLF", "wc/d/f")
		if got := runCLI(t, "ci", "-meol", "wc/d/f"); !strings.Contains(got, "Transmitting file data") {
			t.Error(got)
		}
	})
	t.Run("percent", func(t *testing.T) { runCLI(t, "mkdir", "-mpct", url+"/C%"); runCLI(t, "info", url+"/C%") })
}

func TestLogControls(t *testing.T) {
	t.Parallel()
	entry := makeLogXMLEntry(&svn.LogEntry{Message: "ok\x15\x16\x11\n"}, false, false)
	if *entry.Message != "ok?\\021?\\022?\\017\n" {
		t.Error(*entry.Message)
	}
	var out bytes.Buffer
	missing, err := svnpath.DirentToFileURL(filepath.Join(t.TempDir(), "missing"))
	if err != nil {
		t.Fatal(err)
	}
	if run(t.Context(), []string{"log", missing}, nil, &out, &out) == 0 || !strings.Contains(out.String(), "E170013") {
		t.Error(out.String())
	}
}

func TestInterruptedUpdateAndAncestry(t *testing.T) {
	t.Chdir(t.TempDir())
	r, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	runCLI(t, "co", r.URL(), "wc")
	runCLI(t, "mkdir", "wc/d")
	write := func(p, s string) {
		if writeErr := os.WriteFile(p, []byte(s), 0o644); writeErr != nil {
			t.Fatal(writeErr)
		}
	}
	write("wc/d/f", "first\n")
	runCLI(t, "add", "wc/d/f")
	runCLI(t, "ps", "old", "yes", "wc/d")
	runCLI(t, "ci", "-mseed", "wc")
	runCLI(t, "up", "wc")
	runCLI(t, "co", r.URL(), "other")
	db, err := sql.Open("sqlite", filepath.Join("other", ".svn", "wc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	files, err := filepath.Glob("other/.svn/pristine/*/*.svn-base")
	if err != nil || len(files) != 1 {
		t.Fatalf("%v %v", files, err)
	}
	if chmodErr := os.Chmod(files[0], 0o600); chmodErr != nil {
		t.Fatal(chmodErr)
	}
	write(files[0], "corrupt\n")
	write("other/d/f", "local\n")
	var out bytes.Buffer
	if run(t.Context(), []string{"ci", "-mfail", "--non-interactive", "other"}, nil, &out, &out) == 0 || !strings.Contains(out.String(), "E155017") || !strings.Contains(out.String(), "Sending") || !strings.Contains(out.String(), "Transmitting file data .\n") {
		t.Error(out.String())
	}
	runCLI(t, "pd", "old", "wc/d")
	write("wc/d/f", "second\n")
	runCLI(t, "ci", "-msecond", "wc")
	out.Reset()
	if run(t.Context(), []string{"up", "other"}, nil, &out, &out) == 0 || !strings.Contains(out.String(), "E155017") {
		t.Fatal(out.String())
	}
	if got := runCLI(t, "st", "other"); strings.Count(got, "! ") != 2 {
		t.Error(got)
	}
	write(files[0], "first\n")
	write("other/d/f", "first\n")
	if _, err := db.Exec("UPDATE NODES SET revision=2,presence='incomplete' WHERE kind='dir'"); err != nil {
		t.Fatal(err)
	}
	if got := runCLI(t, "diff", "-rHEAD", "--notice-ancestry", "other"); !strings.Contains(got, "Added: old") {
		t.Error(got)
	}
	runCLI(t, "rm", "wc/d")
	runCLI(t, "mkdir", "wc/d")
	write("wc/d/f", "replacement\n")
	runCLI(t, "add", "wc/d/f")
	runCLI(t, "revert", "-R", "wc/d")
	runCLI(t, "rm", "wc/d")
	runCLI(t, "ci", "-mgone", "wc")
	runCLI(t, "up", "wc")
	runCLI(t, "mkdir", "wc/d")
	write("wc/d/f", "new\n")
	runCLI(t, "add", "wc/d/f")
	if got := runCLI(t, "diff", "-r1", "--notice-ancestry", "--show-copies-as-adds", "--no-diff-added", "--no-diff-deleted", "wc"); !strings.Contains(got, "(added)") || !strings.Contains(got, "(deleted)") {
		t.Error(got)
	}
	runCLI(t, "ci", "-mreplace", "wc")
	runCLI(t, "up", "wc")
	if got := runCLI(t, "diff", "-r1", "--notice-ancestry", "--show-copies-as-adds", "--no-diff-added", "--no-diff-deleted", "wc"); !strings.Contains(got, "(added)") || !strings.Contains(got, "(deleted)") {
		t.Error(got)
	}
}

func TestMoveRevisionGap(t *testing.T) {
	t.Chdir(t.TempDir())
	r, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	runCLI(t, "co", r.URL(), "wc")
	if err := os.WriteFile("wc/f", []byte("first\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCLI(t, "add", "wc/f")
	runCLI(t, "ci", "-mfirst", "wc")
	runCLI(t, "cp", "wc/f", "wc/copy")
	runCLI(t, "mv", "wc/f", "wc/moved")
	runCLI(t, "mkdir", "-munrelated", r.URL()+"/other")
	runCLI(t, "ci", "-mthird", "wc")
	if got := runCLI(t, "log", "-r2", "wc/moved"); got != strings.Repeat("-", 72)+"\n" {
		t.Error(got)
	}
	if got := runCLI(t, "log", "-v", "-r3", r.URL()); !strings.Contains(got, "/moved (from /f:2)") || !strings.Contains(got, "/copy (from /f:1)") {
		t.Error(got)
	}
	if got := runCLI(t, "log", "--diff", r.URL()+"/moved@3"); !strings.Contains(got, "Index: f\n") || strings.Contains(got, "Index: moved\n") {
		t.Error(got)
	}
	var out bytes.Buffer
	if run(t.Context(), []string{"log", "-r2", "wc/copy"}, nil, &out, &out) == 0 || !strings.Contains(out.String(), "E195012") {
		t.Error(out.String())
	}
}

func TestIncomingReplacementOverLocalReplacement(t *testing.T) {
	t.Chdir(t.TempDir())
	r, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	runCLI(t, "co", r.URL(), "wc")
	runCLI(t, "mkdir", "wc/d", "wc/d/old")
	runCLI(t, "ci", "-mseed", "wc")
	runCLI(t, "up", "wc")
	runCLI(t, "co", r.URL(), "other")
	for _, w := range []string{"wc", "other"} {
		runCLI(t, "rm", w+"/d")
		runCLI(t, "mkdir", w+"/d", w+"/d/"+w)
	}
	runCLI(t, "ci", "-mincoming", "other")
	runCLI(t, "up", "wc")
	runCLI(t, "st", "-u", "wc/d")
	if got := runCLI(t, "st", "wc"); strings.Contains(filepath.ToSlash(got), "wc/d/old") {
		t.Error(got)
	}
}

func TestReplacedSubtree(t *testing.T) {
	t.Chdir(t.TempDir())
	r, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	runCLI(t, "co", r.URL(), "wc")
	runCLI(t, "mkdir", "wc/d", "wc/d/a")
	for _, p := range []string{"wc/d/a/f", "wc/d/a/g"} {
		if err := os.WriteFile(p, []byte("one\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runCLI(t, "add", p)
	}
	runCLI(t, "ci", "-mseed", "wc")
	runCLI(t, "up", "wc")
	runCLI(t, "rm", "--keep-local", "wc/d")
	runCLI(t, "add", "wc/d")
	got := runCLI(t, "diff", "-r1", "--notice-ancestry", "--show-copies-as-adds", "--no-diff-added", "--no-diff-deleted", "wc")
	if strings.Index(got, "(added)") < strings.LastIndex(got, "(deleted)") {
		t.Error(got)
	}
	runCLI(t, "ci", "-mreplace", "wc")
	if got := runCLI(t, "up", "-r1", "wc"); strings.Contains(got, "conflict") {
		t.Error(got)
	}
	if got := runCLI(t, "st", "wc"); got != "" {
		t.Error(got)
	}
}

func TestUpdateExternalConflict(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX helper")
	}
	t.Chdir(t.TempDir())
	r, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	tool := filepath.Join(t.TempDir(), "tool")
	if err := os.WriteFile(tool, []byte("#!/bin/sh\necho edited >> \"\u0024{4:-\u00241}\"\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SVN_EDITOR", "unused-editor")
	t.Setenv("SVN_MERGE", tool)
	runCLI(t, "co", r.URL(), "wc")
	const f = "wc/p; i"
	write := func(p, v string) {
		if err := os.WriteFile(p, []byte(v+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(f, "base")
	runCLI(t, "add", f)
	runCLI(t, "ci", "-mseed", "wc")
	write(f, "incoming")
	runCLI(t, "ci", "-mchange", "wc")
	t.Run("diff tools", func(t *testing.T) {
		diff := filepath.Join(t.TempDir(), "diff tool")
		if err := os.WriteFile(diff, []byte("#!/bin/sh\necho external-result\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		if out := runCLI(t, "log", "--diff", "--diff-cmd", diff, "-r2", r.URL()); !strings.Contains(out, "external-result") {
			t.Error(out)
		}
		runCLI(t, "co", "-r1", r.URL(), "merge")
		write("merge/p; i", "local")
		if got := runCLI(t, "merge", "-v", "--diff3-cmd", diff, "-c2", r.URL(), "merge"); !strings.HasPrefix(got, "--- Merging\n") {
			t.Error(got)
		}
		if data, err := os.ReadFile("merge/p; i"); err != nil || string(data) != "external-result\n" {
			t.Errorf("external merge: %q %v", data, err)
		}
		runCLI(t, "co", "-r1", r.URL(), "switch")
		write("switch/p; i", "local")
		runCLI(t, "sw", "--diff3-cmd", diff, r.URL(), "switch")
		if data, err := os.ReadFile("switch/p; i"); err != nil || string(data) != "external-result\n" {
			t.Errorf("merge: %q %v", data, err)
		}
	})
	for _, mode := range []string{"edit", "launch"} {
		runCLI(t, "co", "-r1", r.URL(), mode)
		p := mode + "/p; i"
		write(p, "local")
		var out, diag bytes.Buffer
		if run(t.Context(), []string{"up", "--accept=" + mode, "--force-interactive", "--editor-cmd", tool, p}, nil, &out, &diag) != 0 {
			t.Fatal(diag.String())
		}
		data, err := os.ReadFile(p) //nolint:gosec // the test names the file
		if err != nil || !bytes.HasSuffix(data, []byte("edited\n")) || strings.Contains(out.String(), "already resolved") != (mode == "edit") {
			t.Errorf("%s: %s / %s / %s / %v", mode, out.String(), diag.String(), data, err)
		}
	}
}

func TestMergeExcludedSibling(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	inDir := func(rel string) string { return filepath.Join(dir, filepath.FromSlash(rel)) }
	r, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	runCLI(t, "co", r.URL(), inDir("wc"))
	runCLI(t, "mkdir", inDir("wc/a"), inDir("wc/a/b"), inDir("wc/a/c"))
	runCLI(t, "ci", "-mseed", inDir("wc"))
	runCLI(t, "cp", r.URL()+"/a", r.URL()+"/branch", "-mbranch")
	runCLI(t, "ps", "p", "changed", inDir("wc/a/b"))
	runCLI(t, "ci", "-mchange", inDir("wc"))
	runCLI(t, "mkdir", inDir("wc/a/z"))
	runCLI(t, "ci", "-madd", inDir("wc"))
	runCLI(t, "up", inDir("wc"))
	runCLI(t, "up", "--set-depth=exclude", inDir("wc/branch/c"))
	runCLI(t, "merge", "-r2:4", r.URL()+"/a", inDir("wc/branch"))
	if got := runCLI(t, "pg", "svn:mergeinfo", inDir("wc/branch")); strings.TrimSpace(got) != "/a:3-4" {
		t.Error(got)
	}
}

func TestRepeatShallowMerge(t *testing.T) {
	t.Parallel()
	w := filepath.Join(t.TempDir(), "wc")
	p := func(rel string) string { return filepath.Join(w, filepath.FromSlash(rel)) }
	r, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	runCLI(t, "co", r.URL(), w)
	runCLI(t, "mkdir", p("a"), p("a/b"), p("a/c"))
	runCLI(t, "ci", "-mseed", w)
	runCLI(t, "cp", r.URL()+"/a", r.URL()+"/branch", "-mbranch")
	runCLI(t, "mkdir", p("a/b/n"), p("a/b/n/transient"))
	runCLI(t, "ci", "-madd", w)
	runCLI(t, "mkdir", p("a/c/other"))
	runCLI(t, "ci", "-mother", w)
	runCLI(t, "rm", p("a/b/n/transient"))
	runCLI(t, "ci", "-mdelete", w)
	runCLI(t, "up", w)
	runCLI(t, "ps", "svn:mergeinfo", "/a:2-5*", p("branch"))
	runCLI(t, "ps", "svn:mergeinfo", "/a/c:2-5", p("branch/c"))
	runCLI(t, "ci", "-mshallow", w)
	runCLI(t, "up", w)
	got := runCLI(t, "merge", r.URL()+"/a", p("branch"))
	if strings.Count(got, "transient") != 2 {
		t.Error(got)
	}
}

func TestMergeReplacementHistory(t *testing.T) {
	t.Chdir(t.TempDir())
	r, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	runCLI(t, "co", r.URL(), "wc")
	runCLI(t, "mkdir", "wc/a", "wc/a/d")
	runCLI(t, "ps", "svn:mergeinfo", "/other:1*", "wc/a/d")
	runCLI(t, "ci", "-mseed", "wc")
	runCLI(t, "cp", r.URL()+"/a", r.URL()+"/branch", "-mbranch")
	runCLI(t, "rm", r.URL()+"/branch/d", "-mrm")
	runCLI(t, "mkdir", r.URL()+"/branch/ignore", "-mgap")
	runCLI(t, "up", "wc")
	runCLI(t, "mkdir", "wc/branch/d", "wc/branch/d/sub")
	for _, p := range []string{"d", "d/sub"} {
		runCLI(t, "ps", "svn:mergeinfo", "/new:1*", "wc/branch/"+p)
	}
	runCLI(t, "ci", "-mreplace", "wc")
	runCLI(t, "up", "wc")
	runCLI(t, "ps", "svn:mergeinfo", "/branch:4", "wc/a")
	runCLI(t, "merge", r.URL()+"/branch", "wc/a")
	if got := runCLI(t, "pg", "svn:mergeinfo", "wc/a/d"); !strings.Contains(got, "/branch/d:4-5") {
		t.Error(got)
	}
}

func TestMovedOutOfDeletedTree(t *testing.T) {
	t.Chdir(t.TempDir())
	r, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	runCLI(t, "co", r.URL(), "wc")
	runCLI(t, "mkdir", "wc/d", "wc/d/sub")
	runCLI(t, "ci", "-mseed", "wc")
	runCLI(t, "up", "wc")
	runCLI(t, "ps", "p", "v", "wc/d/sub")
	runCLI(t, "ci", "-mchange", "wc")
	runCLI(t, "co", r.URL(), "other")
	runCLI(t, "co", r.URL(), "dir")
	for _, w := range []string{"other", "dir", "wc"} {
		runCLI(t, "mv", w+"/d/sub", w+"/sub")
		runCLI(t, "rm", w+"/d")
		if w == "other" {
			runCLI(t, "up", "-r1", w)
			if got := runCLI(t, "revert", w+"/d", "--depth=empty"); !strings.Contains(filepath.ToSlash(got), "C other/d/sub") {
				t.Error(got)
			}
		} else {
			runCLI(t, "up", "-r1", w+"/d", "--accept=postpone")
			runCLI(t, "resolve", "--accept=mine-conflict", w+"/d")
		}
		if got := runCLI(t, "info", w+"/d/sub"); !strings.Contains(got, "Tree conflict:") {
			t.Error(got)
		}
		if w == "dir" {
			runCLI(t, "mkdir", "dir/d")
			runCLI(t, "rm", "dir/d", "dir/sub")
			runCLI(t, "revert", "-R", "dir/d")
		}
		if w == "wc" {
			if err := os.WriteFile("wc/d", []byte("replacement"), 0o644); err != nil {
				t.Fatal(err)
			}
			runCLI(t, "add", "wc/d")
			if got := runCLI(t, "st", "-v", "wc"); !strings.Contains(filepath.ToSlash(got), "D     C") {
				t.Error(got)
			}
			runCLI(t, "rm", "--force", "wc/d", "wc/sub")
			runCLI(t, "revert", "-R", "wc/d")
		}
	}
}

func TestNestedMoveSource(t *testing.T) {
	t.Chdir(t.TempDir())
	r, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	runCLI(t, "co", r.URL(), "wc")
	runCLI(t, "mkdir", "wc/b", "wc/b/e")
	runCLI(t, "ci", "-mseed", "wc")
	runCLI(t, "mv", "wc/b/e", "wc/e")
	runCLI(t, "mv", "wc/b", "wc/e/b")
	if got := runCLI(t, "st", "wc"); !strings.Contains(filepath.ToSlash(got), "moved from wc/e/b/e") {
		t.Error(got)
	}
}

func TestPinnedWCCopy(t *testing.T) {
	t.Parallel()
	w := filepath.Join(t.TempDir(), "wc")
	p := func(rel string) string { return filepath.Join(w, filepath.FromSlash(rel)) }
	r, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	runCLI(t, "co", r.URL(), w)
	runCLI(t, "mkdir", p("a"), p("b"), p("b/sub"), p("b/hash#+t"))
	runCLI(t, "ps", "svn:externals", `^/b "ext/a b"`+"\n"+r.URL()+"/b/hash%23+t ext/hash#+t", p("a"))
	runCLI(t, "ci", "-mseed", w)
	runCLI(t, "up", w)
	runCLI(t, "cp", "--pin-externals", p("a"), p("c"))
	runCLI(t, "cp", "--pin-externals", r.URL()+"/a", p("d"))
	if _, err := os.Stat(p("d/ext/hash#+t/.svn/wc.db")); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(p("c/ext/a b/.svn/wc.db")); err != nil {
		t.Error(err)
	}
}

func TestCopyMetadataAndExternalDiff(t *testing.T) {
	t.Chdir(t.TempDir())
	r, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	runCLI(t, "co", r.URL(), "wc")
	runCLI(t, "mkdir", "wc/d", "wc/d/sub")
	if writeErr := os.WriteFile("wc/d/f", []byte("original\n"), 0o644); writeErr != nil {
		t.Fatal(writeErr)
	}
	runCLI(t, "add", "wc/d/f")
	runCLI(t, "ci", "-mseed", "wc")
	runCLI(t, "up", "wc")
	other, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	runCLI(t, "co", other.URL(), "foreign")
	runCLI(t, "cp", r.URL()+"/d", "foreign")
	if s := runCLI(t, "info", "foreign/d"); strings.Contains(s, "Last Changed Rev:") {
		t.Error(s)
	}
	runCLI(t, "rm", "wc/d/sub")
	if err := os.WriteFile("wc/d/f", []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := runCLI(t, "cp", "wc/d", r.URL()+"/tag", "-mtag"); !strings.Contains(got, "Deleting copy of") || !strings.Contains(got, "Transmitting file data .done") {
		t.Error(got)
	}
	if runtime.GOOS == "windows" {
		return
	}
	if err := os.WriteFile("show", []byte("#!/bin/sh\nprintf '%s\\n' \"$@\"\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	abs, _ := filepath.Abs("wc/d/f")
	if got := runCLI(t, "diff", "--diff-cmd", "./show", "wc/d/f"); !strings.Contains(got, "-u\n-L\nwc/d/f\t(revision 1)\n-L\nwc/d/f\t(working copy)\n") || !strings.HasSuffix(got, abs+"\n") {
		t.Error(got)
	}
}

func TestLocalHistoryAndLockUpdate(t *testing.T) {
	t.Chdir(t.TempDir())
	r, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	url := r.URL()
	runCLI(t, "co", url, "wc")
	runCLI(t, "mkdir", "wc/a", "wc/b")
	runCLI(t, "ps", "p", "old", "wc/a")
	runCLI(t, "ps", "p", "new", "wc/b")
	if err := os.WriteFile("wc/a/f", []byte("original\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCLI(t, "add", "wc/a/f")
	runCLI(t, "ci", "-mseed", "wc")
	runCLI(t, "up", "wc")
	runCLI(t, "cp", url, url+"/branch", "-mbranch")
	runCLI(t, "rm", "wc/b")
	runCLI(t, "cp", "wc/a", "wc/b")
	runCLI(t, "ci", "-mreplace", "wc")
	if diff := runCLI(t, "diff", "--notice-ancestry", url+"/b@1", url+"/b@3"); !strings.Contains(diff, "Deleted: p") || !strings.Contains(diff, "Added: p") {
		t.Error(diff)
	}
	runCLI(t, "lock", "wc/a/f", "--username=alice")
	runCLI(t, "rm", "wc/a")
	runCLI(t, "lock", url+"/a/f", "--force", "--username=bob")
	if got := runCLI(t, "up", "wc"); !strings.Contains(got, "B") || strings.Contains(got, "conflict") {
		t.Error(got)
	}
	runCLI(t, "co", url, "other", "-r1")
	runCLI(t, "switch", url+"/branch", "other")
}

func TestLocalParity(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	p := func(rel string) string { return filepath.Join(dir, filepath.FromSlash(rel)) }
	r, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	url := r.URL()
	runCLI(t, "co", url, p("wc"))
	runCLI(t, "mkdir", p("wc/a"), p("wc/b"), p("wc/a/sub"))
	if err := os.WriteFile(p("wc/a/f"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCLI(t, "add", p("wc/a/f"))
	runCLI(t, "ci", "-mseed", p("wc"))
	runCLI(t, "up", p("wc"))
	fail := func(want string, args ...string) string {
		t.Helper()
		var out, diag bytes.Buffer
		if run(t.Context(), args, strings.NewReader(""), &out, &diag) == 0 || !strings.Contains(diag.String(), want) {
			t.Errorf("%v: %s / %s", args, out.String(), diag.String())
		}
		return out.String()
	}
	runCLI(t, "co", url+"/a", p("sparse"), "--depth=empty")
	if st := runCLI(t, "st", "-u", p("sparse")); strings.Contains(st, filepath.Join("sparse", "f")) {
		t.Error(st)
	}
	fail("Invalid relocation destination", "relocate", url+"/a", url+"/b", p("sparse"))
	runCLI(t, "mkdir", p("wc/new"), p("wc/new/sub"))
	fail("Unknown node kind for '"+url+"/new/sub'", "pl", "--show-inherited-props", p("wc/new/sub")+"@HEAD")
	runCLI(t, "rm", p("wc/b"))
	fail("does not exist in revision 1", "pg", "p", p("wc/new/sub")+"@HEAD")
	fail("E155023", "ps", "p", "v", p("wc/b"))
	for _, peg := range []string{"COMMITTED", "BASE"} {
		if got := runCLI(t, "pl", "--xml", "--show-inherited-props", p("wc/new/sub")+"@"+peg); strings.Contains(got, "<target") {
			t.Error(got)
		}
	}
	runCLI(t, "cp", p("wc/a"), p("wc/b"))
	runCLI(t, "rm", p("wc/b/sub"))
	if got := runCLI(t, "ci", p("wc/b"), "-mreplace"); !strings.Contains(got, "Deleting") {
		t.Error(got)
	}
	if ls := runCLI(t, "ls", url+"/b"); strings.Contains(ls, "sub/") {
		t.Error(ls)
	}
	if runtime.GOOS == "windows" {
		return
	}
	for _, op := range []string{"lock", "unlock"} {
		if err := os.WriteFile(filepath.Join(r.Path(), "hooks", "post-"+op), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if out := fail("post-"+op, op, p("wc/a/f"), "--username=alice", "--non-interactive"); !strings.Contains(out, op+"ed") {
			t.Error("missing notification", op, out)
		}
	}
}

// Like svn 1.15.0, status shows the root of a deletion and only what differs below it.
func TestStatusBelowDelete(t *testing.T) {
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	u := repo.URL()
	runCLI(t, "mkdir", "--parents", "-m1", u+"/d/e", u+"/d/f/g")
	runCLI(t, "co", u, "wc")
	runCLI(t, "mv", "wc/d/e", "wc/e")
	runCLI(t, "rm", "wc/d")
	status := func(want string, args ...string) {
		t.Helper()
		if got := filepath.ToSlash(runCLI(t, append([]string{"st"}, args...)...)); got != want {
			t.Errorf("%q: got\n%swant\n%s", args, got, want)
		}
	}
	moved := "        > moved to wc/e\n"
	status("D       wc/d\nD       wc/d/e\n"+moved+"A  +    wc/e\n        > moved from wc/d/e\n", "wc")
	status("", "wc/d/f")
	runCLI(t, "ci", "-m2", "wc")
	if got := runCLI(t, "ls", "-R", u); got != "e/\n" {
		t.Errorf("after the commit: %q", got)
	}
}

func TestMixedCopyDelete(t *testing.T) {
	t.Parallel()
	w := filepath.Join(t.TempDir(), "wc")
	p := func(rel string) string { return filepath.Join(w, filepath.FromSlash(rel)) }
	r, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	runCLI(t, "co", r.URL(), w)
	runCLI(t, "mkdir", p("d"), p("d/a"), p("d/b"), p("d/c"))
	runCLI(t, "ci", "-mseed", w)
	runCLI(t, "rm", p("d/a"))
	runCLI(t, "ci", "-mdelete", w)
	runCLI(t, "up", w)
	runCLI(t, "up", "-r1", p("d/a"), p("d/b"))
	runCLI(t, "up", "--set-depth=exclude", p("d/c"))
	runCLI(t, "cp", p("d"), p("copy"))
	runCLI(t, "rm", "--force", p("copy/a"), p("copy/b"))
	if got := runCLI(t, "st", "-v", p("copy")); strings.Count(got, "D ") != 2 {
		t.Error(got)
	}
	runCLI(t, "ci", "-mcopy", p("copy"))
	runCLI(t, "cp", p("d"), "^/tag", "-mtag")
	runCLI(t, "up", p("d"))
	runCLI(t, "rm", p("d/b"))
	runCLI(t, "ci", "-mremove", p("d/b"))
	runCLI(t, "cp", p("d"), "^/tag2", "-mtag")
	if got := runCLI(t, "ls", r.URL()+"/tag2"); strings.Contains(got, "b/") {
		t.Error(got)
	}
	if got := runCLI(t, "ls", r.URL()+"/copy"); got != "c/\n" {
		t.Error(got)
	}
	runCLI(t, "up", "--set-depth=infinity", w)
	if _, err := os.Stat(p("copy/c")); err != nil {
		t.Error(err)
	}
}

func TestKeywordExportRevert(t *testing.T) {
	t.Chdir(t.TempDir())
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	runCLI(t, "co", repo.URL(), "wc")
	runCLI(t, "mkdir", "wc/sub")
	write := func(s string) {
		if err := os.WriteFile("wc/sub/f", []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("$Rev$ $P$\n")
	runCLI(t, "add", "wc/sub/f")
	runCLI(t, "ps", "svn:keywords", "Rev P=%P", "wc/sub/f")
	runCLI(t, "ci", "-mseed", "wc")
	write("$Rev$ $P$\n")
	if got := runCLI(t, "revert", "wc/sub/f"); !strings.Contains(got, "Reverted") {
		t.Error("no keyword revert")
	}
	write("$Rev$ $P$\n")
	runCLI(t, "cleanup", "wc")
	if got := runCLI(t, "revert", "wc/sub/f"); got != "" {
		t.Error(got)
	}
	if b, err := os.ReadFile("wc/sub/f"); err != nil || string(b) != "$Rev$ $P$\n" {
		t.Errorf("cached file %q: %v", b, err)
	}
	write("$Rev$ $P$\nedit")
	runCLI(t, "export", "wc/sub", "local")
	runCLI(t, "export", repo.URL()+"/sub", "remote")
	if got := runCLI(t, "export", repo.URL()+"/sub/f", "escaped@"); !strings.Contains(got, "Export complete.") {
		t.Error(got)
	}
	for p, want := range map[string]string{"local/f": "$Rev: 1M $ $P: sub/f $\nedit", "remote/f": "$Rev: 1 $ $P: sub/f $\n", "escaped": "$Rev: 1 $ $P: sub/f $\n"} {
		if b, err := os.ReadFile(p); err != nil || string(b) != want { //nolint:gosec // the test names the file
			t.Errorf("%s: %q %v", p, b, err)
		}
	}
}

func TestClientParity(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	p := func(rel string) string { return filepath.Join(dir, filepath.FromSlash(rel)) }
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	url := repo.URL()
	runCLI(t, "co", url, p("wc"))
	write := func(path, s string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(p("wc/a"), "one\n")
	write(p("wc/b"), "two\n")
	runCLI(t, "add", p("wc/a"), p("wc/b"))
	runCLI(t, "mkdir", p("wc/dir"))
	runCLI(t, "ci", "-mseed", p("wc"))
	write(p("wc/a"), "one\nnext\n")
	runCLI(t, "ci", "-medit", p("wc/a"))
	runCLI(t, "up", p("wc"))
	t.Run("inherited-root", func(t *testing.T) {
		runCLI(t, "co", url, p("inherit"))
		runCLI(t, "ps", "custom", "value", p("inherit"))
		if got := runCLI(t, "pl", "-R", "--show-inherited-props", p("inherit")); strings.Contains(got, "Inherited properties") {
			t.Fatal(got)
		}
	})
	t.Run("nested-commit", func(t *testing.T) {
		repo, err := repos.Create(t.Context(), p("nested-repo"), repos.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		nestedURL := repo.URL()
		runCLI(t, "mkdir", nestedURL+"/dir", "-mseed")
		runCLI(t, "co", nestedURL, p("primary"))
		runCLI(t, "co", nestedURL+"/dir", p("nested"))
		write(p("nested/new"), "content")
		runCLI(t, "add", p("nested/new"))
		runCLI(t, "ci", "-mchild", p("primary"), p("nested"))
		if got := runCLI(t, "cat", nestedURL+"/dir/new"); got != "content" {
			t.Error(got)
		}
	})
	t.Run("remove-destination", func(t *testing.T) {
		runCLI(t, "co", url, p("moves"))
		runCLI(t, "mv", p("moves/a"), p("moves/c"))
		runCLI(t, "rm", p("moves/c"))
		if got := runCLI(t, "st", p("moves")); strings.Contains(got, "moved to") {
			t.Error(got)
		}
	})
	t.Run("type-obstruction", func(t *testing.T) {
		runCLI(t, "co", "-r1", url, p("type"))
		if err := os.Remove(p("type/a")); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(p("type/a"), 0o755); err != nil {
			t.Fatal(err)
		}
		write(p("type/a/child"), "local")
		if got := runCLI(t, "up", p("type")); !strings.Contains(got, "   C "+p("type/a")) {
			t.Error(got)
		}
		if got, err := os.ReadFile(p("type/a/child")); err != nil || string(got) != "local" {
			t.Fatalf("%q %v", got, err)
		}
	})
	t.Run("noop-revprop", func(t *testing.T) {
		runCLI(t, "ci", "--non-interactive", "--with-revprop", "foo=\b", p("wc"))
	})
	t.Run("timestamps", func(t *testing.T) {
		runCLI(t, "co", url, p("times"))
		stamp := time.Unix(1000000000, 0)
		for _, path := range []string{p("times/a"), p("times/b")} {
			if err := os.Chtimes(path, stamp, stamp); err != nil {
				t.Fatal(err)
			}
		}
		write(p("times/b"), "changed\n")
		runCLI(t, "cleanup", p("times"))
		if got := runCLI(t, "info", p("times/a")); !strings.Contains(got, "Text Last Updated: 2001-") {
			t.Error(got)
		}
		runCLI(t, "cp", p("times/a"), p("times/c"))
		if got := runCLI(t, "info", p("times/c")); strings.Contains(got, "Text Last Updated: 2001-") {
			t.Error(got)
		}
		if got := runCLI(t, "st", p("times/b")); !strings.HasPrefix(got, "M") {
			t.Errorf("cached dirty text: %s", got)
		}
	})
	t.Run("obstructed-parent", func(t *testing.T) {
		runCLI(t, "co", url, p("blocked"))
		write(p("blocked/file"), "local")
		if root, err := wc.FindRoot(t.Context(), p("blocked/file/child")); err != nil || filepath.Base(root) != "blocked" {
			t.Fatalf("%s %v", root, err)
		}
	})
	t.Run("merge-extensions", func(t *testing.T) {
		runCLI(t, "co", "-r1", url, p("merge-wc"))
		write(p("merge-wc/a"), "o ne\n")
		runCLI(t, "merge", "-x", "-w", "-c2", url, p("merge-wc"))
		if got, err := os.ReadFile(p("merge-wc/a")); err != nil || string(got) != "o ne\nnext\n" {
			t.Fatalf("%q %v", got, err)
		}
	})
	t.Run("merge-ranges", func(t *testing.T) {
		runCLI(t, "merge", "--dry-run", "-r2:1", "-c2", url, p("wc"))
	})
	t.Run("urls", func(t *testing.T) {
		if got := runCLI(t, "diff", url+"/a", url+"/b"); !strings.Contains(got, "+two") {
			t.Fatal(got)
		}
	})
	t.Run("blame", func(t *testing.T) {
		if got := runCLI(t, "blame", "-r2:2", p("wc/a")); !strings.HasPrefix(got, "     -          - one\n     2 ") {
			t.Fatal(got)
		}
		if got := runCLI(t, "blame", p("wc/a")+"@1"); strings.Contains(got, "next") {
			t.Fatal(got)
		}
	})
	t.Run("blame-merged", func(t *testing.T) {
		if got := runCLI(t, "blame", "-gv", "-r2:2", p("wc/a")); !strings.HasPrefix(got, "  "+fmt.Sprintf("%6s %10s %44s one\n", "-", "-", "-")) || strings.Contains(got, "/a") {
			t.Fatal(got)
		}
		if got := runCLI(t, "blame", "-g", "--xml", "-r2:2", p("wc/a")); strings.Count(got, "<merged") != 1 {
			t.Fatal(got)
		}
	})
	t.Run("extensions", func(t *testing.T) {
		write(p("wc/a"), "o ne\nnext\n")
		defer write(p("wc/a"), "one\nnext\n")
		if got := runCLI(t, "diff", "-x", "-w", p("wc/a")); got != "" {
			t.Fatal(got)
		}
	})
	t.Run("property", func(t *testing.T) {
		runCLI(t, "ps", "p", "x", p("wc/a"))
		if got := runCLI(t, "revert", p("wc/a")); got != "Reverted '"+p("wc/a")+"'\n" {
			t.Fatal(got)
		}
	})
	t.Run("changelist", func(t *testing.T) {
		runCLI(t, "cl", "review", p("wc/a"))
		write(p("wc/a"), "modified\n")
		write(p("wc/b"), "other\n")
		defer runCLI(t, "revert", "-R", p("wc"))
		if got := runCLI(t, "revert", "-R", "--changelist", "review", p("wc")); !strings.Contains(got, "a'") || strings.Contains(got, "b'") {
			t.Fatal(got)
		}
		if got, err := os.ReadFile(p("wc/b")); err != nil || string(got) != "other\n" {
			t.Fatalf("%s %v", got, err)
		}
	})
	t.Run("missing", func(t *testing.T) {
		if got := runCLI(t, "revert", p("wc/missing")); !strings.HasPrefix(got, "Skipped ") {
			t.Fatal(got)
		}
	})
	t.Run("pin", func(t *testing.T) {
		runCLI(t, "ps", "svn:externals", "^/a ext", p("wc/dir"))
		runCLI(t, "up", p("wc"))
		runCLI(t, "cp", "--pin-externals", p("wc/dir"), p("wc/copy"))
		if _, err := os.Lstat(p("wc/copy/ext")); !os.IsNotExist(err) {
			t.Fatalf("file external copied: %v", err)
		}
		if got := runCLI(t, "pg", "svn:externals", p("wc/copy")); strings.TrimSpace(got) != "^/a@2 ext" {
			t.Fatal(got)
		}
	})
	t.Run("needsLock", func(t *testing.T) {
		write(p("wc/new"), "text\n")
		runCLI(t, "add", p("wc/new"))
		runCLI(t, "ps", "svn:needs-lock", "*", p("wc/new"))
		st, err := os.Stat(p("wc/new"))
		if err != nil || st.Mode()&0o200 == 0 {
			t.Fatalf("mode %v %v", st, err)
		}
	})
	t.Run("shallowDelete", func(t *testing.T) {
		runCLI(t, "co", url, p("other"))
		runCLI(t, "mkdir", p("other/tree"), p("other/tree/sub"))
		runCLI(t, "ci", "-mtree", p("other"))
		runCLI(t, "up", p("other"))
		runCLI(t, "rm", p("other/tree"))
		runCLI(t, "revert", p("other/tree"))
		runCLI(t, "mkdir", p("other/tree/sub"))
		if got := runCLI(t, "st", p("other/tree/sub")); !strings.HasPrefix(got, "R") {
			t.Fatal(got)
		}
	})
	t.Run("removeAdded", func(t *testing.T) {
		runCLI(t, "mkdir", p("wc/tmp"))
		write(p("wc/tmp/private"), "keep")
		runCLI(t, "revert", "-R", "--remove-added", p("wc/tmp"))
		if data, err := os.ReadFile(p("wc/tmp/private")); err != nil || string(data) != "keep" {
			t.Fatalf("unversioned file: %q %v", data, err)
		}
	})
	t.Run("lockToken", func(t *testing.T) {
		runCLI(t, "co", url, p("second"))
		runCLI(t, "lock", p("wc/a"), "--username", "owner")
		defer runCLI(t, "unlock", p("wc/a"), "--username", "owner")
		var stderr bytes.Buffer
		if code := run(t.Context(), []string{"unlock", p("second/a"), "--username", "owner", "--non-interactive"}, strings.NewReader(""), &bytes.Buffer{}, &stderr); code == 0 || !strings.Contains(stderr.String(), "not locked in this working copy") {
			t.Error(stderr.String())
		}
	})
	t.Run("choice", func(t *testing.T) {
		if _, err := parseAccept("tf"); err != nil {
			t.Fatal(err)
		}
	})
}

func TestExternalCommands(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	inDir := func(rel string) string { return filepath.Join(dir, filepath.FromSlash(rel)) }
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	url := repo.URL()
	runCLI(t, "co", url, inDir("wc"))
	t.Run("parents", func(t *testing.T) {
		if out := runCLI(t, "mkdir", "--parents", inDir("wc/lib/sub")); !strings.Contains(out, filepath.FromSlash("wc/lib")+"\n") {
			t.Error(out)
		}
	})
	runCLI(t, "mkdir", inDir("wc/project"))
	runCLI(t, "ci", "-mseed", inDir("wc"))
	runCLI(t, "ps", "svn:externals", "^/lib@1 vendor", inDir("wc/project"))
	runCLI(t, "ci", "-mext", inDir("wc"))
	runCLI(t, "up", inDir("wc"))
	t.Run("ls", func(t *testing.T) {
		if out := runCLI(t, "ls", "--include-externals", url+"/project"); !strings.Contains(out, "Listing external 'vendor'") || !strings.Contains(out, "sub/") {
			t.Error(out)
		}
	})
	t.Run("status", func(t *testing.T) {
		if out := runCLI(t, "st", "-u", inDir("wc")); !strings.Contains(out, "Performing status on external item") || !strings.Contains(out, "Status against revision:      1") {
			t.Error(out)
		}
	})
	t.Run("exclude", func(t *testing.T) {
		out := runCLI(t, "up", "--set-depth=exclude", inDir("wc/project"))
		if !strings.Contains(out, "Removed external") {
			t.Error(out)
		}
	})
	t.Run("unversioned", func(t *testing.T) {
		if err := os.WriteFile(inDir("wc/private"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		runCLI(t, "rm", "--force", inDir("wc/private"))
		if _, err := os.Stat(inDir("wc/private")); !os.IsNotExist(err) {
			t.Fatal(err)
		}
	})
}

func TestUpdateMoveAndConflicts(t *testing.T) {
	t.Chdir(t.TempDir())
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	url := repo.URL()
	runCLI(t, "co", url, "wc")
	t.Chdir("wc")
	write := func(p, s string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runCLI(t, "mkdir", "dir")
	write("a", "text\n")
	runCLI(t, "add", "a")
	runCLI(t, "ci", "-mseed")
	runCLI(t, "up")
	t.Run("relative", func(t *testing.T) {
		if got := runCLI(t, "ls", "^//dir", url+"/a"); got != "a\n" {
			t.Fatal(got)
		}
	})
	t.Run("nestedMove", func(t *testing.T) {
		runCLI(t, "mv", "dir", "dst")
		runCLI(t, "mkdir", "-madd", url+"/dir/new")
		got := runCLI(t, "up", "--accept=mine-conflict")
		if !strings.Contains(got, "1 already resolved") {
			t.Errorf("%s", got)
		}
		if _, err := os.Stat("dst/new"); err != nil {
			t.Error(err)
		}
	})
	runCLI(t, "co", url, "../other")
	runCLI(t, "ps", "svn:eol-style", "CRLF", "../other/a")
	runCLI(t, "ci", "-mprop", "../other")
	write("a", "text\nmore\n")
	t.Run("eol", func(t *testing.T) {
		got := runCLI(t, "up", "a")
		b, err := os.ReadFile("a")
		if err != nil || !strings.Contains(got, "GU   a") || string(b) != "text\r\nmore\r\n" || !strings.HasPrefix(runCLI(t, "st", "a"), "M") {
			t.Errorf("%s %q %v", got, b, err)
		}
	})
	write("../other/a", "changed\n")
	runCLI(t, "ci", "-mtext", "../other")
	write("a", "mine\n")
	t.Run("accepted", func(t *testing.T) {
		if got := runCLI(t, "up", "--accept=mine-full", "a"); !strings.Contains(got, "Text conflicts: 0 remaining (and 1 already resolved)") {
			t.Errorf("%s", got)
		}
	})
}

func TestCommitNotifications(t *testing.T) {
	t.Chdir(t.TempDir())
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	runCLI(t, "co", repo.URL(), "wc")
	t.Chdir("wc")
	for _, name := range []string{"a", "b"} {
		if err := os.WriteFile(name, []byte("text"), 0o644); err != nil {
			t.Fatal(err)
		}
		runCLI(t, "add", name)
	}
	if got := runCLI(t, "ci", "-madd"); got != "Adding         a\nAdding         b\nTransmitting file data ..done\nCommitting transaction...\nCommitted revision 1.\n" {
		t.Fatal(got)
	}
	runCLI(t, "co", repo.URL(), "../stale")
	if err := os.WriteFile("a", []byte("changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	runCLI(t, "rm", "b")
	if got := runCLI(t, "ci", "-mchange", "a", "b"); got != "Sending        a\nDeleting       b\nTransmitting file data .done\nCommitting transaction...\nCommitted revision 2.\n" {
		t.Fatal(got)
	}
	file := filepath.Join("..", "stale", "a")
	if got := runCLI(t, "st", "-u", file); got != "        *        1   "+file+"\nStatus against revision:      2\n" {
		t.Fatal(got)
	}
	if got := runCLI(t, "st", "-u", "--xml", "../stale"); !strings.Contains(got, "<repos-status\n   item=\"deleted\"\n   props=\"none\">") || !strings.Contains(got, "<repos-status\n   item=\"modified\"\n   props=\"none\">") {
		t.Fatal(got)
	}
	if got := runCLI(t, "st", "-u", "--xml", filepath.Join("..", "stale", "b")); !strings.Contains(got, "<repos-status\n   item=\"deleted\"\n   props=\"none\">") {
		t.Fatal(got)
	}
	runCLI(t, "up", "../stale")
	runCLI(t, "ps", "key", "value", "a")
	if got := runCLI(t, "ci", "-mprops"); got != "Sending        a\nCommitting transaction...\nCommitted revision 3.\n" {
		t.Fatal(got)
	}
	if got := runCLI(t, "st", "-uv", "--xml", file); !strings.Contains(got, "<repos-status\n   item=\"none\"\n   props=\"modified\">") {
		t.Fatal(got)
	}
}

func TestUpdateVictimKinds(t *testing.T) {
	t.Chdir(t.TempDir())
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	runCLI(t, "co", repo.URL(), "wc")
	write := func(name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join("wc", name), []byte("edit"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("f")
	runCLI(t, "add", "wc/f")
	runCLI(t, "ci", "wc", "-mfile")
	runCLI(t, "rm", "wc/f")
	runCLI(t, "mkdir", "wc/f", "wc/new")
	runCLI(t, "ci", "wc", "-mdirs")
	runCLI(t, "up", "wc", "-r1")
	write("new")
	runCLI(t, "ps", "key", "value", "wc/f")
	runCLI(t, "up", "wc")
	for name, want := range map[string]string{"f": "local file edit, incoming replace with dir", "new": "local file unversioned, incoming dir add"} {
		if got := runCLI(t, "info", filepath.Join("wc", name)); !strings.Contains(got, want) {
			t.Error(got)
		}
	}
}

func TestSwitchKeywordEdit(t *testing.T) {
	t.Chdir(t.TempDir())
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	url := repo.URL()
	runCLI(t, "mkdir", url+"/trunk", "-mseed")
	runCLI(t, "co", url+"/trunk", "wc")
	write := func(value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join("wc", "f"), []byte(value), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("$URL$\n")
	runCLI(t, "add", "wc/f")
	runCLI(t, "ps", "svn:keywords", "URL", "wc/f")
	runCLI(t, "ci", "wc", "-madd")
	runCLI(t, "cp", url+"/trunk", url+"/branch", "-mcopy")
	runCLI(t, "up", "wc")
	write("$URL$\nlocal\n")
	runCLI(t, "switch", url+"/branch", "wc")
	if got, err := os.ReadFile(filepath.Join("wc", "f")); err != nil || string(got) != "$URL: "+url+"/branch/f $\nlocal\n" {
		t.Fatalf("%s %v", got, err)
	}
}

func TestMovedEditReplay(t *testing.T) {
	t.Chdir(t.TempDir())
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	runCLI(t, "co", repo.URL(), "wc")
	runCLI(t, "mkdir", "wc/dir")
	write := func(path, value string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(value), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("wc/dir/f", "a\nb\nc\n")
	runCLI(t, "add", "wc/dir/f")
	runCLI(t, "ci", "wc", "-mseed")
	runCLI(t, "co", repo.URL(), "other")
	write("wc/dir/f", "A\nb\nc\n")
	runCLI(t, "ci", "wc", "-mchange")
	write("other/dir/f", "a\nb\nc\nlocal")
	runCLI(t, "mv", "other/dir", "other/moved")
	runCLI(t, "up", "other")
	runCLI(t, "resolve", "--accept=mine-conflict", "other/dir")
	if got, err := os.ReadFile("other/moved/f"); err != nil || string(got) != "A\nb\nc\nlocal" {
		t.Fatalf("%s %v", got, err)
	}
	if got := runCLI(t, "info", "other/moved/f"); strings.Contains(got, "Text Last Updated") {
		t.Error(got)
	}
}

func TestMovedFileReplaced(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	inDir := func(rel string) string { return filepath.Join(dir, filepath.FromSlash(rel)) }
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	runCLI(t, "co", repo.URL(), inDir("wc"))
	for _, file := range []string{"a", "b"} {
		if err := os.WriteFile(inDir("wc/"+file), []byte(file), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runCLI(t, "add", inDir("wc/a"), inDir("wc/b"))
	runCLI(t, "ci", inDir("wc"), "-mseed")
	runCLI(t, "mv", inDir("wc/a"), inDir("wc/moved"))
	runCLI(t, "rm", repo.URL()+"/a", "-mdelete")
	runCLI(t, "cp", repo.URL()+"/b", repo.URL()+"/a", "-mreplace")
	got := runCLI(t, "up", inDir("wc"))
	if !strings.Contains(got, "   A "+filepath.Join(inDir("wc"), "a")) {
		t.Fatal(got)
	}
	if _, err := os.Stat(inDir("wc/a")); !os.IsNotExist(err) {
		t.Fatal("reinstalled a moved-away file")
	}
}

func TestParityEdges(t *testing.T) {
	t.Chdir(t.TempDir())
	name := filepath.Join(t.TempDir(), "repo")
	repo, err := repos.Create(t.Context(), name, repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	runCLI(t, "co", repo.URL(), "wc")
	runCLI(t, "co", repo.URL(), "other")
	for _, root := range []string{"wc", "other"} {
		if err := os.Mkdir(filepath.Join(root, "dir"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "dir", "file"), []byte(root+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runCLI(t, "add", filepath.Join(root, "dir"))
	}
	runCLI(t, "ci", "wc", "-mseed")
	t.Run("adds", func(t *testing.T) {
		marker := "other/dir/file.mine"
		if err := os.WriteFile(marker, []byte("original"), 0o644); err != nil {
			t.Fatal(err)
		}
		got := runCLI(t, "up", "--adds-as-modification", "other")
		if data, err := os.ReadFile(marker); err != nil || string(data) != "original" {
			t.Fatalf("marker collision: %q %v", data, err)
		}
		if !strings.Contains(got, "E    ") || !strings.Contains(got, "C    ") {
			t.Fatal(got)
		}
	})
	t.Run("offline", func(t *testing.T) {
		if err := os.Rename(name, name+".offline"); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Rename(name+".offline", name) }()
		if got := runCLI(t, "cat", "wc/dir/file@BASE"); got != "wc\n" {
			t.Fatal(got)
		}
	})
	t.Run("sizes", func(t *testing.T) {
		if got := runCLI(t, "info", "--show-item=repos-size", "-H", repo.URL()+"/dir/file"); got != "3 B\n" {
			t.Fatal(got)
		}
	})
	t.Run("ignore", func(t *testing.T) {
		if err := os.WriteFile("wc/file.foo", nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if got := runCLI(t, "st", "--config-option", "config:miscellany:global-ignores=*.foo", "wc"); got != "" {
			t.Fatal(got)
		}
	})
	t.Run("obstruct", func(t *testing.T) {
		if err := os.Rename("wc/dir", "saved"); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Rename("saved", "wc/dir") }()
		if err := os.WriteFile("wc/dir", nil, 0o644); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Remove("wc/dir") }()
		if got := runCLI(t, "st", "wc"); !strings.Contains(got, "~") {
			t.Fatal(got)
		}
	})
	t.Run("switch-add", func(t *testing.T) {
		if err := os.WriteFile("wc/stub", nil, 0o644); err != nil {
			t.Fatal(err)
		}
		runCLI(t, "add", "wc/stub")
		var out bytes.Buffer
		if run(t.Context(), []string{"switch", "--ignore-ancestry", repo.URL() + "/dir/file", "wc/stub"}, strings.NewReader(""), &out, &out) != 1 || !strings.Contains(out.String(), "E200007") {
			t.Fatal(out.String())
		}
	})
	t.Run("deleted-props", func(t *testing.T) {
		runCLI(t, "rm", "wc/dir/file")
		var out bytes.Buffer
		if run(t.Context(), []string{"pl", "wc/dir/file"}, strings.NewReader(""), &out, &out) != 1 || !strings.Contains(out.String(), "E200009") {
			t.Fatal(out.String())
		}
		runCLI(t, "revert", "wc/dir/file")
	})
	t.Run("vacuum", func(t *testing.T) {
		if err := os.Remove("wc/.svn/tmp"); err != nil {
			t.Fatal(err)
		}
		runCLI(t, "cleanup", "--vacuum-pristines", "wc")
		if _, err := os.Stat("wc/.svn/tmp"); err != nil {
			t.Fatal(err)
		}
	})
	runCLI(t, "rm", repo.URL()+"/dir", "-mdelete")
	t.Run("deleted", func(t *testing.T) {
		if got := runCLI(t, "st", "-u", "wc/dir"); !strings.Contains(got, "*") {
			t.Fatal(got)
		}
	})
}

func TestRemoteStatus(t *testing.T) {
	t.Chdir(t.TempDir())
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	runCLI(t, "mkdir", repo.URL()+"/dir", "-mseed")
	runCLI(t, "co", repo.URL(), "wc")
	runCLI(t, "mkdir", repo.URL()+"/dir/sub", "-madd")
	t.Chdir("wc")
	if got := runCLI(t, "st", "-u"); !strings.Contains(got, "        *        1   dir\n") || !strings.Contains(got, "        *            "+filepath.Join("dir", "sub")+"\n") || !strings.HasSuffix(got, "Status against revision:      2\n") {
		t.Fatal(got)
	}
	if got := runCLI(t, "st", "-uq"); strings.Contains(got, "sub") || !strings.Contains(got, "*") {
		t.Fatal(got)
	}
	if got := runCLI(t, "st", "-uvq", "-r1"); strings.Contains(got, "*") || !strings.Contains(got, "Status against revision:      1") {
		t.Fatal(got)
	}
	if got := runCLI(t, "st", "-u", "--xml", filepath.Join("dir", "sub")); !strings.Contains(got, "<wc-status\n   item=\"none\"\n   props=\"none\"") || !strings.Contains(got, "<repos-status\n   item=\"added\"\n   props=\"none\">") {
		t.Fatal(got)
	}
	if got := runCLI(t, "st", "--show-updates", "--xml", "dir"); !strings.Contains(got, "<repos-status\n   item=\"added\"\n   props=\"none\">") || !strings.Contains(got, "<against\n   revision=\"2\"/>") {
		t.Fatal(got)
	}
}

func TestInterleavedOptions(t *testing.T) {
	t.Parallel()
	repo, err := repos.Create(context.Background(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for i, args := range [][]string{
		{"mkdir", repo.URL() + "/one", "-m", ""},
		{"-mmsg", "mkdir", repo.URL() + "/two"},
		{"mkdir", "-m", "--username", repo.URL() + "/three"},
	} {
		if got := runCLI(t, args...); !strings.HasPrefix(got, "Committing transaction...\nCommitted revision ") {
			t.Fatalf("mkdir %d: %q", i, got)
		}
	}
	if got := runCLI(t, "log", repo.URL(), "-qvr3"); !strings.Contains(got, "r3 |") {
		t.Fatal(got)
	}
	if got := runCLI(t, "ls", repo.URL(), "-r1"); got != "one/\n" {
		t.Fatal(got)
	}
}

func TestQuiet(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	inDir := func(rel string) string { return filepath.Join(dir, filepath.FromSlash(rel)) }
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"co", "-q", repo.URL(), inDir("wc")},
		{"mkdir", inDir("wc/sub"), "--quiet"},
		{"ps", "key", "value", inDir("wc/sub"), "-q"},
		{"ci", inDir("wc"), "-msecret", "--quiet"},
		{"up", inDir("wc"), "-q"},
	} {
		if out := runCLI(t, args...); out != "" {
			t.Errorf("%v: %q", args, out)
		}
	}
	if out := runCLI(t, "pl", "-q", inDir("wc/sub")); out != "  key\n" {
		t.Fatal(out)
	}
	if out := runCLI(t, "log", "-q", "--xml", repo.URL()); strings.Contains(out, "<msg>") || !strings.Contains(out, "<logentry") {
		t.Fatal(out)
	}
	var stdout, stderr bytes.Buffer
	if code := run(t.Context(), []string{"add", "-q", inDir("wc/missing")}, nil, &stdout, &stderr); code == 0 || stdout.Len() != 0 || stderr.Len() == 0 {
		t.Fatalf("quiet failure: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if _, _, err := parseGlobalOptions([]string{"info", "-q"}); err == nil {
		t.Fatal("info accepted -q")
	}
}

func TestCheckoutSeveralURLs(t *testing.T) {
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	u := repo.URL()
	runCLI(t, "mkdir", "--parents", "-m1", u+"/a/one", u+"/b%20c/two")
	for args, want := range map[string][]string{
		u + "/a " + u + "/b%20c":        {"a/one", "b c/two"},
		u + "/a@1 " + u + "/b%20c/ d/e": {"d/e/a/one", "d/e/b c/two"},
		u + "/b%20c":                    {"b c/two"},
		u + "/a single":                 {"single/one"},
	} {
		t.Run(args, func(t *testing.T) {
			t.Chdir(t.TempDir())
			got := runCLI(t, append([]string{"co"}, strings.Fields(args)...)...)
			if strings.Count(got, "Checked out revision 1.") != len(want) {
				t.Errorf("got %q", got)
			}
			for _, dir := range want {
				if _, err := os.Stat(filepath.FromSlash(dir)); err != nil {
					t.Error(err)
				}
			}
		})
	}
	var out, stderr bytes.Buffer
	if code := run(t.Context(), []string{"co", u + "/a", "none", "d"}, nil, &out, &stderr); code != 1 || !strings.Contains(stderr.String(), "E125002: 'none' does not appear to be a URL") {
		t.Errorf("code %d: %s", code, stderr.String())
	}
}

func TestOptionBoundaries(t *testing.T) {
	t.Parallel()
	options, args, err := parseGlobalOptions([]string{"add", "--", "--username", "-rPREV"})
	if err != nil || options.username != "" || strings.Join(args, " ") != "add -- --username -rPREV" {
		t.Errorf("%v %v %v", options, args, err)
	}
	_, args, err = parseGlobalOptions([]string{"cat", "a", "-rPREV", "b"})
	if err != nil || strings.Join(args, " ") != "cat --revision=PREV -- a b" {
		t.Errorf("%v %v", args, err)
	}
	var out, stderr bytes.Buffer
	code := run(context.Background(), []string{"st", ".", "-mmsg"}, nil, &out, &stderr)
	if code != 1 || stderr.String() != "Subcommand 'status' doesn't accept option '-m [--message] ARG'\nType '"+programName()+" help status' for usage.\n" {
		t.Errorf("%d %q", code, stderr.String())
	}
}

// The expected output is that of svn 1.15.0.
func TestUsageErrors(t *testing.T) {
	t.Parallel()
	hint := func(code, command, message string) string {
		return "gosvn: " + code + ": Try '" + programName() + " help " + command + "' for more information\ngosvn: " + code + ": " + message + "\n"
	}
	syntax := "\nType '" + programName() + " help' for usage.\n"
	multiple := "gosvn: E205000: Multiple revision arguments encountered; can't specify -c twice, or both -c and -r\n"
	for _, tc := range []struct{ args, want string }{
		{"co", hint("E205001", "checkout", "Not enough arguments provided")},
		{"mv a", hint("E205001", "move", "Not enough arguments provided")},
		{"merge", hint("E205001", "merge", "Merge source required")},
		{"merge a b c d", hint("E205000", "merge", "Too many arguments given")},
		{"import a", hint("E205000", "import", "Invalid URL 'a'")},
		{"ps p v", hint("E205001", "propset", "Explicit target required ('v' interpreted as prop value)")},
		{"foo", "Unknown subcommand: 'foo'" + syntax},
		{"ci -Z", "gosvn: invalid option character: Z" + syntax},
		{"log --bogus", "gosvn: invalid option: --bogus" + syntax},
		{"up --quiet=1", "gosvn: erroneous argument: --quiet=1" + syntax},
		{"log -r", "gosvn: missing argument: r" + syntax},
		{"log --revision", "gosvn: missing argument: --revision" + syntax},
		{"log -r x:y:z", "gosvn: E205000: Syntax error in revision argument 'x:y:z'\n"},
		{"log -c 3,x", "gosvn: E205000: Syntax error in change argument 'x'\n"},
		{"log -l x", "gosvn: E205000: Non-numeric limit argument given\ngosvn: E200004: Could not convert 'x' into a number\n"},
		{"up --depth exclude", "gosvn: E205000: 'exclude' is not a valid depth; try 'empty', 'files', 'immediates', or 'infinity'\n"},
		{"up --depth empty --set-depth empty", "gosvn: E205000: --depth and --set-depth are mutually exclusive\n"},
		{"up -r1 -r0", multiple},
		{"diff -c1,2", multiple},
		{"cat -r1:2 a", "gosvn: E195008: Revision range is not allowed\n"},
	} {
		var stdout, stderr bytes.Buffer
		if code := run(t.Context(), strings.Fields(tc.args), strings.NewReader(""), &stdout, &stderr); code != 1 || stderr.String() != tc.want {
			t.Errorf("%s: code=%d\ngot\n%swant\n%s", tc.args, code, &stderr, tc.want)
		}
	}
	for args, want := range map[string]string{
		"list --recursive --depth files":   "list --depth=files -- ",
		"up --non-recursive --depth empty": "up --depth=files -- ",
		"st --non-recursive":               "st --depth=immediates -- ",
	} {
		if _, got, err := parseGlobalOptions(strings.Fields(args)); err != nil || strings.Join(got, " ") != strings.TrimSpace(want) {
			t.Errorf("%s: %q, %v", args, got, err)
		}
	}
}

// The expected output is that of svn 1.15.0.
func TestErrorText(t *testing.T) {
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	u := repo.URL()
	runCLI(t, "co", u, "wc")
	none := filepath.Join(dir, "wc", "none")
	for _, tc := range []struct {
		want string
		args []string
	}{
		{"gosvn: E155007: '" + dir + "' is not a working copy\n", []string{"ls"}},
		{"gosvn: E160006: No such revision 9\n", []string{"log", "-r9", u}},
		{"gosvn: E160013: File not found: revision 0, path '/none'\n", []string{"log", u + "/none"}},
		{"gosvn: warning: W155010: '" + none + "' not found\n" +
			"gosvn: E200009: Could not add all targets because some targets don't exist\ngosvn: E200009: Illegal target for the requested operation\n", []string{"add", "wc/none"}},
	} {
		var stdout, stderr bytes.Buffer
		if code := run(t.Context(), tc.args, strings.NewReader(""), &stdout, &stderr); code != 1 || stderr.String() != tc.want {
			t.Errorf("%q: code=%d\ngot\n%swant\n%s", tc.args, code, &stderr, tc.want)
		}
	}
}
