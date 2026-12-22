package fs_test

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/otuschhoff/go-svn/fs"
	_ "github.com/otuschhoff/go-svn/fs/fsfs"
	"github.com/otuschhoff/go-svn/repos"
)

func ExampleOpen() {
	ctx := context.Background()
	directory, err := os.MkdirTemp("", "go-svn-example-")
	if err != nil {
		return
	}
	defer func() {
		if removeErr := os.RemoveAll(directory); removeErr != nil {
			fmt.Println(removeErr)
		}
	}()
	repository, err := repos.Create(ctx, filepath.Join(directory, "repository"), repos.CreateOptions{})
	if err != nil {
		return
	}
	closeHandle := func(c io.Closer) {
		if closeErr := c.Close(); closeErr != nil {
			fmt.Println(closeErr)
		}
	}
	defer closeHandle(repository)
	filesystem, err := fs.Open(ctx, repository.Path())
	if err != nil {
		return
	}
	if closer, ok := filesystem.(io.Closer); ok {
		defer closeHandle(closer)
	}
	revision, err := filesystem.YoungestRevision(ctx)
	if err != nil {
		return
	}
	fmt.Println(revision)
	// Output: 0
}
