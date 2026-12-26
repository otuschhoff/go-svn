package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/repos"
)

// The messages are those of svn 1.15.0 with a file:// URL.
func TestLockErrors(t *testing.T) {
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	u := repo.URL()
	t.Chdir(t.TempDir())
	runCLI(t, "mkdir", "-mx", u+"/d")
	runCLI(t, "co", u, "wc")
	for _, name := range []string{"wc/a", "wc/b"} {
		if err = os.WriteFile(name, []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runCLI(t, "add", "wc/a", "wc/b")
	runCLI(t, "ci", "-mx", "wc")
	runCLI(t, "up", "wc")
	runCLI(t, "co", u, "stale")
	runCLI(t, "lock", "--username", "one", "wc/a")
	runCLI(t, "lock", "--username", "one", "stale/b")
	runCLI(t, "cp", "wc/a", "wc/copy")
	runCLI(t, "unlock", "--force", u+"/b")
	copied, err := filepath.Abs("wc/copy")
	if err != nil {
		t.Fatal(err)
	}
	uuid, err := repo.UUID(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"lock", "stale/a"}, "warning: W160035: Path '/a' is already locked by user 'one' in filesystem '" + uuid + "'"},
		{[]string{"lock", u + "/d"}, "warning: W160017: '/d' is not a file in filesystem '" + uuid + "'"},
		{[]string{"lock", u + "/none"}, "warning: W160013: Path '/none' doesn't exist in HEAD revision"},
		{[]string{"unlock", "stale/b"}, "warning: W160040: No lock on path '/b' in filesystem '" + uuid + "'"},
		{[]string{"unlock", "--username", "two", u + "/a"}, "warning: W160039: User 'two' is trying to use a lock owned by 'one' in filesystem '" + uuid + "'"},
		{[]string{"unlock", "--force", "wc/copy"}, "E155010: The node '" + copied + "' was not found."},
		{[]string{"lock", "--force", "wc/copy"}, "E155010: The node '" + copied + "' was not found."},
		{[]string{"unlock", "wc/d"}, "is not a file"},
		{[]string{"unlock", u + "/b"}, "E195013: 'b' is not locked"},
		{[]string{"unlock", u + "/none"}, "E195013: 'none' is not locked"},
	} {
		var stdout, stderr bytes.Buffer
		if code := run(t.Context(), append([]string{"--non-interactive"}, tt.args...), strings.NewReader(""), &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), tt.want) {
			t.Errorf("%q: exit %d, %s\nwant: %s", tt.args, code, stderr.String(), tt.want)
		}
	}
	if got := runCLI(t, "info", u+"/a"); !strings.Contains(got, "Lock Owner: one") {
		t.Errorf("a command for the copy changed the lock of the source:\n%s", got)
	}
}
