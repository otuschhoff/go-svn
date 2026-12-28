package repos

import (
	"bufio"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/delta"
	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

func TestAnonymousCommitOmitsAuthor(t *testing.T) {
	repository, err := Create(t.Context(), filepath.Join(t.TempDir(), "repository"), CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	// commitHookFile supplies an author that the anonymous view must remove.
	if err = commitHookFile(t.Context(), repository.WithUser(""), nil); err != nil {
		t.Fatal(err)
	}
	props, err := repository.RevisionProps(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if author, ok := props["svn:author"]; ok {
		t.Fatalf("anonymous commit stored svn:author = %q", author)
	}
}

func TestCommitHooks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX hook fixture is not executable on Windows")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("POSIX shell is not installed")
	}
	t.Run("pre-commit veto removes transaction", func(t *testing.T) {
		repositoryPath := filepath.Join(t.TempDir(), "repository")
		repository, err := Create(t.Context(), repositoryPath, CreateOptions{Format: 8})
		if err != nil {
			t.Fatal(err)
		}
		writeHook(t, repositoryPath, "pre-commit", "#!/bin/sh\necho rejected >&2\nexit 1\n")
		err = commitHookFile(t.Context(), repository, nil)
		if err == nil || !strings.Contains(err.Error(), "rejected") {
			t.Fatalf("commit error = %v", err)
		}
		entries, err := os.ReadDir(filepath.Join(repositoryPath, "db", "transactions"))
		if err != nil || len(entries) != 0 {
			t.Fatalf("transactions after veto = %v, error = %v", entries, err)
		}
	})

	t.Run("arguments environment and post warning", func(t *testing.T) {
		repositoryPath := filepath.Join(t.TempDir(), "repository")
		repository, err := Create(t.Context(), repositoryPath, CreateOptions{Format: 8})
		if err != nil {
			t.Fatal(err)
		}
		environment := "[default]\nHOOK_DEFAULT = inherited\nHOOK_OVERRIDE = default\n[start-commit]\nHOOK_OVERRIDE = selected\n"
		if err := os.WriteFile(filepath.Join(repositoryPath, "conf", "hooks-env"), []byte(environment), 0o666); err != nil {
			t.Fatal(err)
		}
		startOutput := filepath.Join(repositoryPath, "start-hook-output")
		writeHook(t, repositoryPath, "start-commit", "#!/bin/sh\nprintf '%s|%s|%s|%s|%s|%s' \"$#\" \"$1\" \"$2\" \"$4\" \"$HOOK_DEFAULT\" \"$HOOK_OVERRIDE\" > \"$1/start-hook-output\"\n")
		writeHook(t, repositoryPath, "post-commit", "#!/bin/sh\necho post-warning >&2\nexit 1\n")
		var info *ra.CommitInfo
		if err := commitHookFile(t.Context(), repository, func(value *ra.CommitInfo) error { info = value; return nil }); err != nil {
			t.Fatal(err)
		}
		output := testutil.ReadFile(t, startOutput)
		if fields := strings.Split(string(output), "|"); len(fields) != 6 || fields[0] != "4" || fields[1] != repositoryPath || fields[2] != "author" || fields[4] != "" || fields[5] != "selected" {
			t.Fatalf("start-commit output = %q", output)
		}
		if info == nil || !strings.Contains(info.PostCommitError, "post-warning") {
			t.Fatalf("commit info = %#v", info)
		}
		if youngest, err := repository.Youngest(t.Context()); err != nil || youngest != 1 {
			t.Fatalf("youngest = %d, error = %v", youngest, err)
		}
	})
}

// config_file.c:parse_section_name preserves spaces up to the first ']';
// hooks.c:run_hook_cmd selects the matching section or default, never both.
func TestHookEnvironmentSectionNames(t *testing.T) {
	repository := &Repository{path: t.TempDir()}
	dir := filepath.Join(repository.path, "conf")
	if err := os.Mkdir(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	for header, want := range map[string]string{
		"[ start-commit ]":         "HOOK_DEFAULT=inherited HOOK_OVERRIDE=default",
		"[start-commit] ignored ]": "HOOK_OVERRIDE=selected",
	} {
		environment := "[default]\nHOOK_DEFAULT = inherited\nHOOK_OVERRIDE = default\n" + header + "\nHOOK_OVERRIDE = selected\n"
		if err := os.WriteFile(filepath.Join(dir, "hooks-env"), []byte(environment), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := repository.hookEnvironment(t.Context(), "start-commit")
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(got)
		if strings.Join(got, " ") != want {
			t.Errorf("%s: got %q, want %q", header, got, want)
		}
	}
}

func TestHookEnvironmentScanError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hooks-env")
	contents := "[default]\nFALLBACK=yes\n[pre-commit]\nVALUE=" + strings.Repeat("x", bufio.MaxScanTokenSize)
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	repo := Repository{}.WithHooksEnv(path)
	if got, err := repo.hookEnvironment(t.Context(), "pre-commit"); got != nil || !errors.Is(err, bufio.ErrTooLong) {
		t.Fatalf("oversized line: got %q, %v; want no environment and a scanner error", got, err)
	}

	oversizedFile := "[default]\n" + strings.Repeat("KEY=value\n", maxHooksEnvBytes/10+16)
	if err := os.WriteFile(path, []byte(oversizedFile), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := repo.hookEnvironment(t.Context(), "pre-commit"); got != nil || !errors.Is(err, svn.ErrMalformedFile) {
		t.Fatalf("oversized file: got %q, %v; want ErrMalformedFile", got, err)
	}
}

func commitHookFile(ctx context.Context, repository *Repository, callback func(*ra.CommitInfo) error) error {
	editor, err := repository.GetCommitEditor(ctx, CommitOptions{RepositoryURL: repository.URL(), Properties: svn.Props{"svn:author": []byte("author"), "svn:log": []byte("hook test")}, Callback: callback})
	if err != nil {
		return err
	}
	root, err := editor.OpenRoot(ctx, 0)
	if err != nil {
		return err
	}
	file, err := root.AddFile(ctx, "file", nil)
	if err != nil {
		return err
	}
	handler, err := file.ApplyTextDelta(ctx, nil)
	if err != nil {
		return err
	}
	content := []byte("hook content\n")
	if err := handler.Window(&delta.Window{TargetLength: len(content), Ops: []delta.Op{{Kind: delta.OpNew, Length: len(content)}}, NewData: content}); err != nil {
		return err
	}
	if err := handler.Close(); err != nil {
		return err
	}
	if err := file.Close(ctx, nil); err != nil {
		return err
	}
	if err := root.Close(ctx); err != nil {
		return err
	}
	return editor.CloseEdit(ctx)
}

func writeHook(t *testing.T, repositoryPath, name, contents string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(repositoryPath, "hooks", name), []byte(contents), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestWithHookRunnerInProcess(t *testing.T) {
	repository, err := Create(t.Context(), filepath.Join(t.TempDir(), "repository"), CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	var invoked []string
	view := repository.WithHookRunner(func(_ context.Context, name string, _ []string, _ []byte) (string, error) {
		invoked = append(invoked, name)
		return "", nil
	})
	if err := commitHookFile(t.Context(), view, nil); err != nil {
		t.Fatal(err)
	}
	want := []string{"start-commit", "pre-commit", "post-commit"}
	if !slices.Equal(invoked, want) {
		t.Fatalf("invoked hooks = %v, want %v", invoked, want)
	}
}
