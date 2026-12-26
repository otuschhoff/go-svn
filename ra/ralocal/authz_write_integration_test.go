//go:build integration

package ralocal

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/fs"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
)

func TestAuthzWritesSvnserve(t *testing.T) {
	admin := testutil.RequireTool(t, "svnadmin", "GOSVN_SVNADMIN")
	base := t.TempDir()
	dir, localDir := filepath.Join(base, "repo"), filepath.Join(base, "local")
	runCommand(t, base, admin, "create", dir)
	hookCheck(t, os.WriteFile(filepath.Join(base, "data"), []byte("seed"), 0o600))
	runCommand(t, base, "svnmucc", "-U", fileURL(dir), "-m", "seed",
		"mkdir", "tree", "put", "data", "tree/hidden",
		"mkdir", "partial", "put", "data", "partial/readonly",
		"mkdir", "plain", "put", "data", "plain/a", "mkdir", "closed",
		"put", "data", "file", "put", "data", "locked", "put", "data", "readonly",
		"put", "data", "secret", "put", "data", "staff")
	runCommand(t, base, "svn", "lock", fileURL(dir)+"/locked", "--username", "bob", "-m", "seed")
	runCommand(t, base, admin, "hotcopy", dir, localDir)
	oracle, err := repos.Open(t.Context(), dir)
	hookCheck(t, err)
	const rules = `[repo:/]
* = rw
[repo:/tree/hidden]
* =
[repo:/partial/readonly]
* = r
[repo:/restricted/child]
* = r
[repo:/readonly]
* = r
[repo:/forbidden]
* =
[repo:/secret]
* =
[repo:/closed]
* = r
[repo:/closed/new]
* = rw
[repo:/staff]
* = r
alice = rw
`
	authzOracleAccess(t, base, localDir, "", rules, "write", func(t *testing.T, local, remote ra.Session) {
		ctx := t.Context()
		s := local.(*Session)
		checkState := func() {
			t.Helper()
			snapshot := func(r *repos.Repository) (svn.Revnum, map[string]fs.PathChange) {
				root, rev, err := r.Root(ctx, svn.InvalidRevnum)
				hookCheck(t, err)
				changes, err := root.PathsChanged(ctx)
				hookCheck(t, err)
				return rev, changes
			}
			wantRev, want := snapshot(oracle)
			gotRev, got := snapshot(s.repository)
			if gotRev != wantRev || !maps.Equal(got, want) {
				t.Fatalf("local r%d %+v; svnserve r%d %+v", gotRev, got, wantRev, want)
			}
		}
		compare := func(name string, run func(ra.Session) error) {
			t.Helper()
			want, got := run(remote), run(local)
			if writeCode(t, want) != writeCode(t, got) {
				t.Fatalf("%s: local %v; svnserve %v", name, got, want)
			}
			checkState()
		}
		if s.repository.Username() == "" {
			const hook = "#!/bin/sh\necho \"$2:$3:$5\" >> \"$1/events\"\n"
			for _, repo := range []string{dir, localDir} {
				hookCheck(t, os.WriteFile(filepath.Join(repo, "hooks", "pre-unlock"), []byte(hook), 0o755))
			}
			compare("anonymous break", func(session ra.Session) error {
				return session.Unlock(ctx, map[string]string{"locked": ""}, true, func(_ string, _ *svn.Lock, _ error) error { return nil })
			})
			want, got := hookEvents(t, dir), hookEvents(t, localDir)
			if want != "/locked::1\n" || got != want {
				t.Fatalf("anonymous pre-unlock: local %q; svnserve %q", got, want)
			}
		}
		compareLockWrites(t, local, remote, checkState)
		for _, c := range []struct{ op, name, from string }{
			{"add", "new", ""},
			{"add", "forbidden", ""},
			{"add", "closed/new", ""},
			{"text", "file", ""},
			{"text", "readonly", ""},
			{"text", "secret", ""},
			{"prop", "file", ""},
			{"prop", "readonly", ""},
			{"prop", "staff", ""},
			{"dirprop", "tree", ""},
			{"dirprop", "closed", ""},
			{"copy", "dup", "readonly"},
			{"copy", "bad", "secret"},
			{"copydir", "branch", "plain"},
			{"copydir", "bad", "tree"},
			{"copydir", "restricted", "plain"},
			{"delete", "partial", ""},
			{"delete", "readonly", ""},
			{"delete", "dup", ""},
			{"delete", "branch", ""},
			{"delete", "new", ""},
			{"token", "readonly", ""},
		} {
			rev, err := s.LatestRevision(ctx)
			hookCheck(t, err)
			compare(c.op+" "+c.name+" "+c.from, func(session ra.Session) error {
				return authzCommit(ctx, session, s.rootURL, rev, c.op, c.name, c.from)
			})
		}
	})
	authzOracleAccess(t, base, localDir, "", "[repo:/]\n* = r\n", "write", func(t *testing.T, local, remote ra.Session) {
		for _, s := range []ra.Session{remote, local} {
			_, err := s.GetCommitEditor(t.Context(), nil, nil, false, nil)
			if writeCode(t, err) != svn.ErrRANotAuthorized {
				t.Fatalf("%T global commit denial: %v", s, err)
			}
		}
	})
}

func writeCode(t *testing.T, err error) svn.Code {
	t.Helper()
	if err == nil {
		return 0
	}
	code, ok := svn.ErrorCode(err)
	if !ok {
		t.Fatal(err)
	}
	return code
}

func authzCommit(ctx context.Context, s ra.Session, url string, rev svn.Revnum, op, name, from string) error {
	var tokens map[string]string
	if op == "token" {
		tokens = map[string]string{name: hookToken}
	}
	ed, err := s.GetCommitEditor(ctx, svn.Props{"svn:log": []byte(op)}, tokens, true, nil)
	if err != nil {
		return err
	}
	defer func() { _ = ed.AbortEdit(ctx) }()
	root, err := ed.OpenRoot(ctx, rev)
	if err != nil {
		return err
	}
	var src *delta.CopySource
	if from != "" {
		src = &delta.CopySource{Path: url + "/" + from, Rev: 1}
	}
	value := fmt.Append(nil, rev)
	switch op {
	case "delete":
		err = root.DeleteEntry(ctx, name, rev)
	case "dirprop", "copydir":
		var dir delta.DirEditor
		if src != nil {
			dir, err = root.AddDirectory(ctx, name, src)
		} else {
			dir, err = root.OpenDirectory(ctx, name, rev)
		}
		if err == nil && op == "dirprop" {
			err = dir.ChangeProp(ctx, "test:p", value)
		}
		if err == nil {
			err = dir.Close(ctx)
		}
	default:
		parent := root
		if dir := path.Dir(name); dir != "." {
			parent, err = root.OpenDirectory(ctx, dir, rev)
			if err != nil {
				return err
			}
		}
		var file delta.FileEditor
		if op == "add" || op == "copy" {
			file, err = parent.AddFile(ctx, name, src)
		} else {
			file, err = parent.OpenFile(ctx, name, rev)
		}
		if err == nil && op == "prop" {
			err = file.ChangeProp(ctx, "test:p", value)
		}
		if err == nil && op == "text" {
			var h delta.WindowHandler
			h, err = file.ApplyTextDelta(ctx, nil)
			if err == nil {
				err = h.Window(&delta.Window{TargetLength: len(value), Ops: []delta.Op{{Kind: delta.OpNew, Length: len(value)}}, NewData: value})
			}
			if err == nil {
				err = h.Close()
			}
		}
		if err == nil {
			err = file.Close(ctx, nil)
		}
		if err == nil && parent != root {
			err = parent.Close(ctx)
		}
	}
	if err != nil {
		return err
	}
	if err = root.Close(ctx); err != nil {
		return err
	}
	return ed.CloseEdit(ctx)
}

func compareLockWrites(t *testing.T, local, remote ra.Session, checkState func()) {
	ctx := t.Context()
	localTokens, remoteTokens := map[string]string{}, map[string]string{}
	for _, c := range []struct {
		unlock, force bool
		paths         []string
	}{
		{false, true, []string{"locked"}},
		{true, false, []string{"locked"}},
		{false, false, []string{"locked"}},
		{true, true, []string{"locked"}},
		{false, false, []string{"readonly"}},
		{true, true, []string{"readonly"}},
		{false, false, []string{"file", "readonly"}},
		{true, false, []string{"file", "readonly"}},
		{false, false, []string{"file"}},
		{false, true, []string{"file", "readonly"}},
		{true, true, []string{"file", "readonly"}},
	} {
		type outcome struct {
			code  svn.Code
			owner string
		}
		run := func(s ra.Session, tokens map[string]string) map[string]outcome {
			out := map[string]outcome{}
			report := func(name string, l *svn.Lock, err error) error {
				out[name] = outcome{code: writeCode(t, err)}
				if l != nil {
					tokens[name] = l.Token
				}
				return nil
			}
			revs := map[string]svn.Revnum{}
			unlock := map[string]string{}
			for _, name := range c.paths {
				revs[name] = svn.InvalidRevnum
				unlock[name] = tokens[name]
			}
			var err error
			if c.unlock {
				err = s.Unlock(ctx, unlock, c.force, report)
			} else {
				err = s.Lock(ctx, revs, "test", c.force, report)
			}
			out["command"] = outcome{code: writeCode(t, err)}
			for _, name := range c.paths {
				lock, err := s.GetLock(ctx, name)
				hookCheck(t, err)
				if lock != nil {
					item := out[name]
					item.owner = lock.Owner
					out[name] = item
				}
			}
			return out
		}
		want, got := run(remote, remoteTokens), run(local, localTokens)
		if !maps.Equal(got, want) {
			t.Fatalf("%+v local %v; svnserve %v", c, got, want)
		}
		checkState()
	}
}
