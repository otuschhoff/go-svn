//go:build integration

package fsfs

import (
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestCopyRootOracle(t *testing.T) {
	admin := testutil.RequireTool(t, "svnadmin", "GOSVN_SVNADMIN")
	mucc := testutil.RequireTool(t, "svnmucc", "GOSVN_SVNMUCC")
	look := testutil.RequireTool(t, "svnlook", "GOSVN_SVNLOOK")
	t.Setenv("LC_ALL", "C")
	ctx := t.Context()
	type result struct{ tree, log, root, branch string }
	build := func(t *testing.T, writer string) result {
		check := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		run := func(tool string, args ...string) string {
			t.Helper()
			cmd := exec.Command(tool, args...) //nolint:gosec // integration test invokes local svn tool
			cmd.Stdin = strings.NewReader("modified")
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%s %v: %v: %s", tool, args, err, out)
			}
			return string(out)
		}
		dir := filepath.Join(t.TempDir(), "repo")
		u := (&url.URL{Scheme: "file", Path: dir}).String()
		commit := func(actions string) {
			run(mucc, append([]string{"-U", u, "-m", "test", "--"}, strings.Fields(actions)...)...)
		}
		base := svn.Revnum(0)
		if writer == "Go" {
			_, err := Create(ctx, dir, CreateOptions{})
			check(err)
		} else {
			run(admin, "create", dir)
			commit("mkdir trunk put /dev/null trunk/f")
			commit("cp 1 trunk branch")
			base = 2
		}
		if writer == "reference" {
			commit("put - branch/f mkdir other")
		} else {
			store, err := Open(ctx, dir)
			check(err)
			for ; base < 3; base++ {
				txn, err := store.BeginTxn(ctx, base)
				check(err)
				root, err := txn.Root(ctx)
				check(err)
				switch base {
				case 0:
					check(root.MakeDir(ctx, "/trunk"))
					check(root.MakeFile(ctx, "/trunk/f"))
				case 1:
					check(root.Copy(ctx, 1, "/trunk", "/branch"))
				case 2:
					check(root.ApplyText(ctx, "/branch/f", strings.NewReader("modified")))
					check(root.MakeDir(ctx, "/other"))
				case svn.InvalidRevnum:
					t.Fatalf("unexpected invalid revnum")
				}
				_, err = txn.Commit(ctx, nil, false)
				check(err)
			}
		}
		raw, err := os.ReadFile(filepath.Join(dir, "db/revs/0/3")) //nolint:gosec // test repository path under t.TempDir()
		check(err)
		header := func(path string) string {
			_, tail, ok := strings.Cut(string(raw), "cpath: "+path+"\n")
			if !ok {
				t.Fatalf("missing %s node", path)
			}
			fields, _, _ := strings.Cut(tail, "\n\n")
			for line := range strings.SplitSeq(fields, "\n") {
				if line == "" {
					break
				}
				if strings.HasPrefix(line, "copyroot: ") {
					return line
				}
			}
			return ""
		}
		tree := run(look, "tree", "--show-ids", dir)
		// Item indexes and local node counters depend on allocation order.
		// Preserve node identity across paths, copy IDs and revision numbers.
		nodes := map[string]string{}
		tree = regexp.MustCompile(`<([^.]*)\.([^/]+)/[0-9]+>`).ReplaceAllStringFunc(tree, func(id string) string {
			node, rest, _ := strings.Cut(id, ".")
			if _, ok := nodes[node]; !ok {
				nodes[node] = strconv.Itoa(len(nodes))
			}
			_, origin, _ := strings.Cut(node, "-")
			copyRev, _, _ := strings.Cut(rest, "/")
			return "<" + nodes[node] + "-" + origin + "." + copyRev + ">"
		})
		log := run("svn", "log", "-v", "-q", "--stop-on-copy", u+"/branch")
		run(admin, "verify", dir)
		return result{tree, log, header("/"), header("/branch")}
	}
	want := build(t, "reference")
	for _, writer := range []string{"Apache-then-Go", "Go"} {
		t.Run(writer, func(t *testing.T) {
			got := build(t, writer)
			metadata := regexp.MustCompile(`(?m)^(r\d+) \|.*$`)
			if metadata.ReplaceAllString(got.log, "$1") != metadata.ReplaceAllString(want.log, "$1") {
				t.Errorf("log:\n%sreference:\n%s", got.log, want.log)
			}
			if got.tree != want.tree {
				t.Errorf("tree:\n%sreference:\n%s", got.tree, want.tree)
			}
			if got.root != want.root || got.branch != want.branch {
				t.Errorf("root/branch %q %q, want %q %q", got.root, got.branch, want.root, want.branch)
			}
		})
	}
}
