package authz

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
)

const evalDir = "../../testdata/authz/eval/"

var updateAuthz = flag.Bool("update-authz-golden", false, "regenerate authz evaluation results with svnauthz")

type evaluation struct{ name, paths string }

var evaluations = []evaluation{
	{"inherit", "/docs /private /private/x /private/open /private/open/edit /private/open/edit/x"},
	{"tokens", "/guest /guest/x /team /except"},
	{"groups", "/src /src/test /incoming /else"},
	{"repos", "/src /src/lib /src/lib/x /else"},
	// Subversion's section parser stops at the first ']', even in [abc].
	{"glob", "/src /src/x /src/pre /src/pre.tmp /src/x.tmp /src/a*b /src/q?1 /src/a /src/[abc"},
	{"deep", "/hidden /lib /lib/old /lib/old/x /lib/public /lib/a/b/public /lib/a/public/data /lib/public/a/data /a/b/hidden/x"},
	{"external", "/edit /edit/x /new /else"},
}

func oracle(t *testing.T, tool, name, repo, user, path string, recursive bool) string {
	t.Helper()
	args := []string{"accessof"}
	if repo != "" {
		args = append(args, "--repository="+repo)
	}
	if user != "" {
		args = append(args, "--username="+user)
	}
	if path != "" {
		args = append(args, "--path="+path)
	}
	if recursive {
		args = append(args, "-R")
	}
	if name == "external" {
		args = append(args, "--groups-file="+evalDir+name+".groups")
	}
	cmd := exec.Command(tool, append(args, evalDir+name+".authz")...) //nolint:gosec // test-selected svnauthz and fixed oracle queries
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	result := strings.TrimSpace(string(out))
	if err != nil || (result != "rw" && result != "r" && result != "no") {
		t.Fatalf("%s: %v: %q %s", cmd, err, out, &stderr)
	}
	return result
}

type query struct {
	repo, user, path string
	flag             Access
}

func (tc evaluation) queries() []query {
	var rows []query
	paths := append([]string{"", "/"}, strings.Fields(tc.paths)...)
	for _, repo := range []string{"", "proj"} {
		for _, user := range []string{"", "alice", "bob", "unknown"} {
			for _, path := range paths {
				rows = append(rows, query{repo, user, path, None})
				if path != "" { // svnauthz requires --path with -R.
					rows = append(rows, query{repo, user, path, Recursive})
				}
			}
		}
	}
	return rows
}

func (q query) row(result string) string {
	return fmt.Sprintf("%q %q %q %t %s", q.repo, q.user, q.path, q.flag == Recursive, result)
}

func (q query) check(t *testing.T, a *Authz) string {
	t.Helper()
	r := a.Check(q.repo, q.path, q.user, Read|q.flag)
	w := a.Check(q.repo, q.path, q.user, Write|q.flag)
	if q.path == "" && (a.Check(q.repo, "", q.user, Read|Recursive) != r || a.Check(q.repo, "", q.user, Write|Recursive) != w) {
		t.Errorf("%+v: recursive changed any-path access", q)
	}
	if w && !r {
		t.Errorf("%+v: write without read", q)
	}
	if w {
		return "rw"
	}
	if r {
		return "r"
	}
	return "no"
}

func TestAccessOracle(t *testing.T) {
	tool, _ := testutil.FindTool("svnauthz", "GOSVN_SVNAUTHZ")
	if *updateAuthz && tool == "" {
		t.Fatal("svnauthz required for regeneration")
	}
	for _, tc := range evaluations {
		t.Run(tc.name, func(t *testing.T) {
			var groups io.Reader
			if tc.name == "external" {
				groups = strings.NewReader(fixture(t, "eval/external.groups"))
			}
			a, err := Parse(strings.NewReader(fixture(t, "eval/"+tc.name+".authz")), groups)
			if err != nil {
				t.Fatal(err)
			}
			rows := tc.queries()
			live := func(t *testing.T) []string {
				results := make([]string, len(rows))
				for i, q := range rows {
					results[i] = q.row(oracle(t, tool, tc.name, q.repo, q.user, q.path, q.flag == Recursive))
				}
				return results
			}
			file := tc.name + ".golden"
			if *updateAuthz {
				data := strings.Join(live(t), "\n") + "\n"
				if err := os.WriteFile(evalDir+file, []byte(data), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			want := strings.Split(strings.TrimSuffix(fixture(t, "eval/"+file), "\n"), "\n")
			if len(want) != len(rows) {
				t.Fatalf("%d golden rows, want %d", len(want), len(rows))
			}
			got := make([]string, len(rows))
			for i, q := range rows {
				got[i] = q.row(q.check(t, a))
				if got[i] != want[i] {
					t.Errorf("got %s; want %s", got[i], want[i])
				}
			}
			if !*updateAuthz {
				t.Run("live", func(t *testing.T) {
					if tool == "" {
						t.Skip("svnauthz not installed")
					}
					for i, result := range live(t) {
						if got[i] != result {
							t.Errorf("got %s; svnauthz %s", got[i], result)
						}
					}
				})
			}
		})
	}
}

func FuzzCheck(f *testing.F) {
	for _, tc := range evaluations {
		data := fixture(f, "eval/"+tc.name+".authz")
		if tc.name == "external" {
			data = fixture(f, "eval/external.groups") + data
		}
		for i, path := range strings.Fields(tc.paths) {
			f.Add([]byte(data), path, []string{"alice", "bob", "", "unknown"}[i%4])
		}
	}
	f.Fuzz(func(t *testing.T, data []byte, path, user string) {
		a, err := Parse(bytes.NewReader(data), nil)
		if err != nil {
			return
		}
		r, w := a.Check("proj", path, user, Read), a.Check("proj", path, user, Write)
		rr, rw := a.Check("proj", path, user, Recursive|Read), a.Check("proj", path, user, Recursive|Write)
		if w && !r || rr && !r || rw && (!rr || !w) {
			t.Fatalf("read=%t write=%t recursive read=%t write=%t", r, w, rr, rw)
		}
	})
}
