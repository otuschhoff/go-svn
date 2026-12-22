package wc

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestEntriesPublishRollback(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dirs := []string{root, filepath.Join(root, "child")}
	for _, dir := range dirs {
		if err := os.MkdirAll(filepath.Join(dir, ".svn"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// A missing staged .svn makes the final rename fail after both backups.
	stage := filepath.Join(root, "stage")
	u := entriesUpgrade{root: root, dirs: dirs}
	if err := u.publish(stage, filepath.Join(stage, "legacy")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("publish = %v, want missing staged admin area", err)
	}
	for _, dir := range dirs {
		if _, err := os.Stat(filepath.Join(dir, ".svn")); err != nil {
			t.Fatalf("missing original admin area after rollback: %v", err)
		}
	}
}
