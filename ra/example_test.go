package ra_test

import (
	"context"
	"fmt"
	"os"

	"github.com/otuschhoff/go-svn/ra"
	_ "github.com/otuschhoff/go-svn/ra/ralocal"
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
	repository, err := repos.Create(ctx, directory+"/repository", repos.CreateOptions{})
	if err != nil {
		return
	}
	repositoryURL := repository.URL()
	session, _, err := ra.Open(ctx, repositoryURL, nil)
	if err != nil {
		return
	}
	defer func() {
		if closeErr := session.Close(); closeErr != nil {
			fmt.Println(closeErr)
		}
	}()
	revision, err := session.LatestRevision(ctx)
	if err != nil {
		return
	}
	fmt.Println(revision)
	// Output: 0
}
