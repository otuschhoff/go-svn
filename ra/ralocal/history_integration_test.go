//go:build integration

package ralocal

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/internal/testutil/servers"
	"github.com/otuschhoff/go-svn/ra"
	_ "github.com/otuschhoff/go-svn/rasvn"
	"github.com/otuschhoff/go-svn/svn"
)

func TestHistorySvnserve(t *testing.T) {
	admin := testutil.RequireTool(t, "svnadmin", "GOSVN_SVNADMIN")
	serve := testutil.RequireTool(t, "svnserve", "GOSVN_SVNSERVE")
	dumps, err := filepath.Glob("../../testdata/repos/*.dump")
	if err != nil || len(dumps) == 0 {
		t.Fatalf("fixture dumps: %v", err)
	}
	for _, dump := range append(dumps, "history") {
		t.Run(filepath.Base(dump), func(t *testing.T) {
			base := t.TempDir()
			dir := filepath.Join(base, "repo")
			runCommand(t, base, admin, "create", dir)
			load := historyLoader(t, admin, dir)
			if dump == "history" {
				buildHistory(t, base, dir, load)
			} else {
				data, err := os.ReadFile(dump) //nolint:gosec // integration test fixture dump path
				if err != nil {
					t.Fatal(err)
				}
				load(data)
			}
			server := servers.StartSvnserve(t, base, servers.SvnserveOptions{Path: serve})
			defer server.Close()
			open := func(url string) ra.Session {
				s, _, err := ra.Open(t.Context(), url, nil)
				if err != nil {
					t.Fatal(err)
				}
				return s
			}
			apache := open(server.URL + "repo")
			defer func() { _ = apache.Close() }()
			local := open(fileURL(dir))
			defer func() { _ = local.Close() }()
			compareHistory(t, apache, local, dump == "history")
		})
	}
}

func historyLoader(t *testing.T, admin, dir string) func([]byte) {
	return func(data []byte) {
		cmd := exec.Command(admin, "load", "--quiet", dir) //nolint:gosec // integration test invokes local svnadmin
		cmd.Stdin = bytes.NewReader(data)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("load: %v: %s", err, out)
		}
	}
}

func buildHistory(t *testing.T, base, dir string, load func([]byte)) {
	commit := func(args ...string) {
		runCommand(t, base, "svnmucc", append([]string{"-U", fileURL(dir), "--with-revprop", "test:id=custom", "-m", args[0]}, args...)...)
	}
	for _, name := range []string{"one", "two", "three"} {
		if err := os.WriteFile(filepath.Join(base, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	commit("mkdir", "trunk", "put", "one", "trunk/f", "put", "one", "gone", "put", "one", "again", "put", "one", "two%20%20spaces")
	commit("cp", "1", "trunk", "branch", "cp", "1", "trunk/f", "copy", "put", "two", "copy", "cp", "1", "two%20%20spaces", "another%20copy")
	commit("put", "two", "branch/f", "propset", "test:p", "v", "branch/f", "rm", "gone", "rm", "again")
	commit("put", "three", "branch/f", "propdel", "test:p", "branch/f", "put", "two", "again")
	commit("put", "three", "trunk/f", "propset", "svn:mergeinfo", "/branch:3-4", "trunk")
	commit("rm", "again", "cp", "2", "copy", "again", "cp", "1", "trunk", "old")
	commit("propset", "svn:mergeinfo", "/branch:3", "trunk", "put", "two", "trunk/f")
	commit("cp", "2", "branch", "nested", "propset", "svn:mergeinfo", "/trunk:5", "nested", "put", "three", "nested/f")
	// A merge on an existing directory exposes nested children (r9 -> r5 -> r4, r3).
	commit("propset", "svn:mergeinfo", "/trunk:5", "old", "put", "three", "old/f")
	// Editing a revprop alone cannot create a revision; load a revision with only a property block.
	props := "K 7\ntest:id\nV 5\nempty\nPROPS-END\n"
	load([]byte(fmt.Sprintf("SVN-fs-dump-format-version: 2\n\nRevision-number: 10\nProp-content-length: %d\nContent-length: %d\n\n%s\n", len(props), len(props), props)))
}

func compareHistory(t *testing.T, a, b ra.Session, extra bool, denied ...string) {
	ctx := t.Context()
	head, err := a.LatestRevision(ctx)
	if err != nil {
		t.Fatal(err)
	}
	check := func(args string, call func(ra.Session) (any, error)) {
		t.Helper()
		run := func(s ra.Session) any {
			v, callErr := call(s)
			if callErr != nil {
				if c, ok := svn.ErrorCode(callErr); ok {
					return fmt.Sprintf("error %d", c)
				}
				t.Fatalf("%s: %v", args, callErr)
			}
			return v
		}
		want, got := run(a), run(b)
		if !reflect.DeepEqual(want, got) {
			format := func(v any) string {
				data, marshalErr := json.Marshal(v)
				if marshalErr != nil {
					t.Fatal(marshalErr)
				}
				return string(data)
			}
			t.Errorf("%s %s Apache=%s Go=%s", filepath.Base(t.Name()), args, format(want), format(got))
		}
	}
	var revs []svn.Revnum
	props := map[svn.Revnum]svn.Props{}
	for r := svn.Revnum(0); r <= head; r++ {
		revs = append(revs, r)
		check(fmt.Sprintf("RevProps %d", r), func(s ra.Session) (any, error) {
			p, e := s.RevProps(ctx, r)
			if s == a {
				props[r] = p
			}
			return p, e
		})
		for _, key := range []string{"svn:date", "svn:author", "svn:log", "test:id", "absent"} {
			check(fmt.Sprintf("RevProp %d %s", r, key), func(s ra.Session) (any, error) { v, ok, e := s.RevProp(ctx, r, key); return []any{v, ok}, e })
		}
	}
	paths := []string{"", "trunk", "absent"}
	err = a.Log(ctx, ra.LogOptions{Start: head, End: 0, DiscoverChangedPaths: true}, func(e *svn.LogEntry) error {
		for _, p := range e.ChangedPaths {
			paths = append(paths, strings.TrimPrefix(p.Path, "/"))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if extra {
		paths = append(paths, "old/f")
	}
	paths = append(paths, denied...)
	slices.Sort(paths)
	paths = slices.Compact(paths)
	log := func(o ra.LogOptions) {
		check(fmt.Sprintf("Log paths=%q %d:%d limit=%d strict=%t changes=%t merged=%t props=%#v", o.Paths, o.Start, o.End, o.Limit, o.StrictNodeHistory, o.DiscoverChangedPaths, o.IncludeMerged, o.RevProps), func(s ra.Session) (any, error) {
			var entries []svn.LogEntry
			err := s.Log(ctx, o, func(e *svn.LogEntry) error {
				slices.SortFunc(e.ChangedPaths, func(x, y svn.ChangedPath) int { return strings.Compare(x.Path, y.Path) })
				if len(e.ChangedPaths) == 0 {
					e.ChangedPaths = nil
				}
				if s == a {
					// rasvn.Session.Log synthesizes absent author/log as empty and reformats the wire date.
					raw := props[e.Revision]
					for _, k := range []string{"svn:author", "svn:log"} {
						if _, ok := raw[k]; !ok && len(e.RevProps[k]) == 0 {
							delete(e.RevProps, k)
						}
					}
					if date, ok := e.RevProps["svn:date"]; ok && string(date) == strings.TrimSpace(string(raw["svn:date"])) {
						e.RevProps["svn:date"] = raw["svn:date"]
					}
				}
				entries = append(entries, *e)
				return nil
			})
			return entries, err
		})
	}
	for _, p := range paths {
		for _, peg := range revs[1:] {
			check(fmt.Sprintf("GetLocations %q %d %v", p, peg, revs), func(s ra.Session) (any, error) { return s.GetLocations(ctx, p, peg, revs) })
			check(fmt.Sprintf("GetDeletedRev %q %d:%d", p, peg, head), func(s ra.Session) (any, error) {
				r, e := s.GetDeletedRev(ctx, p, peg, head)
				// libsvn_ra_svn/client.c:3128-3138 translates this wire error to an invalid revision; Go rasvn does not.
				if s == a && errors.Is(e, svn.ErrEntryMissingRevision) {
					return svn.InvalidRevnum, nil
				}
				return r, e
			})
			for _, bounds := range [][2]svn.Revnum{{peg, 0}, {peg - 1, 0}, {peg, peg}} {
				check(fmt.Sprintf("GetLocationSegments %q %d %d:%d", p, peg, bounds[0], bounds[1]), func(s ra.Session) (any, error) {
					var seg []ra.LocationSegment
					e := s.GetLocationSegments(ctx, p, peg, bounds[0], bounds[1], func(v ra.LocationSegment) error { seg = append(seg, v); return nil })
					return seg, e
				})
			}
		}
		for _, bounds := range [][2]svn.Revnum{{0, -1}, {-1, -1}, {head, 0}, {1, 2}, {head - 1, head}, {head, head}, {2, head}, {0, head - 1}} {
			// rev_hunt.c:svn_repos_get_file_revs2 asserts a nonempty forward
			// mainline. svnserve aborts instead of replying for denied files.
			if slices.Contains(denied, p) && resolve(bounds[0], head) <= resolve(bounds[1], head) {
				continue
			}
			for _, merged := range []bool{false, true} {
				check(fmt.Sprintf("GetFileRevs %q %d:%d merged=%t", p, bounds[0], bounds[1], merged), func(s ra.Session) (any, error) { return historyFiles(ctx, s, p, bounds[0], bounds[1], merged) })
			}
		}
		for _, o := range []ra.LogOptions{
			{Start: head, End: 1, IncludeMerged: true, DiscoverChangedPaths: true},
			{Start: 1, End: 2},
			{Start: 0, End: head, DiscoverChangedPaths: true},
			{Start: head, End: 0, DiscoverChangedPaths: true},
			{Start: -1, End: 0, Limit: 1, StrictNodeHistory: true, RevProps: []string{}},
			{Start: 0, End: -1, Limit: 2, RevProps: []string{"svn:author", "test:id"}},
			{Start: head, End: 0, StrictNodeHistory: true},
			{Start: head, End: head},
			{Start: -1, End: -1},
			{Start: head + 1, End: 0},
			{Start: head, End: 0, IncludeMerged: true, DiscoverChangedPaths: true},
			{Start: 0, End: head, IncludeMerged: true},
			{Start: head, End: 0, IncludeMerged: true, Limit: 1},
		} {
			o.Paths = []string{p}
			log(o)
		}
	}
	if extra {
		for _, p := range []string{"old", "trunk", "nested", ""} {
			log(ra.LogOptions{Paths: []string{p}, Start: head, End: 5, IncludeMerged: true, DiscoverChangedPaths: true, StrictNodeHistory: true})
			log(ra.LogOptions{Paths: []string{p}, Start: 0, End: head, IncludeMerged: true, DiscoverChangedPaths: true})
		}
		log(ra.LogOptions{Paths: []string{"trunk", "branch"}, Start: head, End: 0, IncludeMerged: true})
	}
	for _, ps := range [][]string{nil, {"trunk", "branches"}, {"trunk", "absent"}} {
		log(ra.LogOptions{Paths: ps, Start: head, End: 0, DiscoverChangedPaths: true})
		log(ra.LogOptions{Paths: ps, Start: 0, End: head, IncludeMerged: true})
	}
}

func historyFiles(ctx context.Context, s ra.Session, p string, start, end svn.Revnum, merged bool) (any, error) {
	var out []any
	var content []byte
	err := s.GetFileRevs(ctx, p, start, end, merged, func(_ context.Context, f ra.FileRevision) error {
		if f.Delta != nil {
			var buf bytes.Buffer
			if _, e := delta.Apply(bytes.NewReader(content), &buf, f.Delta, nil); e != nil {
				return e
			}
			content = buf.Bytes()
			f.Delta = nil
		}
		out = append(out, f, fmt.Sprintf("%x", sha256.Sum256(content)))
		return nil
	})
	return out, err
}
