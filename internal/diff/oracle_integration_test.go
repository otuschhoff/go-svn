//go:build integration

package diff

import (
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

func TestApacheBatch(t *testing.T) {
	root := t.TempDir()
	run := func(name string, args ...string) string {
		cmd := exec.Command(testutil.RequireTool(t, name, "GOSVN_"+strings.ToUpper(name)), args...) //nolint:gosec // integration test invokes local svn tool
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "LC_ALL=C")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v: %s", cmd.Args, err, out)
		}
		return string(out)
	}
	run("svnadmin", "create", "repo")
	u, err := svnpath.DirentToFileURL(filepath.Join(root, "repo"))
	if err != nil {
		t.Fatal(err)
	}
	run("svn", "co", u, "wc")
	rng := rand.New(rand.NewPCG(29, 0)) //nolint:gosec // G404: deterministic PRNG for reproducible diff oracle corpus
	sample := func() string {
		var b strings.Builder
		for n := rng.IntN(15); n > 0; n-- {
			b.WriteString([]string{"a\n", "b\n", "c\n", "a \n", "a\r\n", "\tb\n", "\n"}[rng.IntN(7)])
		}
		return b.String()
	}
	pairs := map[string][2]string{"tie": {"a\nb\n", "b\na\n"}, "cr": {"a\rb\r", "b\ra\r"}, "end": {"a\n", "a"}}
	pairs["merge"] = [2]string{"a\nb\nc\nd\n", "b\na\nc\nd\n"}
	pairs["suffix"] = [2]string{"a\nb\n" + strings.Repeat("b\n", 80), "b\na\n" + strings.Repeat("b\n", 80)}
	for i := range 400 {
		pairs[fmt.Sprintf("f%03d", i)] = [2]string{sample(), sample()}
	}
	write := func(side int) {
		for name, p := range pairs {
			if err := os.WriteFile(filepath.Join(root, "wc", name), []byte(p[side]), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	write(0)
	run("svn", "add", "--force", "wc")
	run("svn", "ci", "-m", "base", "wc")
	write(1)
	for _, tc := range []struct {
		flags string
		opts  Options
	}{{"", Options{}}, {"-b", Options{IgnoreSpaceChange: true}}, {"-w --ignore-eol-style", Options{IgnoreAllSpace: true, IgnoreEOL: true}}} {
		args := []string{"diff", "wc"}
		if tc.flags != "" {
			args = append(args, "-x", tc.flags)
		}
		wants := map[string]string{}
		for _, part := range strings.Split(run("svn", args...), "Index: wc/")[1:] {
			name, _, _ := strings.Cut(part, "\n")
			if i := strings.Index(part, "@@"); i >= 0 {
				wants[name] = part[i:]
			} else {
				t.Fatalf("missing hunk: %s", part)
			}
		}
		for name, p := range pairs {
			got := strings.TrimPrefix(string(Unified([]byte(p[0]), []byte(p[1]), "a", "b", tc.opts)), "--- a\n+++ b\n")
			if got != wants[name] {
				t.Fatalf("%s %s %q: got %q want %q", tc.flags, name, p, got, wants[name])
			}
		}
	}

	run("svn", "ci", "-m", "swap", "wc/tie", "wc/merge")
	origins := CarryOrigins([]byte(pairs["tie"][0]), []byte(pairs["tie"][1]), []int{1, 1}, 2, Options{})
	blame := strings.Split(strings.TrimSpace(run("svn", "blame", "wc/tie")), "\n")
	if len(blame) != len(origins) {
		t.Fatal(blame, origins)
	}
	for i, origin := range origins {
		if strings.Fields(blame[i])[0] != strconv.Itoa(origin) {
			t.Fatalf("svn blame %q vs %v", blame, origins)
		}
	}
}
