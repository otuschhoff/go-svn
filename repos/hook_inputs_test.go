package repos

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
)

func TestHookEnvironmentSelection(t *testing.T) {
	repo := &Repository{path: t.TempDir()}
	check := func(name string, want ...string) {
		t.Helper()
		got, err := repo.hookEnvironment(t.Context(), name)
		inherit := runtime.GOOS == "windows" && len(want) == 0
		if err != nil || (got == nil) != inherit || !slices.Equal(got, want) {
			t.Fatalf("%s env %#v: %v, want %v (inherit=%t)", name, got, err, want, inherit)
		}
	}
	check("pre-commit")
	dir := filepath.Join(repo.path, "conf")
	if err := os.Mkdir(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "hooks-env"), []byte("[default]\nFallback=1\n[pre-commit]\nCustom: yes\n[post-commit]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	check("pre-commit", "Custom=yes")
	check("post-commit", "Fallback=1")
	check("start-commit", "Fallback=1")
}

func TestLockTokenContent(t *testing.T) {
	if got := lockTokenContent(nil); len(got) != 0 {
		t.Fatalf("no tokens: %q", got)
	}
	got := lockTokenContent(map[string]string{"/é%20#?": "b", "/a b|<>\"\\^`{}": "a"})
	if string(got) != "LOCK-TOKENS:\n/a%20b%7C%3C%3E%22%5C%5E%60%7B%7D|a\n/é%20#?|b\n\n" {
		t.Fatalf("tokens: %q", got)
	}
}
