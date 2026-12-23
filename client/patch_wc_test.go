package client_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/client"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	"github.com/otuschhoff/go-svn/wc"
)

func TestPatchWorkingCopy(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := t.TempDir()
	repo, err := repos.Create(ctx, filepath.Join(d, "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c := client.New(nil)
	root := filepath.Join(d, "wc")
	if _, err = c.Checkout(ctx, repo.URL(), root, svn.InvalidRevnum, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	patch := filepath.Join(d, "change.patch")
	file := filepath.Join(root, "file")
	write := func(s string) {
		t.Helper()
		if writeErr := os.WriteFile(patch, []byte(s), 0o600); writeErr != nil {
			t.Fatal(writeErr)
		}
	}
	check := func(path, want string) {
		t.Helper()
		if data, readErr := os.ReadFile(path); readErr != nil || string(data) != want { //nolint:gosec // the test names the file
			t.Fatalf("%s: %q, %v", path, data, readErr)
		}
	}
	apply := func(options client.PatchOptions) {
		t.Helper()
		if err = c.Patch(ctx, patch, root, options); err != nil {
			t.Fatal(err)
		}
	}
	write("--- /dev/null\n+++ file\n@@ -0,0 +1 @@\n+before\n")
	if err = c.Patch(ctx, patch, root, client.PatchOptions{Strip: 2}); !errors.Is(err, svn.ErrClientPatchBadStripCount) {
		t.Fatalf("strip: %v", err)
	}
	apply(client.PatchOptions{DryRun: true})
	if _, err = os.Lstat(file); !os.IsNotExist(err) {
		t.Fatalf("dry run created file: %v", err)
	}
	apply(client.PatchOptions{})
	check(file, "before\n")
	write("--- a/file\n+++ b/file\n@@ -1 +1 @@\n-before\n+after\n\nProperty changes on: file\nAdded: p\n## -0,0 +1 ##\n+value\n\\ No newline at end of property\n")
	apply(client.PatchOptions{Strip: 1})
	check(file, "after\n")
	properties, err := c.PropList(ctx, file, client.PropertyOptions{})
	if err != nil || string(properties["p"]) != "value" {
		t.Fatal(properties, err)
	}
	apply(client.PatchOptions{Strip: 1, ReverseDiff: true})
	check(file, "before\n")
	write("--- file\n+++ file\n@@ -1 +1 @@\n-wrong\n+after\n--- /dev/null\n+++ ../outside\n@@ -0,0 +1 @@\n+bad\n--- /dev/null\n+++ .svn/bad\n@@ -0,0 +1 @@\n+bad\n")
	skipped := 0
	apply(client.PatchOptions{Notify: func(n notify.Notify) {
		if n.Action == notify.ActionSkip {
			skipped++
		}
	}})
	if skipped != 2 {
		t.Fatal(skipped)
	}
	check(file, "before\n")
	check(file+".svnpatch.rej", "--- file\n+++ file\n@@ -1,1 +1,1 @@\n-wrong\n+after\n")
	for _, path := range []string{filepath.Join(d, "outside"), filepath.Join(root, ".svn", "bad")} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("unsafe patch target %s: %v", path, err)
		}
	}
}
