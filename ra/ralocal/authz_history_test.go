package ralocal

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/fs/fsfs"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
)

func historyFixture(t *testing.T) *Session {
	t.Helper()
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Join(t.TempDir(), "repo")
	filesystem, err := fsfs.Create(ctx, dir, fsfs.CreateOptions{})
	check(err)
	testutil.InstallAcceptingHook(t, dir, "pre-revprop-change")
	for rev := 1; rev <= 5; rev++ {
		txn, beginTxnErr := filesystem.BeginTxn(ctx, svn.Revnum(rev-1))
		check(beginTxnErr)
		check(txn.ChangeProperty(ctx, "svn:author", []byte("alice")))
		check(txn.ChangeProperty(ctx, "svn:log", []byte("message")))
		root, beginTxnErr := txn.Root(ctx)
		check(beginTxnErr)
		switch rev {
		case 1:
			check(root.MakeFile(ctx, "secret"))
			check(root.MakeFile(ctx, "target"))
		case 2:
			check(root.ApplyText(ctx, "secret", strings.NewReader("two")))
		case 3:
			check(root.Copy(ctx, 2, "secret", "copy"))
		case 4:
			check(root.Copy(ctx, 3, "secret", "public"))
			check(root.Delete(ctx, "secret"))
		case 5:
			check(root.ApplyText(ctx, "target", strings.NewReader("two")))
			check(root.ChangeNodeProp(ctx, "target", "svn:mergeinfo", []byte("/secret:2")))
		}
		_, beginTxnErr = txn.Commit(ctx, nil, false)
		check(beginTxnErr)
	}
	repo, err := repos.Open(ctx, dir)
	check(err)
	s, err := NewSession(repo, clientRoot, clientRoot)
	check(err)
	s.SetAuthz(func(_ context.Context, path string, write, recursive bool) (bool, error) {
		if recursive || write != (path == "") || !write && !strings.HasPrefix(path, "/") {
			t.Fatalf("unexpected check %q write=%v recursive=%v", path, write, recursive)
		}
		return path != "/secret", nil
	})
	return s
}

func TestAuthzRevisionProperties(t *testing.T) {
	s := historyFixture(t)
	s.repository = s.repository.WithRevpropHooks(false, false)
	ctx := t.Context()
	for _, tc := range []struct {
		rev    svn.Revnum
		keys   []string
		change error
	}{
		{1, []string{"svn:author", "svn:date"}, svn.ErrAuthzUnreadable},
		{2, nil, svn.ErrAuthzUnreadable},
		{3, []string{"svn:author", "svn:date"}, svn.ErrAuthzUnreadable},
		{4, []string{"svn:author", "svn:date"}, svn.ErrAuthzUnreadable},
		{5, []string{"svn:author", "svn:date", "svn:log"}, nil},
	} {
		props, err := s.RevProps(ctx, tc.rev)
		if err != nil || !slices.Equal(slices.Sorted(maps.Keys(props)), tc.keys) {
			t.Errorf("RevProps r%d: %v, %v", tc.rev, props, err)
		}
		for _, key := range []string{"svn:author", "svn:date", "svn:log"} {
			v, ok, revPropErr := s.RevProp(ctx, tc.rev, key)
			if revPropErr != nil || ok != slices.Contains(tc.keys, key) || !slices.Equal(v, props[key]) {
				t.Errorf("RevProp r%d %s: %q %t, %v", tc.rev, key, v, ok, revPropErr)
			}
		}
		err = s.ChangeRevProp(ctx, tc.rev, "test:key", []byte("value"), nil, true)
		if !errors.Is(err, tc.change) {
			t.Errorf("ChangeRevProp r%d: %v", tc.rev, err)
		}
		stored, err := s.repository.RevisionProps(ctx, tc.rev)
		if err != nil || (stored["test:key"] != nil) != (tc.change == nil) {
			t.Errorf("stored r%d: %v, %v", tc.rev, stored, err)
		}
	}
	s.SetAuthz(func(_ context.Context, _ string, write, _ bool) (bool, error) { return !write, nil })
	if err := s.ChangeRevProp(ctx, 5, "test:key", nil, nil, true); !errors.Is(err, svn.ErrRANotAuthorized) {
		t.Errorf("global write denial: %v", err)
	}
}

func TestAuthzLog(t *testing.T) {
	s := historyFixture(t)
	ctx := t.Context()
	var entries []svn.LogEntry
	collect := func(e *svn.LogEntry) error { entries = append(entries, *e); return nil }
	err := s.Log(ctx, ra.LogOptions{Start: 1, End: 4, DiscoverChangedPaths: true}, collect)
	if err != nil || len(entries) != 4 {
		t.Fatalf("log: %+v, %v", entries, err)
	}
	for i, path := range []string{"/target", "", "/copy", "/public"} {
		e := entries[i]
		if path == "" {
			if len(e.RevProps) != 0 || len(e.ChangedPaths) != 0 {
				t.Errorf("hidden entry: %+v", e)
			}
		} else if e.Message != "" || len(e.RevProps) != 2 || len(e.ChangedPaths) != 1 || e.ChangedPaths[0].Path != path || e.ChangedPaths[0].CopyfromPath != "" || e.ChangedPaths[0].CopyfromRev.IsValid() {
			t.Errorf("partial entry: %+v", e)
		}
	}
	entries = nil
	err = s.Log(ctx, ra.LogOptions{Paths: []string{"public"}, Start: 4, End: 0}, collect)
	if err != nil || len(entries) != 1 || entries[0].Revision != 4 || entries[0].Message != "" {
		t.Errorf("rename: %+v, %v", entries, err)
	}
	entries = nil
	err = s.Log(ctx, ra.LogOptions{Paths: []string{"target"}, Start: 5, End: 1, IncludeMerged: true}, collect)
	if !errors.Is(err, svn.ErrAuthzUnreadable) || len(entries) != 1 || !entries[0].HasChildren {
		t.Errorf("merged log: %+v, %v", entries, err)
	}
}

func TestAuthzLocations(t *testing.T) {
	s := historyFixture(t)
	ctx := t.Context()
	revs := []svn.Revnum{1, 2, 3, 4, 5}
	loc, err := s.GetLocations(ctx, "public", 5, revs)
	if err != nil || !maps.Equal(loc, map[svn.Revnum]string{4: "/public", 5: "/public"}) {
		t.Errorf("locations %v: %v", loc, err)
	}
	var segments []ra.LocationSegment
	err = s.GetLocationSegments(ctx, "public", 5, 5, 0, func(seg ra.LocationSegment) error {
		segments = append(segments, seg)
		return nil
	})
	if err != nil || !slices.Equal(segments, []ra.LocationSegment{{Path: "public", RangeStart: 4, RangeEnd: 5}}) {
		t.Errorf("segments %v: %v", segments, err)
	}
}

func TestAuthzFileRevs(t *testing.T) {
	s := historyFixture(t)
	ctx := t.Context()
	check := func(name string, want ...svn.Revnum) {
		t.Helper()
		var got []svn.Revnum
		err := s.GetFileRevs(ctx, name, 0, 5, true, func(_ context.Context, f ra.FileRevision) error {
			got = append(got, f.Revision)
			if f.Merged != (f.Path == "/secret") || string(f.RevProps["svn:log"]) != "message" {
				t.Errorf("file revision: %+v", f)
			}
			return nil
		})
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%s: got %v, %v want %v", name, got, err, want)
		}
	}
	check("public", 4)
	check("target", 1, 5)
	s.SetAuthz(nil)
	// The merged range also includes its baseline, /secret@1.
	check("target", 1, 1, 2, 5)
}

func TestAuthzHistoryDenialsAndErrors(t *testing.T) {
	s := historyFixture(t)
	ctx := t.Context()
	failure := errors.New("authz lookup failed")
	for _, tc := range []struct{ want, fileErr error }{{svn.ErrAuthzUnreadable, svn.ErrAssertionFail}, {failure, failure}} {
		want := tc.want
		if errors.Is(want, failure) {
			s.SetAuthz(func(context.Context, string, bool, bool) (bool, error) { return true, failure })
			if _, err := s.RevProps(ctx, 2); !errors.Is(err, failure) {
				t.Errorf("RevProps: %v", err)
			}
			if _, _, err := s.RevProp(ctx, 2, "svn:log"); !errors.Is(err, failure) {
				t.Errorf("RevProp: %v", err)
			}
			if err := s.ChangeRevProp(ctx, 2, "test:key", nil, nil, true); !errors.Is(err, failure) {
				t.Errorf("ChangeRevProp: %v", err)
			}
		}
		if err := s.Log(ctx, ra.LogOptions{Paths: []string{"secret"}, Start: 2, End: 1}, nil); !errors.Is(err, want) {
			t.Errorf("Log: %v", err)
		}
		if _, err := s.GetLocations(ctx, "secret", 2, []svn.Revnum{1}); !errors.Is(err, want) {
			t.Errorf("GetLocations: %v", err)
		}
		if err := s.GetLocationSegments(ctx, "secret", 2, 2, 0, nil); !errors.Is(err, want) {
			t.Errorf("GetLocationSegments: %v", err)
		}
		if err := s.GetFileRevs(ctx, "secret", 0, 2, false, nil); !errors.Is(err, tc.fileErr) {
			t.Errorf("GetFileRevs: %v", err)
		}
	}
}

func TestGetFileRevsHandlerErrorCleansDeltaFiles(t *testing.T) {
	s := historyFixture(t)
	dir := t.TempDir()
	for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(key, dir)
	}
	stop := errors.New("stop file history")
	var revisions []svn.Revnum
	err := s.GetFileRevs(t.Context(), "target", 0, 5, false, func(_ context.Context, rev ra.FileRevision) error {
		revisions = append(revisions, rev.Revision)
		if rev.Delta == nil {
			t.Fatalf("missing text delta for r%d", rev.Revision)
		}
		if rev.Revision == 5 {
			return stop
		}
		return nil
	})
	if err != stop || !slices.Equal(revisions, []svn.Revnum{1, 5}) { //nolint:errorlint // The handler's sentinel must be returned by identity.
		t.Fatalf("revisions %v, handler error %v", revisions, err)
	}
	if entries, readErr := os.ReadDir(dir); readErr != nil || len(entries) != 0 {
		t.Fatalf("delta files left behind: %v, %v", entries, readErr)
	}
}
