package ralocal

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

func TestAuthzWriteCommands(t *testing.T) {
	ctx := t.Context()
	s := readFixture(t)
	s.SetUser("")
	denied := func(err error) {
		t.Helper()
		if !errors.Is(err, svn.ErrRANotAuthorized) {
			t.Fatalf("want command denial, got %v", err)
		}
	}
	var paths []string
	s.SetAuthz(func(_ context.Context, path string, write, recursive bool) (bool, error) {
		if !write || recursive {
			t.Fatalf("unexpected access %q write=%v recursive=%v", path, write, recursive)
		}
		paths = append(paths, path)
		if path == "/trunk/hidden/b" {
			return false, errors.New("lookup failed")
		}
		return path != "/trunk/denied", nil
	})
	tokens := map[string]string{"a": hookToken}
	_, err := s.GetCommitEditor(ctx, nil, tokens, true, nil)
	denied(err)
	denied(s.Lock(ctx, map[string]svn.Revnum{"a": 2}, "", true, nil))
	denied(s.Unlock(ctx, tokens, false, nil))
	if !slices.Equal(paths, []string{"", "", ""}) {
		t.Fatalf("anonymous checks %q", paths)
	}
	s.SetUser("alice")
	paths = nil
	_, err = s.GetCommitEditor(ctx, nil, map[string]string{"hidden/b": hookToken}, false, nil)
	denied(err)
	ed, err := s.GetCommitEditor(ctx, nil, tokens, true, nil)
	hookCheck(t, err)
	defer func() {
		if abortErr := ed.AbortEdit(ctx); abortErr != nil {
			t.Errorf("abort edit: %v", abortErr)
		}
	}()
	root, err := ed.OpenRoot(ctx, 2)
	hookCheck(t, err)
	if _, addFileErr := root.AddFile(ctx, "denied", nil); !errors.Is(addFileErr, svn.ErrAuthzUnwritable) {
		t.Fatalf("editor denial: %v", addFileErr)
	}
	if !slices.Equal(paths, []string{"", "/trunk/hidden/b", "", "/trunk/a", "", "/trunk/denied"}) {
		t.Fatalf("commit checks %q", paths)
	}
	s.SetAuthz(func(context.Context, string, bool, bool) (bool, error) {
		return false, errors.New("global lookup failed")
	})
	_, err = s.GetCommitEditor(ctx, nil, nil, false, nil)
	denied(err)
	denied(s.Unlock(ctx, tokens, true, nil))
	denied(s.Lock(ctx, map[string]svn.Revnum{"a": 2}, "", true, nil))
}

func TestAuthzPreservesUnsetIdentity(t *testing.T) {
	s := hookSession(t)
	s.SetAuthz(func(context.Context, string, bool, bool) (bool, error) { return true, nil })
	hookCheck(t, hookCommit(t, s, 0, nil))
	props, err := s.repository.RevisionProps(t.Context(), 1)
	hookCheck(t, err)
	if author := string(props["svn:author"]); author != "forged" {
		t.Fatalf("authz changed caller-supplied author to %q", author)
	}
}

func TestAnonymousAuthzCommit(t *testing.T) {
	s := hookSession(t)
	s.SetUser("")
	s.SetAuthz(func(context.Context, string, bool, bool) (bool, error) { return true, nil })
	hookCheck(t, hookCommit(t, s, 0, nil))
	props, err := s.repository.RevisionProps(t.Context(), 1)
	hookCheck(t, err)
	if author := string(props["svn:author"]); author != "" {
		t.Fatalf("anonymous author %q", author)
	}
}

func TestAuthzMixedLocks(t *testing.T) {
	ctx := t.Context()
	s := readFixture(t)
	s.SetUser("bob")
	s.SetAuthz(func(_ context.Context, path string, write, recursive bool) (bool, error) {
		if !write || recursive {
			t.Fatalf("unexpected access %q", path)
		}
		return path != "/trunk/hidden/b", nil
	})
	var calls []string
	report := func(name string, lock *svn.Lock, err error) error {
		calls = append(calls, name)
		if name == "hidden/b" {
			if lock != nil || !errors.Is(err, svn.ErrRANotAuthorized) {
				t.Fatalf("denied: %v %v", lock, err)
			}
		} else {
			hookCheck(t, err)
		}
		return nil
	}
	targets := map[string]svn.Revnum{"hidden/b": 2, "a": 2}
	hookCheck(t, s.Lock(ctx, targets, "", true, report))
	hookCheck(t, s.Unlock(ctx, map[string]string{"hidden/b": "", "a": ""}, true, report))
	if len(targets) != 2 || !slices.Equal(calls, []string{"a", "hidden/b", "a", "hidden/b"}) {
		t.Fatalf("targets %v callbacks %q", targets, calls)
	}
	lock, err := s.repository.GetLock(ctx, "trunk/hidden/b")
	hookCheck(t, err)
	if lock == nil || lock.Owner != "alice" {
		t.Fatalf("denied lock changed: %v", lock)
	}
}
