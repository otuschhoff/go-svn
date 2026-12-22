package ralocal

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/auth"
	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/fsaccess"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
)

var newLockToken = fsaccess.NewLockToken

func hookCheck(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func hookSession(t *testing.T) *Session {
	t.Helper()
	repo, err := repos.Create(t.Context(), filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{Format: 8})
	hookCheck(t, err)
	s, err := NewSession(repo, repo.URL(), repo.URL())
	hookCheck(t, err)
	return s
}

const (
	hookFile  = "a b"
	hookToken = "opaquelocktoken:11111111-2222-4333-8444-555555555555" //nolint:gosec // synthetic DAV lock token fixture, not a credential
)

func hookCommit(t *testing.T, s *Session, base svn.Revnum, tokens map[string]string) error {
	t.Helper()
	ctx := t.Context()
	props := svn.Props{"svn:author": []byte("forged"), "svn:log": []byte("test")}
	ed, err := s.GetCommitEditor(ctx, props, tokens, true, nil)
	if err != nil {
		return err
	}
	if string(props["svn:author"]) != "forged" {
		t.Fatal("modified caller's revprops")
	}
	root, err := ed.OpenRoot(ctx, base)
	hookCheck(t, err)
	var file delta.FileEditor
	if base == 0 {
		file, err = root.AddFile(ctx, hookFile, nil)
	} else {
		file, err = root.OpenFile(ctx, hookFile, base)
	}
	hookCheck(t, err)
	hookCheck(t, file.ChangeProp(ctx, "test:p", fmt.Append(nil, base)))
	hookCheck(t, file.Close(ctx, nil))
	hookCheck(t, root.Close(ctx))
	return ed.CloseEdit(ctx)
}

func TestSessionUser(t *testing.T) {
	ctx := t.Context()
	original := hookSession(t)
	uuid, err := original.UUID(ctx)
	hookCheck(t, err)
	calls := 0
	cb := &ra.Callbacks{}
	cb.Auth.Prompt.Username = func(_ context.Context, realm, _ string, _ bool) (*auth.Credentials, error) {
		calls++
		if realm != uuid {
			t.Fatalf("realm %q, want %q", realm, uuid)
		}
		return &auth.Credentials{Username: "alice"}, nil
	}
	opened, _, err := ra.Open(ctx, original.URL(), cb)
	hookCheck(t, err)
	s := opened.(*Session)
	if calls != 0 {
		t.Fatal("prompted on open")
	}
	hookCheck(t, hookCommit(t, s, 0, nil))
	props, err := s.RevProps(ctx, 1)
	hookCheck(t, err)
	if string(props["svn:author"]) != "alice" {
		t.Fatal(props)
	}
	hookCheck(t, s.Lock(ctx, map[string]svn.Revnum{hookFile: 1}, "", false, nil))
	lock, err := s.GetLock(ctx, hookFile)
	hookCheck(t, err)
	if lock == nil || lock.Owner != "alice" || calls != 1 {
		t.Fatalf("lock %+v, prompts %d", lock, calls)
	}
	tokens := map[string]string{hookFile: lock.Token}
	s.SetUser("mallory")
	if err := s.Unlock(ctx, tokens, false, nil); !errors.Is(err, svn.ErrFSLockOwnerMismatch) {
		t.Fatalf("unlock: %v", err)
	}
	if err := hookCommit(t, s, 1, tokens); !errors.Is(err, svn.ErrFSLockOwnerMismatch) {
		t.Fatalf("commit: %v", err)
	}
	s.SetUser("")
	if err := s.Lock(ctx, map[string]svn.Revnum{hookFile: 1}, "", true, nil); !errors.Is(err, svn.ErrFSNoUser) {
		t.Fatalf("anonymous lock: %v", err)
	}
	if err := hookCommit(t, s, 1, tokens); !errors.Is(err, svn.ErrFSNoUser) {
		t.Fatalf("anonymous commit: %v", err)
	}
	s.SetUser("alice")
	if err := hookCommit(t, s, 1, nil); !errors.Is(err, svn.ErrFSBadLockToken) {
		t.Fatalf("missing token: %v", err)
	}
	hookCheck(t, hookCommit(t, s, 1, tokens))
}

func TestSessionCannotDeleteOthersLockedTree(t *testing.T) {
	ctx := t.Context()
	s := readFixture(t)
	s.SetUser("bob")
	ed, err := s.GetCommitEditor(ctx, nil, nil, false, nil)
	hookCheck(t, err)
	root, err := ed.OpenRoot(ctx, 2)
	hookCheck(t, err)
	hookCheck(t, root.DeleteEntry(ctx, "hidden", 2))
	hookCheck(t, root.Close(ctx))
	if err := ed.CloseEdit(ctx); !errors.Is(err, svn.ErrFSLockOwnerMismatch) {
		t.Fatalf("delete: %v", err)
	}
}

func installHookDump(t *testing.T, dir string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("hook dump requires POSIX shell scripts")
	}
	t.Setenv("GO_SVN_HOOK_SECRET", "must-not-leak")
	hookCheck(t, os.WriteFile(filepath.Join(dir, "conf", "hooks-env"), []byte("[default]\nDEFAULT_VAR=default\n[start-commit]\nCUSTOM_VAR=custom\n"), 0o600))
	for _, name := range []string{"start-commit", "pre-commit", "post-commit", "pre-revprop-change", "post-revprop-change", "pre-lock", "post-lock", "pre-unlock", "post-unlock"} {
		script := `#!/bin/sh
{
 printf '%s' "${0##*/}"
 printf '<%s>' "$@"
 printf '\n'
 /usr/bin/env | /usr/bin/sort
 printf 'stdin:'
 /bin/cat
 printf ':end\n'
} >> "$1/events"
`
		if name == "pre-lock" {
			script += "printf '%s' '" + hookToken + "'\n"
		}
		hookCheck(t, os.WriteFile(filepath.Join(dir, "hooks", name), []byte(script), 0o700))
	}
}

func runHookSequence(t *testing.T, s *Session) {
	t.Helper()
	ctx := t.Context()
	s.SetUser("alice")
	hookCheck(t, hookCommit(t, s, 0, nil))
	for _, v := range [][]byte{[]byte("one"), []byte("two"), nil} {
		hookCheck(t, s.ChangeRevProp(ctx, 1, "test:p", v, nil, true))
	}
	for _, force := range []bool{false, true} {
		hookCheck(t, s.Lock(ctx, map[string]svn.Revnum{hookFile: 1}, "comment", force, nil))
	}
	tokens := map[string]string{hookFile: hookToken}
	hookCheck(t, hookCommit(t, s, 1, tokens))
	hookCheck(t, s.Unlock(ctx, tokens, false, nil))
	hookCheck(t, s.Lock(ctx, map[string]svn.Revnum{hookFile: 2}, "comment", false, nil))
	s.SetUser("bob")
	hookCheck(t, s.Unlock(ctx, map[string]string{hookFile: ""}, true, nil))
}

func hookEvents(t *testing.T, dir string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "events")) //nolint:gosec // G304: the hook writes this fixed log in the test repository.
	hookCheck(t, err)
	return strings.ReplaceAll(string(data), dir, "REPO")
}

func TestAnonymousBreakLockHooks(t *testing.T) {
	ctx := t.Context()
	s := hookSession(t)
	s.SetUser("alice")
	hookCheck(t, hookCommit(t, s, 0, nil))
	hookCheck(t, s.Lock(ctx, map[string]svn.Revnum{hookFile: 1}, "", false, nil))
	dir := s.repository.Path()
	installHookDump(t, dir)
	s.SetUser("")
	for _, force := range []bool{false, true} {
		err := s.Unlock(ctx, map[string]string{hookFile: ""}, force, nil)
		if !errors.Is(err, svn.ErrFSNoUser) {
			t.Fatalf("break=%v: %v", force, err)
		}
	}
	events := hookEvents(t, dir)
	if strings.Count(events, "pre-unlock<") != 1 || !strings.Contains(events, "pre-unlock<REPO></a b><><><1>") || strings.Contains(events, "post-unlock<") {
		t.Fatal(events)
	}
	lock, err := s.GetLock(ctx, hookFile)
	hookCheck(t, err)
	if lock == nil || lock.Owner != "alice" {
		t.Fatalf("lock after anonymous break: %+v", lock)
	}
}

func TestSessionHooks(t *testing.T) {
	s := hookSession(t)
	s.repository = s.repository.WithClientCapabilities([]string{"mergeinfo", "depth"})
	dir := s.repository.Path()
	installHookDump(t, dir)
	runHookSequence(t, s)
	events := hookEvents(t, dir)
	start, _, _ := strings.Cut(events, "pre-commit<")
	if strings.Contains(events, "GO_SVN_HOOK_SECRET") || strings.Contains(start, "DEFAULT_VAR=") || !strings.Contains(start, "CUSTOM_VAR=custom") {
		t.Fatal(events)
	}
	for _, want := range []string{"start-commit<REPO><alice><mergeinfo:depth>", "DEFAULT_VAR=default", "stdin:LOCK-TOKENS:\n/a%20b|" + hookToken + "\n\n:end", "pre-revprop-change<REPO><1><alice><test:p><A>", "post-revprop-change<REPO><1><alice><test:p><M>", "post-revprop-change<REPO><1><alice><test:p><D>", "pre-lock<REPO></a b><alice><comment><0>", "pre-lock<REPO></a b><alice><comment><1>", "pre-unlock<REPO></a b><alice><" + hookToken + "><0>", "pre-unlock<REPO></a b><bob><><1>", "post-unlock<REPO><bob>", "stdin:/a b\n:end"} {
		if !strings.Contains(events, want) {
			t.Errorf("missing %q in %s", want, events)
		}
	}
	for _, v := range []string{"one", "two"} {
		if strings.Count(events, "stdin:"+v+":end") != 2 {
			t.Fatal(events)
		}
	}
}

func TestInvalidHookToken(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX shell scripts")
	}
	s := hookSession(t)
	s.SetUser("bob")
	hookCheck(t, hookCommit(t, s, 0, nil))
	for _, token := range []string{"wrong:token", "opaquelocktoken:é", "opaquelocktoken:x\n"} {
		hookCheck(t, os.WriteFile(filepath.Join(s.repository.Path(), "hooks", "pre-lock"), []byte("#!/bin/sh\nprintf '"+token+"'"), 0o755))
		if err := s.Lock(t.Context(), map[string]svn.Revnum{hookFile: 1}, "", false, nil); !errors.Is(err, svn.ErrFSBadLockToken) {
			t.Fatalf("%q: %v", token, err)
		}
		if l, err := s.GetLock(t.Context(), hookFile); err != nil || l != nil {
			t.Fatalf("lock %+v: %v", l, err)
		}
	}
}

func TestBatchPostHookFailures(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX shell scripts")
	}
	ctx := t.Context()
	s := readFixture(t)
	s.SetUser("bob")
	dir := s.repository.Path()
	for name, body := range map[string]string{"pre-lock": "printf 'opaquelocktoken:token '", "post-lock": "/bin/cat >> \"$1/events\"; exit 1", "post-unlock": "/bin/cat >> \"$1/events\"; exit 1"} {
		hookCheck(t, os.WriteFile(filepath.Join(dir, "hooks", name), []byte("#!/bin/sh\n"+body+"\n"), 0o700))
	}
	tokens := map[string]string{}
	err := s.Lock(ctx, map[string]svn.Revnum{"a": 2, "hidden/b": 2}, "", true, func(name string, l *svn.Lock, err error) error {
		hookCheck(t, err)
		if l.Token != "opaquelocktoken:token " {
			t.Fatalf("token %q", l.Token)
		}
		tokens[name] = l.Token
		return nil
	})
	if !errors.Is(err, svn.ErrReposPostLockHookFailed) || len(tokens) != 2 {
		t.Fatalf("lock %v: %v", tokens, err)
	}
	err = s.Unlock(ctx, tokens, false, nil)
	if !errors.Is(err, svn.ErrReposPostUnlockHookFailed) {
		t.Fatal(err)
	}
	if got := hookEvents(t, dir); got != strings.Repeat("/trunk/a\n/trunk/hidden/b\n", 2) {
		t.Fatal(got)
	}
	for name := range tokens {
		if l, err := s.GetLock(ctx, name); err != nil || l != nil {
			t.Fatalf("lock %+v: %v", l, err)
		}
	}
}
