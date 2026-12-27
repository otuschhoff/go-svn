package ralocal

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
)

func TestNewSession(t *testing.T) {
	repo, err := repos.Open(t.Context(), extractFixture(t, 8))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		repo      *repos.Repository
		url, base string
		wantErr   error
	}{
		{"nil repository", nil, clientRoot, "", svn.ErrIncorrectParams},
		{"outside root", repo, clientRoot + "-other", "", svn.ErrRAIllegalURL},
		{"escape", repo, clientRoot + "/%2E%2E/outside", "", svn.ErrRAIllegalURL},
		{"escaped child", repo, clientRoot + "/missing%20dir/", "missing dir", nil},
		{"equal root", repo, clientRoot, "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session, err := NewSession(tc.repo, clientRoot+"/", tc.url)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("NewSession error = %v, want %v", err, tc.wantErr)
			}
			if err == nil && (session.rootURL != clientRoot || session.URL() != strings.TrimSuffix(tc.url, "/") || session.base != tc.base) {
				t.Fatalf("unexpected session: %+v", session)
			}
		})
	}
}

func TestNewSessionReparentAndSwitch(t *testing.T) {
	ctx := t.Context()
	repo, err := repos.Open(ctx, extractFixture(t, 8))
	if err != nil {
		t.Fatal(err)
	}
	session, err := NewSession(repo, clientRoot, clientRoot+"/trunk")
	if err != nil {
		t.Fatal(err)
	}
	if kind, err := session.CheckPath(ctx, "README.txt", 4); err != nil || kind != svn.NodeFile {
		t.Fatalf("child session CheckPath = %v, %v", kind, err)
	}
	for _, tc := range []struct {
		url     string
		wantErr error
	}{
		{clientRoot + "/branches", nil},
		{"svn://other.invalid/repo/trunk", svn.ErrRAIllegalURL},
	} {
		if err := session.Reparent(ctx, tc.url); !errors.Is(err, tc.wantErr) {
			t.Errorf("Reparent(%q) = %v, want %v", tc.url, err, tc.wantErr)
		}
		_, err := session.DoSwitch(ctx, 4, "", svn.DepthInfinity, tc.url, true, false, delta.NewTreeBuilder())
		if !errors.Is(err, tc.wantErr) {
			t.Errorf("DoSwitch(%q) = %v, want %v", tc.url, err, tc.wantErr)
		}
	}
}

func TestRelativeURL(t *testing.T) {
	const root = "file:///repo"
	for _, tc := range []struct {
		raw, want string
		ok        bool
	}{
		{root + "/trunk", "trunk", true},
		{root + "/branches/b%20one/t", "branches/b one/t", true},
		{root + "/%23", "#", true},
		{root + "/%25", "%", true},
		{root + "/caf%C3%A9", "café", true},
		{root + "/%2520", "%20", true},
		{"file:///r%65po/trunk", "trunk", true},
		{root, "", true},
		{root + "/trunk/", "trunk", true},
		{root + "X", "", false},
		{root + "/../outside", "", false},
		{root + "/%2E%2E/outside", "", false},
		{root + "/a/../b", "", false},
		{root + "/a%00b", "", false},
		{root + "/trunk?x=1", "", false},
		{root + "/trunk?", "", false},
		{root + "/trunk#frag", "", false},
		{"svn:///repo/trunk", "", false},
		{"file://other/repo/trunk", "", false},
	} {
		if got, ok := relativeURL(root, tc.raw); got != tc.want || ok != tc.ok {
			t.Errorf("relativeURL(%q, %q) = %q, %t; want %q, %t", root, tc.raw, got, ok, tc.want, tc.ok)
		}
	}
}

func TestEscapedURLReparentAndSwitch(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	repo, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	check(err)
	edit, err := repo.GetCommitEditor(ctx, repos.CommitOptions{})
	check(err)
	root, err := edit.OpenRoot(ctx, 0)
	check(err)
	dir, err := root.AddDirectory(ctx, "b one", nil)
	check(err)
	file, err := dir.AddFile(ctx, "b one/file", nil)
	check(err)
	handler, err := file.ApplyTextDelta(ctx, nil)
	check(err)
	checksum, err := delta.SendString("", "contents", handler)
	check(err)
	check(file.Close(ctx, &checksum))
	check(dir.Close(ctx))
	check(root.Close(ctx))
	check(edit.CloseEdit(ctx))

	session, _, err := ra.Open(ctx, repo.URL(), nil)
	check(err)
	defer testutil.Close(t, session)
	child, actual, err := ra.Open(ctx, repo.URL()+"/%2520", nil)
	check(err)
	defer testutil.Close(t, child)
	if actual != repo.URL()+"/%2520" || child.URL() != actual || child.(*Session).base != "%20" {
		t.Fatalf("file URL decoded twice: %q, %+v", actual, child)
	}
	branch := repo.URL() + "/b%20one"
	check(session.Reparent(ctx, branch))
	var buf strings.Builder
	if _, _, err = session.GetFile(ctx, "file", 1, &buf, false); err != nil || buf.String() != "contents" {
		t.Errorf("GetFile after Reparent = %q, %v", buf.String(), err)
	}

	check(session.Reparent(ctx, repo.URL()))
	tree := delta.NewTreeBuilder()
	reporter, err := session.DoSwitch(ctx, 1, "", svn.DepthInfinity, branch, true, false, tree)
	check(err)
	check(reporter.SetPath(ctx, "", 0, svn.DepthInfinity, true, ""))
	check(reporter.FinishReport(ctx))
	if node := tree.Root().Children["file"]; node == nil || string(node.Content) != "contents" {
		t.Errorf("switched file = %v", node)
	}
}
