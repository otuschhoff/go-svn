//go:build integration

package repos

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestHookOracle(t *testing.T) {
	for _, tool := range []string{"svn", "svnadmin"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed", tool)
		}
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "repo")
	if out, err := exec.Command("svnadmin", "create", path).CombinedOutput(); err != nil { //nolint:gosec // integration test invokes local svnadmin
		t.Fatalf("svnadmin create: %v: %s", err, out)
	}
	repo, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	compare := func(goErr error, args ...string) {
		t.Helper()
		out, err := exec.Command("svn", args...).CombinedOutput() //nolint:gosec // integration test invokes local svn
		code, ok := svn.ErrorCode(goErr)
		if (err == nil) != (goErr == nil) || goErr != nil && (!ok || !bytes.Contains(out, fmt.Appendf(nil, "E%06d:", code))) {
			t.Fatalf("Go: %v (%d); svn %v: %v: %s", goErr, code, args, err, out)
		}
	}
	propset := func() {
		t.Helper()
		err := repo.ChangeRevisionProp(t.Context(), 0, "test:p", []byte("new"), nil, true)
		compare(err, "propset", "--revprop", "-r0", "test:p", "new", repo.URL())
	}
	propset()
	const pre = "pre-revprop-change"
	if runtime.GOOS == "windows" {
		writeHook(t, path, pre+".bat", "@exit 1\r\n")
	} else {
		writeHook(t, path, pre, "#!/bin/sh\nexit 1\n")
	}
	propset()
	testutil.InstallAcceptingHook(t, path, pre)
	propset()
	if runtime.GOOS == "windows" {
		return
	}
	hook := filepath.Join(path, "hooks", pre)
	if err := os.Chmod(hook, 0o644); err != nil {
		t.Fatal(err)
	}
	propset()
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing", hook); err != nil {
		t.Fatal(err)
	}
	propset()
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(hook, 0o755); err != nil {
		t.Fatal(err)
	}
	propset()
	wc := filepath.Join(dir, "wc")
	compare(nil, "checkout", repo.URL(), wc)
	compare(nil, "mkdir", filepath.Join(wc, "child"))
	if err := os.WriteFile(filepath.Join(path, "hooks", "pre-commit"), []byte("#!/bin/sh\nexit 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	compare(commitHookFile(t.Context(), repo, nil), "commit", "-m", "hook test", wc)
}
