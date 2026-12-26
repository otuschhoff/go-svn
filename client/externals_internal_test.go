package client

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/wc"
)

func TestRestorePendingExternalRemovalsJoinsErrors(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	orig := context.Canceled
	if got := joinRestoreError(orig, nil); got != orig { //nolint:errorlint // intentionally checks exact identity without wrapping
		t.Fatalf("joinRestoreError(orig, nil) = %v, want exact orig", got)
	}

	db, err := wc.Create(ctx, filepath.Join(t.TempDir(), "wc"), wc.CreateOptions{
		RepositoryRoot: "file:///repo",
		RepositoryUUID: "uuid-1",
		RepositoryPath: "",
		Revision:       1,
		Depth:          svn.DepthInfinity,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Close the database so RegisterExternal fails for every pending entry.
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}

	pending := []wc.External{
		{LocalPath: "kept", Kind: svn.NodeDir, DefinitionPath: "", DefinitionReposPath: "a"},
		{LocalPath: "drop1", Kind: svn.NodeDir, DefinitionPath: "", DefinitionReposPath: "b"},
		{LocalPath: "drop2", Kind: svn.NodeDir, DefinitionPath: "", DefinitionReposPath: "c"},
	}
	restoreErr := restorePendingExternalRemovals(ctx, db, pending, map[string]bool{"kept": true})
	if restoreErr == nil {
		t.Fatal("restorePendingExternalRemovals(closed db) = nil, want error")
	}
	combined := joinRestoreError(orig, restoreErr)
	if !errors.Is(combined, context.Canceled) {
		t.Fatalf("combined error %v lost original context.Canceled", combined)
	}
	// Verify both dropped entries were attempted (neither skipped after the first error).
	if joined, ok := restoreErr.(interface{ Unwrap() []error }); !ok || len(joined.Unwrap()) != 2 {
		t.Fatalf("restoreErr = %v, want 2 joined restoration errors", restoreErr)
	}
}
