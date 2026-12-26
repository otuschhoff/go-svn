//go:build integration

package svnproto

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/mergeinfo"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

func historyFixture(t *testing.T) *Server {
	s := readFixture(t)
	root := s.Locator.Root
	u, err := svnpath.DirentToFileURL(filepath.Join(root, "repo"))
	if err != nil {
		t.Fatal(err)
	}
	run := func(cmd string, args ...string) {
		c := exec.CommandContext(t.Context(), cmd, args...) //nolint:gosec // integration test invokes local svn tool
		c.Dir = root
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("%v: %v: %s", args, err, out)
		}
	}
	commit := func(msg string, args ...string) {
		run("svnmucc", append([]string{"-U", u, "--username", "alice", "-m", msg}, args...)...)
	}
	commit("branch", "cp", "1", "d", "branch", "cp", "1", "d", "nested")
	if err := os.WriteFile(filepath.Join(root, "small"), []byte("hello\nworld\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	commit("edit", "--with-revprop", "extra=custom", "put", "small", "d/f")
	commit("merge", "put", "small", "branch/f", "propset", "svn:mergeinfo", "/d:3", "branch")
	commit("move", "mv", "branch/f", "branch/new")
	commit("property", "propdel", "p", "branch/new", "propset", "svn:mergeinfo", "/branch:4", "nested")
	run("svn", "lock", "--username", "alice", "-m", "reserved", u+"/branch/new")
	return s
}

func TestApacheHistory(t *testing.T) {
	s := historyFixture(t)
	a, b := readServers(t, s)
	for _, cmd := range []string{
		"log -v ROOT",
		"log -g ROOT/branch",
		"log --xml --with-all-revprops ROOT",
		"ls -v -R ROOT",
		"blame ROOT/branch/new",
		"blame -g ROOT/branch/new",
		"info ROOT/branch/new",
		"mergeinfo ROOT/d ROOT/branch",
		"propget -v --show-inherited-props inherited ROOT/branch/new",
		"cat -r 1 ROOT/branch/new@HEAD",
	} {
		t.Run(cmd, func(t *testing.T) { compareCLI(t, a, b, cmd) })
	}
	t.Run("rasvn", func(t *testing.T) {
		ctx := t.Context()
		read := func(root string) map[string]any {
			session, _, err := ra.Open(ctx, root, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = session.Close() }()
			results := map[string]any{}
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(root, err)
				}
			}
			const name = "branch/new"
			results["locations"], err = session.GetLocations(ctx, name, 6, []svn.Revnum{1, 2, 4, 5, 6})
			check(err)
			var segments []ra.LocationSegment
			check(session.GetLocationSegments(ctx, name, 6, 6, 0, func(seg ra.LocationSegment) error { segments = append(segments, seg); return nil }))
			results["segments"] = segments
			results["deleted"], err = session.GetDeletedRev(ctx, "branch/f", 4, 6)
			check(err)
			results["lock"], err = session.GetLock(ctx, name)
			check(err)
			results["unlocked"], err = session.GetLock(ctx, "d/f")
			check(err)
			results["locks"], err = session.GetLocks(ctx, "", svn.DepthInfinity)
			check(err)
			results["iprops"], err = session.GetInheritedProps(ctx, name, 6)
			check(err)
			results["mergeinfo"], err = session.GetMergeinfo(ctx, []string{"branch"}, 6, mergeinfo.InheritanceExplicit, true)
			check(err)
			var list []svn.Dirent
			check(session.List(ctx, "", 6, []string{"n*", "f"}, svn.DepthInfinity, svn.DirentAll, func(_ string, d *svn.Dirent) error { list = append(list, *d); return nil }))
			results["list"] = list
			for label, opts := range map[string]ra.LogOptions{
				"nested":  {Paths: []string{"nested"}, Start: 6, End: 0, IncludeMerged: true},
				"merged":  {Paths: []string{"branch"}, Start: 6, End: 0, IncludeMerged: true, DiscoverChangedPaths: true},
				"limited": {Paths: []string{name}, Start: 6, End: 0, Limit: 2, RevProps: []string{"svn:log"}},
				"strict":  {Paths: []string{name}, Start: 6, End: 0, StrictNodeHistory: true, RevProps: []string{}},
			} {
				var entries []svn.LogEntry
				check(session.Log(ctx, opts, func(entry *svn.LogEntry) error { entries = append(entries, *entry); return nil }))
				if label == "nested" && (len(entries) < 5 || !entries[0].HasChildren || !entries[1].HasChildren || entries[3].Revision.IsValid() || entries[4].Revision.IsValid()) {
					t.Fatalf("expected r6 -> r4 -> r3 and two end markers: %+v", entries)
				}
				results[label] = entries
			}
			for _, file := range []struct {
				label, path string
				start, end  svn.Revnum
				merged      bool
			}{
				{"file", name, 0, 6, false},
				{"merged-file", name, 0, 6, true},
				{"reverse", name, 6, 0, false},
				{"multi-window", "big", 0, 6, false},
			} {
				// Window boundaries can vary; apply to the previous text as in ra/ralocal/report_integration_test.go.
				var text []byte
				var revisions []any
				var sawMerge bool
				check(session.GetFileRevs(ctx, file.path, file.start, file.end, file.merged, func(_ context.Context, rev ra.FileRevision) error {
					sawMerge = sawMerge || rev.Merged
					if rev.Delta != nil {
						var target bytes.Buffer
						if _, err := delta.Apply(bytes.NewReader(text), &target, rev.Delta, nil); err != nil {
							return err
						}
						text = target.Bytes()
						rev.Delta = nil
					}
					revisions = append(revisions, rev, string(text))
					return nil
				}))
				if sawMerge != file.merged {
					t.Fatalf("%s: saw merged revision = %t", file.label, sawMerge)
				}
				results[file.label] = revisions
			}
			return results
		}
		want, got := read(a), read(b)
		for key, x := range want {
			if !reflect.DeepEqual(x, got[key]) {
				t.Errorf("%s Apache: %v\nGo: %v", key, x, got[key])
			}
		}
	})
}

func TestApacheHistoryWire(t *testing.T) {
	s := historyFixture(t)
	for _, cmd := range []string{
		"log ( ( 6:nested ) ( 6 ) ( 0 ) false false 1 true all-revprops ( ) )",
		"log ( ( 6:branch ) ( 6 ) ( 0 ) false false 0 true all-revprops ( ) )",
		"log ( ( 3:d/f ) ( 3 ) ( 0 ) true false 1 false revprops ( 5:extra ) )",
		"log ( ( 3:d/f ) ( 3 ) ( 0 ) true false )",
		"log ( ( 1:x ) ( 6 ) ( 0 ) false false )",
		"log ( ( 1:x ) ( ) ( 0 ) false false )",
		"log ( ( 1:d ) ( 99 ) ( 0 ) false false )",
		"log ( ( 1:d ) ( 98 ) ( 99 ) false false )",
		"get-locations ( 3:d/f 99 ( 1 ) )",
		"get-locations ( 3:d/f 98 ( 99 ) )",
		"get-locations ( 8:branch/f 4 ( 6 ) )",
		"get-locations ( 1:x 1 ( 6 ) )",
		"get-deleted-rev ( 3:d/f 98 99 )",
		"get-mergeinfo ( ( 1:x ) ( 6 ) nearest-ancestor true )",
		"get-locations ( 3:d/f 6 ( 99 ) )",
		"get-location-segments ( 3:d/f ( 99 ) ( 99 ) ( 0 ) )",
		"get-file-revs ( 3:d/f ( 0 ) ( 99 ) )",
		"get-file-revs ( 3:d/f ( 6 ) ( 0 ) true )",
		"get-file-revs ( 1:x ( ) ( ) )",
		"get-mergeinfo ( ( 1:d ) ( 99 ) explicit true )",
		"get-mergeinfo ( ( 10:branch/new ) ( 6 ) inherited false )",
		"get-mergeinfo ( ( 6:branch ) ( 6 ) nearest-ancestor false )",
		"get-mergeinfo ( ( 6:branch ) ( ) explicit false )",
		"get-iprops ( 3:d/f ( ) )",
		"get-iprops ( 3:d/f ( 99 ) )",
		"get-deleted-rev ( 3:d/f 1 99 )",
		"list ( 1:d ( 99 ) infinity )",
		"list ( 1:d ( 6 ) unknown )",
		"list ( 1:d ( 6 ) immediates ( ) )",
		"get-locks ( 0: ( exclude ) )",
		"get-location-segments ( 3:d/f ( 3 ) ( ) ( ) )",
		"get-location-segments ( 3:d/f ( 3 ) ( 1 ) ( 2 ) )",
		"get-mergeinfo ( ( 0: ) ( 6 ) nearest-ancestor true )",
		"get-mergeinfo ( ( 1:d 1:x ) ( ) inherited false )",
		"get-deleted-rev ( 1:x 1 6 )",
		"get-locations ( 10:branch/new 6 ( 1 ) )", "get-locations ( 1:x 6 ( 1 ) )",
		"get-location-segments ( 10:branch/new ( ) ( ) ( ) )",
		"get-location-segments ( 0: ( ) ( ) ( ) )",
		"get-location-segments ( 1:x ( ) ( ) ( ) )",
		"get-file-revs ( 1:x ( 1 ) ( 6 ) )", "get-file-revs ( 1:d ( 1 ) ( 6 ) )",
		"get-mergeinfo ( ( 6:branch ) ( 6 ) explicit true )", "get-mergeinfo ( ( 1:x ) ( 6 ) explicit false )",
		"get-iprops ( 3:d/f ( 6 ) )", "get-iprops ( 1:x ( 6 ) )",
		"list ( 1:d ( ) infinity )",
		"list ( 1:d ( 6 ) files ( size last-author ) ( 1:f ) )",
		"list ( 1:d ( ) infinity ( kind ) ( ) )",
		"list ( 1:x ( 6 ) empty )",
		"get-deleted-rev ( 8:branch/f 4 6 )", "get-deleted-rev ( 3:d/f 1 6 )",
		"get-lock ( 10:branch/new )",
		"get-lock ( 3:d/f )",
		"get-locks ( 0: )",
		"get-locks ( 0: ( files ) )",
		"get-locks ( 6:branch ( immediates ) )",
		"get-locks ( 10:branch/new ( empty ) )",
	} {
		t.Run(cmd, func(t *testing.T) { compareReadWire(t, s, cmd, "") })
	}
	configure(t, s, "authz-db = authz\n", "")
	if err := os.WriteFile(filepath.Join(s.Locator.Root, "repo/conf/authz"), []byte("[repo:/]\n* = r\n[repo:/branch/new]\n* =\nalice = r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, user := range []string{"", "alice"} {
		for _, cmd := range []string{
			"get-mergeinfo ( ( 10:branch/new ) ( 6 ) inherited false )",
			"get-lock ( 10:branch/new )",
			"get-locks ( 0: ( infinity ) )",
			"list ( 6:branch ( ) infinity ( kind ) )",
			"get-iprops ( 10:branch/new ( 6 ) )",
			"log ( ( 10:branch/new ) ( 6 ) ( 0 ) false false 1 )",
			"get-locations ( 10:branch/new 6 ( 1 ) )",
			"get-location-segments ( 10:branch/new ( 6 ) ( 6 ) ( 0 ) )",
		} {
			t.Run("authz/"+user+"/"+cmd, func(t *testing.T) { compareReadWire(t, s, cmd, user) })
		}
	}
	// D14: do not drive the Apache assertion. A new command must still work.
	_, root := readServers(t, s)
	ctx := t.Context()
	session, _, err := ra.Open(ctx, root, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close() }()
	err = session.GetFileRevs(ctx, "branch/new", 0, 6, false, nil)
	if !errors.Is(err, svn.ErrAuthzUnreadable) {
		t.Fatalf("D14: %v", err)
	}
	if rev, err := session.LatestRevision(ctx); err != nil || rev != 6 {
		t.Fatalf("after D14: %d %v", rev, err)
	}
}
