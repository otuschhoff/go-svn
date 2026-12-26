//go:build integration

package repos_test

import (
	"fmt"
	"maps"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/ra/ralocal"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
)

func apacheHistoryRepo(t *testing.T) *repos.Repository {
	admin := testutil.RequireTool(t, "svnadmin", "GOSVN_SVNADMIN")
	mucc := testutil.RequireTool(t, "svnmucc", "GOSVN_SVNMUCC")
	dir := filepath.Join(t.TempDir(), "repo")
	if out, err := exec.Command(admin, "create", dir).CombinedOutput(); err != nil { //nolint:gosec // integration test invokes local svnadmin
		t.Fatalf("svnadmin create: %v: %s", err, out)
	}
	repo, err := repos.Open(t.Context(), dir)
	mustHistory(t, err)
	for i, action := range []string{"mkdir other", "mkdir old put - old/f", "put - old/f", "cp 3 old copy", "rm old", "mkdir old put - old/f"} {
		cmd := exec.Command(mucc, append([]string{"-U", repo.URL(), "-m", "history", "--"}, strings.Fields(action)...)...) //nolint:gosec // integration test invokes local svnmucc
		cmd.Stdin = strings.NewReader(strconv.Itoa(i + 1))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("svnmucc %s: %v: %s", action, err, out)
		}
	}
	return repo
}

func TestLocationHistoryOracle(t *testing.T) {
	tool := testutil.RequireTool(t, "svn", "GOSVN_SVN")
	t.Setenv("LC_ALL", "C")
	ctx := t.Context()
	for writer, build := range map[string]func(*testing.T) *repos.Repository{"Apache": apacheHistoryRepo, "Go": historyRepo} {
		t.Run(writer, func(t *testing.T) {
			repo := build(t)
			session, err := ralocal.NewSession(repo, repo.URL(), repo.URL())
			mustHistory(t, err)
			for _, name := range []string{"old", "old/f", "copy", "copy/f"} {
				// svn info reports ^/path for each operative revision of URL@6.
				// Strip ^ for locations; expand inclusive, repo-relative segments to the same map.
				// A missing location must be absent from both maps, not an empty path.
				want := map[svn.Revnum]string{}
				for _, rev := range historyRevs {
					out, err := exec.Command(tool, "info", "--show-item", "relative-url", repo.URL()+"/"+name+"@6", "-r", fmt.Sprint(rev)).CombinedOutput() //nolint:gosec // integration test invokes local svn
					if err != nil {
						if !strings.Contains(string(out), "E195012") {
							t.Fatalf("svn info %s@6 -r %d: %v: %s", name, rev, err, out)
						}
						continue
					}
					want[rev] = strings.TrimPrefix(strings.TrimSpace(string(out)), "^")
				}
				got, err := session.GetLocations(ctx, name, 6, historyRevs)
				mustHistory(t, err)
				if !maps.Equal(got, want) {
					t.Errorf("%s locations %v, svn info %v", name, got, want)
				}
				for _, bounds := range [][2]svn.Revnum{{6, 0}, {5, 1}, {4, 3}, {1, 0}} {
					start, end := bounds[0], bounds[1]
					segments := map[svn.Revnum]string{}
					err = session.GetLocationSegments(ctx, name, 6, start, end, func(s ra.LocationSegment) error {
						for r := s.RangeStart; r <= s.RangeEnd; r++ {
							segments[r] = "/" + s.Path
						}
						return nil
					})
					mustHistory(t, err)
					expected := maps.Clone(want)
					maps.DeleteFunc(expected, func(r svn.Revnum, _ string) bool { return r < end || r > start })
					if !maps.Equal(segments, expected) {
						t.Errorf("%s %d:%d segments %v, svn info %v", name, start, end, segments, expected)
					}
				}
			}
		})
	}
}
