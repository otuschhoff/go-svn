package wc

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
)

func TestPrepareWorkingFileSpecialCloseFailure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	temporary, err := os.CreateTemp(dir, "install-")
	if err != nil {
		t.Fatal(err)
	}
	testutil.Close(t, temporary)
	info := &Info{Path: filepath.Join(dir, "file")}
	source := io.NopCloser(strings.NewReader("link target"))
	if err = prepareWorkingFile(info, "file", source, temporary, true); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("prepareWorkingFile error = %v, want closed file", err)
	}
	for _, name := range []string{temporary.Name(), info.Path} {
		if _, statErr := os.Lstat(name); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("unexpected installation artifact %q: %v", name, statErr)
		}
	}
}

func TestPrepareWorkingFileOversizedSpecial(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	temporary, err := os.CreateTemp(dir, "install-")
	if err != nil {
		t.Fatal(err)
	}
	info := &Info{Path: filepath.Join(dir, "file")}
	data := "link " + strings.Repeat("x", maxSpecialFileBytes)
	if err = prepareWorkingFile(info, "file", io.NopCloser(strings.NewReader(data)), temporary, true); err != nil {
		t.Fatal(err)
	}
	if got := testutil.ReadFile(t, info.Path); string(got) != data {
		t.Fatalf("installed %d bytes, want original %d bytes", len(got), len(data))
	}
}
