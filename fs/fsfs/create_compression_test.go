package fsfs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
)

// Create accepts the zlib levels that fsfs.conf allows, and no others.
func TestCreateZlibLevels(t *testing.T) {
	t.Parallel()
	for level := range 11 {
		dir := filepath.Join(t.TempDir(), "repo")
		value := fmt.Sprintf("zlib-%d", level)
		filesystem, err := Create(t.Context(), dir, CreateOptions{Compression: Compression(value)})
		if level < 1 || level > maxZlibLevel {
			if !errors.Is(err, svn.ErrIncorrectParams) {
				t.Errorf("%s: %v, want ErrIncorrectParams", value, err)
			}
			if _, err = os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s left a directory: %v", value, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", value, err)
			continue
		}
		if got := filesystem.config; got.Compression != CompressionZlib || got.CompressionLevel != level {
			t.Errorf("%s: opened as %s level %d", value, got.Compression, got.CompressionLevel)
		}
		if err = filesystem.Close(); err != nil {
			t.Error(err)
		}
	}
}
