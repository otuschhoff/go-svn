package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
)

func TestResolveInteractiveTextAndPropertyConflicts(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	base := t.TempDir()
	repoPath := filepath.Join(base, "repo")
	repo, err := repos.Create(ctx, repoPath, repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	u := repo.URL()
	if closeErr := repo.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	wc1 := filepath.Join(base, "wc1")
	wc2 := filepath.Join(base, "wc2")
	runCLI(t, "co", u, wc1)
	if writeErr := os.WriteFile(filepath.Join(wc1, "f.txt"), []byte("line1\n"), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	runCLI(t, "add", filepath.Join(wc1, "f.txt"))
	runCLI(t, "ps", "p", "v1", filepath.Join(wc1, "f.txt"))
	runCLI(t, "ci", wc1, "-m", "init")

	runCLI(t, "co", u, wc2)
	// Commit remote edits from wc1.
	if writeErr := os.WriteFile(filepath.Join(wc1, "f.txt"), []byte("theirs\n"), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	runCLI(t, "ps", "p", "theirs-prop", filepath.Join(wc1, "f.txt"))
	runCLI(t, "ci", wc1, "-m", "remote")

	// Make conflicting local edits in wc2 and update with --accept=postpone.
	f2 := filepath.Join(wc2, "f.txt")
	if writeErr := os.WriteFile(f2, []byte("mine\n"), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	runCLI(t, "ps", "p", "mine-prop", f2)
	runCLI(t, "up", "--accept=postpone", wc2)

	// Drive interactive resolve via piped stdin: invalid option -> help -> diff -> mine-full.
	var stdout, stderr bytes.Buffer
	code := run(ctx, []string{"resolve", "--force-interactive", f2}, strings.NewReader("bogus\ns\ndf\nmf\n"), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("interactive resolve failed: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), `Unrecognized option "bogus"`) {
		t.Errorf("expected unrecognized option diagnostic, got %q", stderr.String())
	}
	if !strings.Contains(stdout.String(), "(df)   show diff") || !strings.Contains(stdout.String(), "@@") {
		t.Errorf("expected help menu and unified diff in stdout, got %q", stdout.String())
	}
	gotContent, err := os.ReadFile(f2) //nolint:gosec // test fixture path under t.TempDir()
	if err != nil {
		t.Fatal(err)
	}
	if string(gotContent) != "mine\n" {
		t.Errorf("resolved content = %q, want %q", gotContent, "mine\n")
	}
	if st := runCLI(t, "st", wc2); !strings.HasPrefix(st, "MM ") {
		t.Errorf("expected MM status after resolving text+prop conflicts, got:\n%s", st)
	}
}

func TestResolveInteractivePostponeAllAndEOF(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	base := t.TempDir()
	repoPath := filepath.Join(base, "repo")
	repo, err := repos.Create(ctx, repoPath, repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	u := repo.URL()
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}
	wc1 := filepath.Join(base, "wc1")
	wc2 := filepath.Join(base, "wc2")
	runCLI(t, "co", u, wc1)
	for _, name := range []string{"a.txt", "b.txt"} {
		if err := os.WriteFile(filepath.Join(wc1, name), []byte("base\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runCLI(t, "add", filepath.Join(wc1, name))
	}
	runCLI(t, "ci", wc1, "-m", "init")
	runCLI(t, "co", u, wc2)
	for _, name := range []string{"a.txt", "b.txt"} {
		if err := os.WriteFile(filepath.Join(wc1, name), []byte("theirs\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wc2, name), []byte("mine\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runCLI(t, "ci", wc1, "-m", "remote")
	runCLI(t, "up", "--accept=postpone", wc2)

	// Choosing 'q' postpones both a.txt and b.txt without prompting twice.
	var stdout, stderr bytes.Buffer
	code := run(ctx, []string{"resolve", "--force-interactive", "-R", wc2}, strings.NewReader("q\n"), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("resolve q failed: code=%d stderr=%q", code, stderr.String())
	}
	if count := strings.Count(stdout.String(), "Conflict discovered"); count != 1 {
		t.Errorf("expected 1 prompt before postpone-all, got %d in %q", count, stdout.String())
	}
	// EOF on stdin also postpones cleanly without error.
	stdout.Reset()
	stderr.Reset()
	code = run(ctx, []string{"resolve", "--force-interactive", filepath.Join(wc2, "a.txt")}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("resolve EOF failed: code=%d stderr=%q", code, stderr.String())
	}
}

// Like svn 1.15.0, no option takes a whole side of a tree conflict: local changes stay.
func TestAcceptOnTreeConflict(t *testing.T) {
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	u := repo.URL()
	runCLI(t, "co", u, "seed")
	write := func(p, text string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("seed/f", "base\n")
	write("seed/g", "base\n")
	runCLI(t, "add", "seed/f", "seed/g")
	runCLI(t, "ci", "-m1", "seed")
	write("seed/f", "theirs\n")
	runCLI(t, "rm", "seed/g")
	runCLI(t, "ci", "-m2", "seed")
	check := func(wantCode int, want string, args ...string) {
		t.Helper()
		var out, stderr bytes.Buffer
		if code := run(t.Context(), args, nil, &out, &stderr); code != wantCode || !strings.Contains(out.String()+stderr.String(), want) {
			t.Errorf("%q = %d, want %q:\n%s%s", args, code, want, out.String(), stderr.String())
		}
	}
	const inapplicable = "warning: W195024: Inapplicable conflict resolution option given for conflicted path '"
	for _, accept := range []string{"mine-full", "theirs-full", "working"} {
		dir := "wc-" + accept
		runCLI(t, "co", "-r1", u, dir)
		write(filepath.Join(dir, "f"), "mine\n")
		write(filepath.Join(dir, "g"), "mine\n")
		if accept == "working" {
			check(0, "Tree conflicts: 0 remaining (and 1 already resolved)", "up", "--accept", accept, dir)
		} else {
			check(1, inapplicable, "up", "--accept", accept, dir)
			check(1, inapplicable, "resolve", "--accept", accept, filepath.Join(dir, "g"))
			check(0, "Tree conflict at '"+filepath.Join(dir, "g")+"' marked as resolved.", "resolve", "--accept", "working", filepath.Join(dir, "g"))
		}
		if got, err := os.ReadFile(filepath.Join(dir, "g")); err != nil || string(got) != "mine\n" { //nolint:gosec // the test names the file
			t.Errorf("%s: the local edit is lost: %q %v", accept, got, err)
		}
	}
	check(1, "E155010", "resolve", "--accept", "working", "seed/none")
}

func TestResolveInteractiveMovedAway(t *testing.T) {
	f := newMergeFixture(t, map[string]string{"f": "1\n"})
	runCLI(t, "co", f.u, "other")
	runCLI(t, "mv", "wc/trunk/f", "wc/trunk/g")
	f.write("other/trunk/f", "1\n2\n")
	runCLI(t, "ci", "-mx", "other")
	runCLI(t, "up", "--accept=postpone", "wc")
	var stdout, stderr strings.Builder
	if code := run(t.Context(), []string{"resolve", "--force-interactive", "wc/trunk/f"}, strings.NewReader("mc\n"), &stdout, &stderr); code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "(mc) update move destination") {
		t.Error(stdout.String())
	}
	f.text("wc/trunk/g", "1\n2\n")
}
