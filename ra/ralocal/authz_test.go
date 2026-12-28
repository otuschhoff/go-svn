package ralocal

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/fs/fsfs"
	"github.com/otuschhoff/go-svn/mergeinfo"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
)

func readFixture(t *testing.T) *Session {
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
	txn, err := filesystem.BeginTxn(ctx, 0)
	check(err)
	root, err := txn.Root(ctx)
	check(err)
	check(root.ChangeNodeProp(ctx, "", "test:root", []byte("root")))
	for _, name := range []string{"trunk", "trunk/hidden"} {
		check(root.MakeDir(ctx, name))
		check(root.ChangeNodeProp(ctx, name, "svn:mergeinfo", []byte("/trunk/hidden:1")))
	}
	for _, name := range []string{"trunk/a", "trunk/hidden/b", "trunk/hidden/open", "trunk/hidden/gone"} {
		check(root.MakeFile(ctx, name))
		check(root.ApplyText(ctx, name, strings.NewReader(name)))
	}
	_, err = txn.Commit(ctx, nil, false)
	check(err)
	txn, err = filesystem.BeginTxn(ctx, 1)
	check(err)
	root, err = txn.Root(ctx)
	check(err)
	check(root.Delete(ctx, "trunk/hidden/gone"))
	_, err = txn.Commit(ctx, nil, false)
	check(err)
	repo, err := repos.Open(ctx, dir)
	check(err)
	for _, name := range []string{"trunk/a", "trunk/hidden/b", "trunk/hidden/open"} {
		_, err = repo.Lock(ctx, name, newLockToken(), "alice", "", time.Time{}, false)
		check(err)
	}
	session, err := NewSession(repo, clientRoot, clientRoot+"/trunk")
	check(err)
	return session
}

func TestAuthzReads(t *testing.T) {
	s := readFixture(t)
	ctx := t.Context()
	for _, test := range []struct {
		name  string
		allow bool
		want  error
	}{{"allowed", true, nil}, {"denied", false, svn.ErrRANotAuthorized}} {
		t.Run(test.name, func(t *testing.T) {
			var target string
			s.SetAuthz(func(c context.Context, path string, write, recursive bool) (bool, error) {
				if c != ctx || write || recursive || path != "/trunk/"+target {
					t.Fatalf("unexpected request %q write=%v recursive=%v", path, write, recursive)
				}
				return test.allow, nil
			})
			check := func(method string, err error) {
				t.Helper()
				if !errors.Is(err, test.want) {
					t.Errorf("%s: got %v want %v", method, err, test.want)
				}
			}
			target = "a"
			_, err := s.CheckPath(ctx, target, 2)
			check("CheckPath", err)
			_, err = s.Stat(ctx, target, 2)
			check("Stat", err)
			var buf bytes.Buffer
			_, _, err = s.GetFile(ctx, target, 2, &buf, true)
			check("GetFile", err)
			if (test.allow && buf.String() != "trunk/a") || (!test.allow && buf.Len() != 0) {
				t.Errorf("contents %q", buf.String())
			}
			_, err = s.GetLock(ctx, target)
			check("GetLock", err)
			locks, err := s.GetLocks(ctx, target, svn.DepthEmpty)
			if err != nil || (locks["/trunk/a"] != nil) != test.allow {
				t.Errorf("locks %v: %v", locks, err)
			}
			target = "hidden"
			catalog, err := s.GetMergeinfo(ctx, []string{target}, 2, mergeinfo.InheritanceExplicit, false)
			if err != nil || (catalog[target] != nil) != test.allow {
				t.Errorf("catalog %v: %v", catalog, err)
			}
			rev, err := s.GetDeletedRev(ctx, "hidden/gone", 1, 2)
			if err != nil || rev != 2 {
				t.Errorf("deleted %d: %v", rev, err)
			}
			s.SetAuthz(func(_ context.Context, path string, _, _ bool) (bool, error) {
				return path != "/trunk/hidden" || test.allow, nil
			})
			_, _, _, err = s.GetDir(ctx, target, 2, svn.DirentAll)
			check("GetDir", err)
			_, err = s.GetInheritedProps(ctx, target, 2)
			check("GetInheritedProps", err)
			err = s.List(ctx, target, 2, nil, svn.DepthInfinity, svn.DirentKind, func(string, *svn.Dirent) error {
				if !test.allow {
					t.Fatal("denied list emitted entry")
				}
				return nil
			})
			check("List", err)
		})
	}
}

func TestListWithAndWithoutAuthz(t *testing.T) {
	s := readFixture(t)
	for _, fn := range []AuthzFunc{nil, func(context.Context, string, bool, bool) (bool, error) { return true, nil }} {
		s.SetAuthz(fn)
		list := func(patterns []string, fields svn.DirentFields) []svn.Dirent {
			t.Helper()
			var entries []svn.Dirent
			err := s.List(t.Context(), "", 2, patterns, svn.DepthInfinity, fields, func(name string, d *svn.Dirent) error {
				if name != d.Path {
					t.Errorf("receiver path %q != %q", name, d.Path)
				}
				entries = append(entries, *d)
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			return entries
		}
		for _, fields := range []svn.DirentFields{0, svn.DirentKind} {
			got := list([]string{"trunk", "hidden/b", "*pen"}, fields)
			want := []svn.Dirent{{Path: "/trunk", Kind: svn.NodeDir}, {Path: "/trunk/hidden/open", Kind: svn.NodeFile}}
			if !slices.Equal(got, want) {
				t.Errorf("fields %v: got %+v, want %+v", fields, got, want)
			}
		}
		if got := list([]string{"trunk", "a"}, svn.DirentSize); len(got) != 2 || got[0].Size != -1 || !got[0].HasProps || got[1].Kind != svn.NodeFile || got[1].Size != 7 {
			t.Errorf("detailed entries: %+v", got)
		}
		if got := list([]string{}, svn.DirentAll); len(got) != 0 {
			t.Errorf("empty patterns: %+v", got)
		}
		if rev, err := s.GetDeletedRev(t.Context(), "a", 1, 2); rev != svn.InvalidRevnum || err != nil {
			t.Errorf("undeleted: %d, %v", rev, err)
		}
	}
}

func TestAuthzPartialReads(t *testing.T) {
	s := readFixture(t)
	ctx := t.Context()
	readable := map[string]bool{"/": true, "/trunk": true, "/trunk/a": true, "/trunk/hidden/open": true}
	s.SetAuthz(func(_ context.Context, path string, write, recursive bool) (bool, error) {
		if write || recursive || !strings.HasPrefix(path, "/") {
			t.Fatalf("unexpected check %q", path)
		}
		return readable[path], nil
	})
	entries, _, _, err := s.GetDir(ctx, "", 2, svn.DirentAll)
	if err != nil || len(entries) != 1 || entries[0].Path != "a" {
		t.Errorf("directory %v: %v", entries, err)
	}
	var names []string
	err = s.List(ctx, "", 2, nil, svn.DepthInfinity, svn.DirentKind, func(name string, _ *svn.Dirent) error { names = append(names, name); return nil })
	if err != nil || !slices.Equal(names, []string{"/trunk", "/trunk/a"}) {
		t.Errorf("list %v: %v", names, err)
	}
	props, err := s.GetInheritedProps(ctx, "hidden/open", 2)
	if err != nil || len(props) != 2 || props[0].Path != "" || props[1].Path != "trunk" {
		t.Errorf("inherited %v: %v", props, err)
	}
	locks, err := s.GetLocks(ctx, "hidden", svn.DepthInfinity)
	if err != nil || len(locks) != 1 || locks["/trunk/hidden/open"] == nil {
		t.Errorf("locks %v: %v", locks, err)
	}
	for _, descendants := range []bool{false, true} {
		catalog, err := s.GetMergeinfo(ctx, []string{"hidden", ""}, 2, mergeinfo.InheritanceExplicit, descendants)
		if err != nil || len(catalog[""]["/trunk/hidden"]) == 0 || (catalog["hidden"] != nil) != descendants {
			t.Errorf("catalog descendants=%v: %v: %v", descendants, catalog, err)
		}
	}
}

func TestAuthzLookupErrors(t *testing.T) {
	s := readFixture(t)
	ctx := t.Context()
	failure := errors.New("authz lookup failed")
	s.SetAuthz(func(_ context.Context, path string, _, _ bool) (bool, error) {
		if path == "/trunk" {
			return true, nil
		}
		return true, failure
	})
	if _, err := s.Stat(ctx, "a", 99); !errors.Is(err, svn.ErrRANotAuthorized) {
		t.Errorf("stat: %v", err)
	}
	if entries, _, _, err := s.GetDir(ctx, "", 2, svn.DirentAll); err != nil || len(entries) != 0 {
		t.Errorf("directory %v: %v", entries, err)
	}
	if _, err := s.GetLocks(ctx, "", svn.DepthInfinity); !errors.Is(err, failure) {
		t.Errorf("locks: %v", err)
	}
	if catalog, err := s.GetMergeinfo(ctx, []string{"", "hidden"}, 2, mergeinfo.InheritanceExplicit, false); !errors.Is(err, failure) || catalog != nil {
		t.Errorf("mergeinfo after lookup failure: %v, %v", catalog, err)
	}
	s.SetAuthz(nil)
	if d, err := s.Stat(ctx, "a", 2); err != nil || d == nil {
		t.Errorf("unrestricted stat %v: %v", d, err)
	}
}

func TestGetInheritedPropsFiltersNonRegularProps(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "repo")
	filesystem, err := fsfs.Create(ctx, dir, fsfs.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	txn, err := filesystem.BeginTxn(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	root, err := txn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = root.ChangeNodeProp(ctx, "", "regular:root", []byte("ok")); err != nil {
		t.Fatal(err)
	}
	if err = root.ChangeNodeProp(ctx, "", "svn:entry:secret", []byte("internal")); err != nil {
		t.Fatal(err)
	}
	if err = root.ChangeNodeProp(ctx, "", "svn:wc:secret", []byte("internal-wc")); err != nil {
		t.Fatal(err)
	}
	if err = root.MakeDir(ctx, "trunk"); err != nil {
		t.Fatal(err)
	}
	if err = root.ChangeNodeProp(ctx, "trunk", "svn:entry:only", []byte("strip-me")); err != nil {
		t.Fatal(err)
	}
	if err = root.MakeFile(ctx, "trunk/file.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err = txn.Commit(ctx, nil, false); err != nil {
		t.Fatal(err)
	}
	repo, err := repos.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	session, err := NewSession(repo, clientRoot, clientRoot+"/trunk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })

	iprops, err := session.GetInheritedProps(ctx, "file.txt", 1)
	if err != nil {
		t.Fatalf("Session.GetInheritedProps = %v", err)
	}
	if len(iprops) != 1 || iprops[0].Path != "" {
		t.Fatalf("Session.GetInheritedProps = %+v, want only root with regular prop", iprops)
	}
	if string(iprops[0].Props["regular:root"]) != "ok" {
		t.Fatalf("missing regular:root prop: %+v", iprops[0].Props)
	}
	if _, leaked := iprops[0].Props["svn:entry:secret"]; leaked {
		t.Fatalf("svn:entry:* leaked through Session.GetInheritedProps: %+v", iprops[0].Props)
	}
	if _, leaked := iprops[0].Props["svn:wc:secret"]; leaked {
		t.Fatalf("svn:wc:* leaked through Session.GetInheritedProps: %+v", iprops[0].Props)
	}
}
