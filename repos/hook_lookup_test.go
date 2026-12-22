package repos

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestHookExtensions(t *testing.T) {
	if got := hookExtensions("windows"); !slices.Equal(got, []string{".exe", ".cmd", ".bat", ".wsf"}) {
		t.Fatalf("Windows extensions = %q", got)
	}
	if got := hookExtensions("linux"); !slices.Equal(got, []string{""}) {
		t.Fatalf("Unix extensions = %q", got)
	}
}

func TestHookStartFailure(t *testing.T) {
	repo := &Repository{path: t.TempDir()}
	if err := os.Mkdir(filepath.Join(repo.Path(), "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	testutil.InstallAcceptingHook(t, repo.Path(), "pre-commit")
	_, err := repo.RunHook(t.Context(), "pre-commit", []string{"invalid\x00argument"}, nil)
	if !errors.Is(err, svn.ErrReposBadArgs) || !strings.Contains(err.Error(), "Failed to start") {
		t.Fatalf("start failure: %v", err)
	}
}

func TestRevisionPropHooks(t *testing.T) {
	ctx := t.Context()
	repo, err := Create(ctx, filepath.Join(t.TempDir(), "repo"), CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(repo.Path(), "ran-post")
	if runtime.GOOS == "windows" {
		writeHook(t, repo.Path(), "post-revprop-change.bat", "@echo ran >\"%~1\\ran-post\"\r\n")
	} else {
		writeHook(t, repo.Path(), "post-revprop-change", "#!/bin/sh\necho ran >\"$1/ran-post\"\n")
	}
	change := func(old []byte) error {
		return repo.ChangeRevisionProp(ctx, 0, "test:p", []byte("new"), old, false)
	}
	const disabled = "Repository has not been enabled to accept revision propchanges;\nask the administrator to create a pre-revprop-change hook"
	if changeErr := change(nil); !errors.Is(changeErr, svn.ErrReposDisabledFeature) || changeErr.Error() != disabled {
		t.Fatalf("missing hook: %v", changeErr)
	}
	private := repo.WithRevpropHooks(false, false)
	for _, view := range []*Repository{repo, private} {
		if changeRevisionPropErr := view.ChangeRevisionProp(ctx, 0, "svn:log", []byte("bad\r"), nil, true); !errors.Is(changeRevisionPropErr, svn.ErrBadPropertyValue) {
			t.Fatalf("validation before hooks: %v", changeRevisionPropErr)
		}
	}
	const date = "2020-01-01T00:00:00.000000Z\n"
	if changeRevisionPropErr := private.ChangeRevisionProp(ctx, 0, "svn:date", []byte(date), nil, true); changeRevisionPropErr != nil {
		t.Fatal(changeRevisionPropErr)
	}
	if changeRevisionPropErr := private.ChangeRevisionProp(ctx, 0, "svn:date", []byte("badZ"), nil, true); !errors.Is(changeRevisionPropErr, svn.ErrBadPropertyValue) {
		t.Fatalf("invalid date: %v", changeRevisionPropErr)
	}
	const pre = "pre-revprop-change"
	if runtime.GOOS == "windows" {
		writeHook(t, repo.Path(), pre+".bat", "@echo denied >&2\r\n@exit 1\r\n")
	} else {
		writeHook(t, repo.Path(), pre, "#!/bin/sh\necho denied >&2\nexit 1\n")
	}
	if changeErr := change(nil); !errors.Is(changeErr, svn.ErrReposHookFailure) || !strings.Contains(changeErr.Error(), "denied") {
		t.Fatalf("veto: %v", changeErr)
	}
	if changeRevisionPropErr := private.ChangeRevisionProp(ctx, 0, "other", []byte{}, nil, false); changeRevisionPropErr != nil {
		t.Fatal(changeRevisionPropErr)
	}
	postOnly := private.WithRevpropHooks(false, true)
	if changeRevisionPropErr := postOnly.ChangeRevisionProp(ctx, 0, "other", nil, nil, false); !errors.Is(changeRevisionPropErr, svn.ErrFSPropBasevalueMismatch) {
		t.Fatalf("empty property matched absent: %v", changeRevisionPropErr)
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("post hook disabled or stale: %v", statErr)
	}
	if changeRevisionPropErr := postOnly.ChangeRevisionProp(ctx, 0, "other", nil, []byte{}, false); changeRevisionPropErr != nil {
		t.Fatal(changeRevisionPropErr)
	}
	if removeErr := os.Remove(marker); removeErr != nil {
		t.Fatalf("expected post hook: %v", removeErr)
	}
	preOnly := private.WithRevpropHooks(true, false)
	if changeRevisionPropErr := preOnly.ChangeRevisionProp(ctx, 0, "other", []byte("x"), nil, false); !errors.Is(changeRevisionPropErr, svn.ErrReposHookFailure) {
		t.Fatalf("expected veto: %v", changeRevisionPropErr)
	}
	testutil.InstallAcceptingHook(t, repo.Path(), pre)
	if changeRevisionPropErr := preOnly.ChangeRevisionProp(ctx, 0, "other", []byte("x"), nil, false); changeRevisionPropErr != nil {
		t.Fatal(changeRevisionPropErr)
	}
	if changeErr := change([]byte("wrong")); !errors.Is(changeErr, svn.ErrFSPropBasevalueMismatch) {
		t.Fatalf("stale property: %v", changeErr)
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("post hook before success: %v", statErr)
	}
	if changeErr := change(nil); changeErr != nil {
		t.Fatal(changeErr)
	}
	props, err := repo.RevisionProps(ctx, 0)
	if err != nil || string(props["test:p"]) != "new" || string(props["svn:date"]) != date {
		t.Fatalf("properties = %v, error = %v", props, err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatal(err)
	}
}

func TestHookLookup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX execute permissions and symlinks")
	}
	for _, name := range []string{"pre-commit", "pre-lock", "pre-revprop-change"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			repo, err := Create(ctx, filepath.Join(t.TempDir(), "repo"), CreateOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if name == "pre-lock" {
				if err := commitHookFile(repo, nil); err != nil {
					t.Fatal(err)
				}
			}
			run := func() error {
				switch name {
				case "pre-commit":
					return commitHookFile(repo, nil)
				case "pre-lock":
					_, err := repo.Lock(ctx, "file", "token", "owner", "", time.Time{}, false)
					return err
				default:
					return repo.ChangeRevisionProp(ctx, 0, "test:p", []byte("new"), nil, true)
				}
			}
			path := filepath.Join(repo.Path(), "hooks", name)
			if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := run(); !errors.Is(err, svn.ErrReposHookFailure) {
				t.Fatalf("non-executable: %v", err)
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("missing", path); err != nil {
				t.Fatal(err)
			}
			if err := run(); !errors.Is(err, svn.ErrReposHookFailure) || err.Error() != "Failed to run '"+path+"' hook; broken symlink" {
				t.Fatalf("broken link: %v", err)
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(path, 0o755); err != nil {
				t.Fatal(err)
			}
			var want error
			if name == "pre-revprop-change" {
				want = svn.ErrReposDisabledFeature
			}
			if err := run(); !errors.Is(err, want) {
				t.Fatalf("directory: %v, want %v", err, want)
			}
		})
	}
}
