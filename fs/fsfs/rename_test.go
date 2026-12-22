package fsfs

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/internal/testutil"
)

func TestReplaceReadOnlyFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "file")
	if err := os.WriteFile(path, []byte("old"), 0o444); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenInRoot(dir, "file")
	if err != nil {
		t.Fatal(err)
	}
	// A Windows reader can temporarily prevent the rename.
	closed := make(chan error, 1)
	time.AfterFunc(25*time.Millisecond, func() { closed <- f.Close() })
	err = writeFileAtomic(path, []byte("new"), 0o666)
	if closeErr := <-closed; closeErr != nil {
		t.Fatal(closeErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	if got := testutil.ReadFile(t, path); string(got) != "new" {
		t.Fatalf("replacement: %q", got)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm()&0o200 != 0 {
		t.Fatalf("read-only mode lost: %v, %v", info, err)
	}
}
