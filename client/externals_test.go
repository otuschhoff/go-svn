package client_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/client"
	"github.com/otuschhoff/go-svn/internal/spillbuf"
	"github.com/otuschhoff/go-svn/repos"
	"github.com/otuschhoff/go-svn/svn"
	"github.com/otuschhoff/go-svn/svn/notify"
	"github.com/otuschhoff/go-svn/wc"
)

func TestCheckoutProcessesDirectoryExternals(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionMkdir, Path: "library"},
		{Kind: client.ActionPut, Path: "library/file", Content: []byte("external\n")},
		{Kind: client.ActionSetProperty, Path: "trunk", PropertyName: "svn:externals", PropertyValue: []byte("-r1 ^/library@1 vendor/library\n-r1 ^/library/file@1 external-file\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("seed")}})
	if err != nil {
		t.Fatal(err)
	}

	working := filepath.Join(t.TempDir(), "working")
	if _, err = instance.Checkout(ctx, rootURL+"/trunk", working, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(filepath.Join(working, "vendor", "library", "file")) //nolint:gosec // the test names the file
	if err != nil || string(contents) != "external\n" {
		t.Fatalf("external contents = %q, error = %v", contents, err)
	}
	if _, err = os.Stat(filepath.Join(working, "vendor", "library", ".svn", "wc.db")); err != nil {
		t.Fatalf("external is not a nested working copy: %v", err)
	}
	fileInfo, err := instance.Info(ctx, filepath.Join(working, "external-file"), client.InfoOptions{})
	if err != nil || fileInfo.WorkingCopy == nil || !fileInfo.WorkingCopy.FileExternal {
		t.Fatalf("file external info = %#v, error = %v", fileInfo, err)
	}
	contents, err = os.ReadFile(filepath.Join(working, "external-file")) //nolint:gosec // the test names the file
	if err != nil || string(contents) != "external\n" {
		t.Fatalf("file external contents = %q, error = %v", contents, err)
	}

	t.Run("copy", func(t *testing.T) {
		dst := filepath.Join(working, "copied")
		if err := instance.CopyURLToWC(ctx, rootURL+"/trunk", dst, svn.Revision{}, false); err != nil {
			t.Fatal(err)
		}
		if data, err := os.ReadFile(filepath.Join(dst, "vendor", "library", "file")); err != nil || string(data) != "external\n" { //nolint:gosec // the test names the file
			t.Fatalf("copied external %q: %v", data, err)
		}
	})
	t.Run("retain-unversioned", func(t *testing.T) {
		w := filepath.Join(t.TempDir(), "wc")
		if _, err := instance.Checkout(ctx, rootURL+"/trunk", w, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
			t.Fatal(err)
		}
		lib := filepath.Join(w, "vendor", "library")
		if err := os.WriteFile(filepath.Join(lib, "private"), []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := instance.SetProperty(ctx, w, "svn:externals", nil, false); err != nil {
			t.Fatal(err)
		}
		if _, err := instance.Update(ctx, w, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(lib, "file")); !os.IsNotExist(err) {
			t.Fatalf("external still present: %v", err)
		}
		if data, err := os.ReadFile(filepath.Join(lib, "private")); err != nil || string(data) != "keep" { //nolint:gosec // the test names the file
			t.Fatalf("lost private file: %v", err)
		}
	})
	t.Run("local-definition", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "wc")
		if _, err := instance.Checkout(ctx, rootURL+"/trunk", root, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
			t.Fatal(err)
		}
		added := filepath.Join(root, "added")
		if err := os.Mkdir(added, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := instance.Add(ctx, added, wc.AddOptions{Depth: svn.DepthEmpty}); err != nil {
			t.Fatal(err)
		}
		if err := instance.SetProperty(ctx, added, "svn:externals", []byte("^/library ext"), false); err != nil {
			t.Fatal(err)
		}
		if _, err := instance.Update(ctx, root, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(added, "ext", "file")); err != nil {
			t.Fatal(err)
		}
	})
	ignored := filepath.Join(t.TempDir(), "ignored")
	if _, err := instance.Checkout(ctx, rootURL+"/trunk", ignored, 1, wc.UpdateOptions{Depth: svn.DepthInfinity, IgnoreExternals: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(ignored, "vendor", "library")); !os.IsNotExist(err) {
		t.Fatalf("ignored external exists: %v", err)
	}

	if _, err := instance.Mucc(ctx, rootURL, []client.Action{{Kind: client.ActionSetProperty, Path: "trunk", PropertyName: "svn:externals"}}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("remove externals")}, BaseRevision: 1}); err != nil {
		t.Fatal(err)
	}
	t.Run("incoming-file", func(t *testing.T) {
		w := filepath.Join(t.TempDir(), "wc")
		if _, err := instance.Checkout(ctx, rootURL+"/trunk", w, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
			t.Fatal(err)
		}
		if _, err := instance.Mucc(ctx, rootURL, []client.Action{{Kind: client.ActionPut, Path: "trunk/external-file", Content: []byte("normal")}}, client.MuccOptions{BaseRevision: 2, RevisionProperties: svn.Props{"svn:log": []byte("replace")}}); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(w, "external-file")
		if _, err := instance.Update(ctx, w, 3, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(file); !os.IsNotExist(err) {
			t.Fatalf("expected deferred add: %v", err)
		}
		if _, err := instance.Update(ctx, w, 3, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
			t.Fatal(err)
		}
		if data, err := os.ReadFile(file); err != nil || string(data) != "normal" { //nolint:gosec // the test names the file
			t.Fatalf("ordinary file %q: %v", data, err)
		}
	})
	if _, err := instance.Update(ctx, working, 2, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{filepath.Join("vendor", "library"), "external-file"} {
		if _, err := os.Stat(filepath.Join(working, name)); !os.IsNotExist(err) {
			t.Fatalf("removed external %s remains: %v", name, err)
		}
	}
}

func TestUpdateAmbientDepth(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repo, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repo"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c := client.New(nil)
	if _, err := c.Mucc(ctx, repo.URL(), []client.Action{{Kind: client.ActionPut, Path: "f", Content: []byte("file")}}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("seed")}}); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(t.TempDir(), "wc")
	if _, err := c.Checkout(ctx, repo.URL(), root, 1, wc.UpdateOptions{Depth: svn.DepthEmpty}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Update(ctx, root, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "f")); !os.IsNotExist(err) {
		t.Fatalf("non-sticky update deepened checkout: %v", err)
	}
}

func TestExportProcessesAndIgnoresExternals(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionMkdir, Path: "library"},
		{Kind: client.ActionPut, Path: "library/file", Content: []byte("external\n")},
		{Kind: client.ActionSetProperty, Path: "trunk", PropertyName: "svn:externals", PropertyValue: []byte("^/library vendor\n^/library/file file-external\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("seed")}})
	if err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "export")
	if _, err := instance.Export(ctx, rootURL+"/trunk", destination, client.ExportOptions{}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{filepath.Join("vendor", "file"), "file-external"} {
		contents, err := os.ReadFile(filepath.Join(destination, name)) //nolint:gosec // the test names the file
		if err != nil || string(contents) != "external\n" {
			t.Fatalf("exported external %s = %q, error = %v", name, contents, err)
		}
	}
	ignored := filepath.Join(t.TempDir(), "ignored")
	if _, err := instance.Export(ctx, rootURL+"/trunk", ignored, client.ExportOptions{IgnoreExternals: true}); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(ignored); err != nil || len(entries) != 0 {
		t.Fatalf("ignored export entries = %v, error = %v", entries, err)
	}
}

func TestCommitIncludesDirectoryExternal(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionMkdir, Path: "library"},
		{Kind: client.ActionPut, Path: "library/file", Content: []byte("one\n")},
		{Kind: client.ActionSetProperty, Path: "trunk", PropertyName: "svn:externals", PropertyValue: []byte("^/library vendor\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("seed")}})
	if err != nil {
		t.Fatal(err)
	}
	working := filepath.Join(t.TempDir(), "working")
	if _, err := instance.Checkout(ctx, rootURL+"/trunk", working, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(working, "vendor", "file"), []byte("two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := instance.Commit(ctx, working, wc.CommitOptions{Depth: svn.DepthInfinity, IncludeExternals: true, RevisionProperties: svn.Props{"svn:log": []byte("external change")}}); err != nil {
		t.Fatal(err)
	}
	var contents bytes.Buffer
	if err := instance.Cat(ctx, rootURL+"/library/file", &contents, client.CatOptions{IgnoreKeywords: true}); err != nil || contents.String() != "two\n" {
		t.Fatalf("committed external = %q, error = %v", contents.String(), err)
	}

	t.Run("external database stat failure", func(t *testing.T) {
		path := filepath.Join(working, "vendor", ".svn", "wc.db")
		if removeErr := os.Remove(path); removeErr != nil {
			t.Fatal(removeErr)
		}
		if linkErr := os.Symlink("wc.db", path); linkErr != nil {
			t.Skipf("cannot create symlink loop: %v", linkErr)
		}
		_, commitErr := instance.Commit(ctx, working, wc.CommitOptions{Depth: svn.DepthInfinity, IncludeExternals: true})
		var pathErr *os.PathError
		if !errors.As(commitErr, &pathErr) || pathErr.Path != path {
			t.Fatalf("expected stat error for %s, got %v", path, commitErr)
		}
	})
}

func TestExportBlocksSymlinkEscapeAndSpillsLargeKeywordFile(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = repository.Close() }()
	rootURL := repository.URL()
	instance := client.New(nil)

	largeBody := "$Rev$\n" + strings.Repeat("payload-line\n", (spillbuf.MaxInMemoryBytes/13)+64)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "safe"},
		{Kind: client.ActionPut, Path: "safe/large.txt", Content: []byte(largeBody)},
		{Kind: client.ActionSetProperty, Path: "safe/large.txt", PropertyName: "svn:keywords", PropertyValue: []byte("Rev")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("large")}})
	if err != nil {
		t.Fatal(err)
	}
	safeDest := filepath.Join(t.TempDir(), "safe-export")
	if _, expErr := instance.Export(ctx, rootURL+"/safe", safeDest, client.ExportOptions{}); expErr != nil {
		t.Fatal(expErr)
	}
	gotLarge, err := os.ReadFile(filepath.Join(safeDest, "large.txt")) //nolint:gosec // test temp directory path
	if err != nil || !strings.HasPrefix(string(gotLarge), "$Rev: 1 $\n") || len(gotLarge) <= spillbuf.MaxInMemoryBytes {
		t.Fatalf("exported spilled keyword file len=%d err=%v", len(gotLarge), err)
	}

	if runtime.GOOS == "windows" {
		return
	}
	outsideDir := t.TempDir()
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "escape"},
		{Kind: client.ActionMkdir, Path: "ext"},
		{Kind: client.ActionPut, Path: "ext/pwn.txt", Content: []byte("escaped\n")},
		{Kind: client.ActionPut, Path: "escape/out", Content: []byte("link " + outsideDir)},
		{Kind: client.ActionSetProperty, Path: "escape/out", PropertyName: "svn:special", PropertyValue: []byte("*")},
		{Kind: client.ActionSetProperty, Path: "escape", PropertyName: "svn:externals", PropertyValue: []byte("^/ext/pwn.txt out/pwn.txt\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("escape")}, BaseRevision: 1})
	if err != nil {
		t.Fatal(err)
	}
	escapeDest := filepath.Join(t.TempDir(), "escape-export")
	if _, expErr := instance.Export(ctx, rootURL+"/escape", escapeDest, client.ExportOptions{Force: true}); expErr == nil {
		t.Fatal("expected Export through symlink escaping destination root to fail")
	}
	if _, statErr := os.Stat(filepath.Join(outsideDir, "pwn.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("symlink escape wrote outside export root: %v", statErr)
	}
}

func TestUpdateCancelPreservesDroppedExternalRegistration(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionMkdir, Path: "keep1"},
		{Kind: client.ActionPut, Path: "keep1/file", Content: []byte("keep1\n")},
		{Kind: client.ActionMkdir, Path: "keep2"},
		{Kind: client.ActionPut, Path: "keep2/file", Content: []byte("keep2\n")},
		{Kind: client.ActionMkdir, Path: "drop"},
		{Kind: client.ActionPut, Path: "drop/file", Content: []byte("drop\n")},
		{Kind: client.ActionSetProperty, Path: "trunk", PropertyName: "svn:externals", PropertyValue: []byte("^/keep1 kept1\n^/keep2 kept2\n^/drop dropped\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("r1")}})
	if err != nil {
		t.Fatal(err)
	}

	// Drop ^/drop in r2 while keeping ^/keep1 and ^/keep2, and copy trunk to
	// branch without ^/drop for the Switch cancellation regression.
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionSetProperty, Path: "trunk", PropertyName: "svn:externals", PropertyValue: []byte("^/keep1 kept1\n^/keep2 kept2\n")},
		{Kind: client.ActionCopy, Path: "branch", Source: rootURL + "/trunk", Revision: 1},
		{Kind: client.ActionSetProperty, Path: "branch", PropertyName: "svn:externals", PropertyValue: []byte("^/keep1 kept1\n^/keep2 kept2\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("r2")}, BaseRevision: 1})
	if err != nil {
		t.Fatal(err)
	}

	// Cancel during processExternals or immediately at ActionUpdateCompleted
	// (before refreshInherited) across Update, Switch, and resumed Checkout so
	// reconciliation does not reach the removal loop for "dropped".
	for _, tc := range []struct {
		name     string
		cancelOn notify.Action
		op       func(context.Context, string, wc.UpdateOptions) error
	}{
		{
			name:     "update_external_begin",
			cancelOn: notify.ActionExternalBegin,
			op: func(c context.Context, w string, opts wc.UpdateOptions) error {
				_, opErr := instance.Update(c, w, 2, opts)
				return opErr
			},
		},
		{
			name:     "update_completed",
			cancelOn: notify.ActionUpdateCompleted,
			op: func(c context.Context, w string, opts wc.UpdateOptions) error {
				_, opErr := instance.Update(c, w, 2, opts)
				return opErr
			},
		},
		{
			name:     "switch_completed",
			cancelOn: notify.ActionUpdateCompleted,
			op: func(c context.Context, w string, opts wc.UpdateOptions) error {
				_, opErr := instance.Switch(c, w, rootURL+"/branch", 2, opts)
				return opErr
			},
		},
		{
			name:     "resumed_checkout_completed",
			cancelOn: notify.ActionUpdateCompleted,
			op: func(c context.Context, w string, opts wc.UpdateOptions) error {
				_, opErr := instance.Checkout(c, rootURL+"/trunk", w, 2, opts)
				return opErr
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			subCtx := t.Context()
			working := filepath.Join(t.TempDir(), "working")
			if _, coErr := instance.Checkout(subCtx, rootURL+"/trunk", working, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); coErr != nil {
				t.Fatal(coErr)
			}

			cancelCtx, cancel := context.WithCancel(subCtx)
			defer cancel()
			upErr := tc.op(cancelCtx, working, wc.UpdateOptions{
				Depth: svn.DepthUnknown,
				Notify: func(event notify.Notify) {
					if event.Action == tc.cancelOn {
						cancel()
					}
				},
			})
			if !errors.Is(upErr, context.Canceled) {
				t.Fatalf("cancelled %s = %v, want context.Canceled", tc.name, upErr)
			}
			// The dropped external must still exist on disk and remain registered so
			// a subsequent update removes it instead of leaving an untracked directory.
			if _, statErr := os.Stat(filepath.Join(working, "dropped")); statErr != nil {
				t.Fatalf("dropped external unexpectedly missing after cancelled %s: %v", tc.name, statErr)
			}

			if _, retryErr := instance.Update(subCtx, working, 2, wc.UpdateOptions{Depth: svn.DepthUnknown}); retryErr != nil {
				t.Fatalf("retry Update = %v, want nil", retryErr)
			}
			if _, statErr := os.Stat(filepath.Join(working, "dropped")); !os.IsNotExist(statErr) {
				t.Fatalf("dropped external was not removed on retry update: %v", statErr)
			}
			if _, stErr := instance.Status(subCtx, working, svn.Revision{}, wc.StatusOptions{}, func(st *wc.Status) error {
				if st.Path == filepath.Join(working, "dropped") {
					t.Fatalf("unexpected leftover status for dropped external: %+v", st)
				}
				return nil
			}); stErr != nil {
				t.Fatal(stErr)
			}
		})
	}
}

func TestUpdateClearsStaleExternalUnderReplacementFile(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionPut, Path: "trunk/r", Content: []byte("replacement file\n")},
		{Kind: client.ActionMkdir, Path: "lib"},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("r1")}})
	if err != nil {
		t.Fatal(err)
	}

	working := filepath.Join(t.TempDir(), "working")
	if _, err = instance.Checkout(ctx, rootURL+"/trunk", working, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}

	// Seed both single- and multi-component stale EXTERNALS rows beneath the regular file "r".
	db, err := wc.Open(ctx, working, wc.Options{Writable: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, ext := range []wc.External{
		{LocalPath: "r/ext", ParentPath: "r", RepositoryID: 1, Presence: wc.PresenceNormal, Kind: svn.NodeDir, DefinitionPath: "r", DefinitionReposPath: "lib"},
		{LocalPath: "r/vendor/ext", ParentPath: "r/vendor", RepositoryID: 1, Presence: wc.PresenceNormal, Kind: svn.NodeDir, DefinitionPath: "r", DefinitionReposPath: "lib"},
	} {
		if err = db.RegisterExternal(ctx, ext); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}

	// Update must clear both stale registrations without ENOTDIR and keep file "r".
	if _, err = instance.Update(ctx, working, 1, wc.UpdateOptions{Depth: svn.DepthUnknown}); err != nil {
		t.Fatalf("Update with stale externals under file = %v, want nil", err)
	}
	content, err := os.ReadFile(filepath.Join(working, "r")) //nolint:gosec // test temp directory path
	if err != nil || string(content) != "replacement file\n" {
		t.Fatalf("replacement file r = (%q, %v), want preserved", content, err)
	}
	db, err = wc.Open(ctx, working, wc.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	externals, err := db.Externals(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(externals) != 0 {
		t.Fatalf("stale externals still registered: %+v", externals)
	}
}

func TestCheckoutLockedWCDoesNotRestoreExternalsWithoutLock(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionMkdir, Path: "lib"},
		{Kind: client.ActionPut, Path: "lib/file", Content: []byte("lib\n")},
		{Kind: client.ActionSetProperty, Path: "trunk", PropertyName: "svn:externals", PropertyValue: []byte("^/lib ext\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("r1")}})
	if err != nil {
		t.Fatal(err)
	}

	working := filepath.Join(t.TempDir(), "working")
	if _, err = instance.Checkout(ctx, rootURL+"/trunk", working, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}

	// Hold the WC lock and simulate another holder that dropped ext's registration
	// while our Checkout snapshotted it before failing with ErrWCLocked.
	sqlDB, err := sql.Open("sqlite", filepath.Join(working, ".svn", "wc.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = sqlDB.ExecContext(ctx, "INSERT INTO WC_LOCK VALUES(1,'',-1)"); err != nil {
		_ = sqlDB.Close()
		t.Fatal(err)
	}
	if closeErr := sqlDB.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}

	if _, coErr := instance.Checkout(ctx, rootURL+"/trunk", working, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); !errors.Is(coErr, svn.ErrWCLocked) {
		t.Fatalf("Checkout(locked WC) = %v, want ErrWCLocked", coErr)
	}

	// Verify restoreCheckedOutExternals refuses to write while locked.
	sqlDB, err = sql.Open("sqlite", filepath.Join(working, ".svn", "wc.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = sqlDB.ExecContext(ctx, "DELETE FROM EXTERNALS WHERE local_relpath='ext'"); err != nil {
		_ = sqlDB.Close()
		t.Fatal(err)
	}
	if closeErr := sqlDB.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if _, coErr := instance.Checkout(ctx, rootURL+"/trunk", working, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); !errors.Is(coErr, svn.ErrWCLocked) {
		t.Fatalf("second Checkout(locked WC) = %v, want ErrWCLocked", coErr)
	}
	db, err := wc.Open(ctx, working, wc.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	externals, err := db.Externals(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(externals) != 0 {
		t.Fatalf("locked WC had externals modified without lock: %+v", externals)
	}
}

func TestExcludeEditedFileExternalAndLockedDirExternalDoesNotCorruptRetry(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionMkdir, Path: "trunk/e"},
		{Kind: client.ActionMkdir, Path: "lib"},
		{Kind: client.ActionPut, Path: "lib/file", Content: []byte("original\n")},
		{Kind: client.ActionSetProperty, Path: "trunk/e", PropertyName: "svn:externals", PropertyValue: []byte("^/lib/file edited.txt\n^/lib locked\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("r1")}})
	if err != nil {
		t.Fatal(err)
	}

	working := filepath.Join(t.TempDir(), "working")
	if _, err = instance.Checkout(ctx, rootURL+"/trunk", working, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}

	// Modify the file external and lock the sibling directory external.
	editedPath := filepath.Join(working, "e", "edited.txt")
	if err = os.WriteFile(editedPath, []byte("local edit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sqlDB, err := sql.Open("sqlite", filepath.Join(working, "e", "locked", ".svn", "wc.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = sqlDB.ExecContext(ctx, "INSERT INTO WC_LOCK VALUES(1,'',-1)"); err != nil {
		_ = sqlDB.Close()
		t.Fatal(err)
	}
	if closeErr := sqlDB.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}

	// Exclude trunk/e: edited.txt is detached cleanly while locked fails with ErrWCLocked.
	exclude := svn.DepthExclude
	if _, upErr := instance.Update(ctx, filepath.Join(working, "e"), 1, wc.UpdateOptions{Depth: svn.DepthUnknown, SetDepth: &exclude}); !errors.Is(upErr, svn.ErrCLErrorProcessingExternals) {
		t.Fatalf("exclude with locked dir external = %v, want ErrCLErrorProcessingExternals", upErr)
	}

	// Verify edited.txt was NOT re-registered by snapshot restoration.
	db, err := wc.Open(ctx, working, wc.Options{})
	if err != nil {
		t.Fatal(err)
	}
	externals, err := db.Externals(ctx)
	_ = db.Close()
	if err != nil {
		t.Fatal(err)
	}
	if len(externals) != 1 || externals[0].LocalPath != "e/locked" {
		t.Fatalf("externals after partial exclude = %+v, want only e/locked", externals)
	}

	// Unlock e/locked and retry Update on root: must succeed without ErrWCPathNotFound,
	// remove e/locked, and preserve the locally edited file e/edited.txt.
	if err = instance.Cleanup(ctx, filepath.Join(working, "e", "locked")); err != nil {
		t.Fatal(err)
	}
	if _, err = instance.Update(ctx, working, 1, wc.UpdateOptions{Depth: svn.DepthUnknown}); err != nil {
		t.Fatalf("retry Update after exclude = %v, want nil", err)
	}
	if _, statErr := os.Stat(filepath.Join(working, "e", "locked")); !os.IsNotExist(statErr) {
		t.Fatalf("e/locked still exists after retry Update: %v", statErr)
	}
	got, err := os.ReadFile(editedPath) //nolint:gosec // test temp directory path
	if err != nil || string(got) != "local edit\n" {
		t.Fatalf("e/edited.txt = (%q, %v), want preserved local edit", got, err)
	}
}

func TestSubtreeUpdateCancelDoesNotRestoreSiblingExternals(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionMkdir, Path: "trunk/sub1"},
		{Kind: client.ActionMkdir, Path: "trunk/sub2"},
		{Kind: client.ActionMkdir, Path: "lib"},
		{Kind: client.ActionPut, Path: "lib/file", Content: []byte("lib\n")},
		{Kind: client.ActionSetProperty, Path: "trunk/sub1", PropertyName: "svn:externals", PropertyValue: []byte("^/lib drop1\n")},
		{Kind: client.ActionSetProperty, Path: "trunk/sub2", PropertyName: "svn:externals", PropertyValue: []byte("^/lib/file sib.txt\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("r1")}})
	if err != nil {
		t.Fatal(err)
	}

	working := filepath.Join(t.TempDir(), "working")
	if _, err = instance.Checkout(ctx, rootURL+"/trunk", working, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	// Drop sub1/drop1 in r2.
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionSetProperty, Path: "trunk/sub1", PropertyName: "svn:externals", PropertyValue: nil},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("r2")}, BaseRevision: 1})
	if err != nil {
		t.Fatal(err)
	}

	// Simulate a sibling operation detaching sub2/sib.txt while sub1's Update
	// is cancelled at ActionUpdateCompleted: recovery must restore sub1/drop1
	// without re-inserting sibling sub2/sib.txt outside sub1's locked scope.
	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	_, err = instance.Update(cancelCtx, filepath.Join(working, "sub1"), 2, wc.UpdateOptions{
		Depth: svn.DepthUnknown,
		Notify: func(event notify.Notify) {
			if event.Action == notify.ActionUpdateCompleted {
				sqlDB, openErr := sql.Open("sqlite", filepath.Join(working, ".svn", "wc.db"))
				if openErr == nil {
					_, _ = sqlDB.ExecContext(ctx, "DELETE FROM EXTERNALS WHERE local_relpath='sub2/sib.txt'")
					_ = sqlDB.Close()
				}
				cancel()
			}
		},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled subtree Update = %v, want context.Canceled", err)
	}

	db, err := wc.Open(ctx, working, wc.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	externals, err := db.Externals(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(externals) != 1 || externals[0].LocalPath != "sub1/drop1" {
		t.Fatalf("externals after subtree cancel = %+v, want only sub1/drop1", externals)
	}
}

func TestDroppedObstructedFileExternalRetriesWhileModifiedDirExternalStaysDetached(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionMkdir, Path: "trunk/d"},
		{Kind: client.ActionMkdir, Path: "trunk/f"},
		{Kind: client.ActionMkdir, Path: "lib"},
		{Kind: client.ActionPut, Path: "lib/file.txt", Content: []byte("orig\n")},
		{Kind: client.ActionSetProperty, Path: "trunk/d", PropertyName: "svn:externals", PropertyValue: []byte("^/lib ext\n")},
		{Kind: client.ActionSetProperty, Path: "trunk/f", PropertyName: "svn:externals", PropertyValue: []byte("^/lib/file.txt fext.txt\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("r1")}})
	if err != nil {
		t.Fatal(err)
	}

	working := filepath.Join(t.TempDir(), "working")
	if _, err = instance.Checkout(ctx, rootURL+"/trunk", working, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}

	// Drop both externals in r2.
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionSetProperty, Path: "trunk/d", PropertyName: "svn:externals", PropertyValue: nil},
		{Kind: client.ActionSetProperty, Path: "trunk/f", PropertyName: "svn:externals", PropertyValue: nil},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("r2")}, BaseRevision: 1})
	if err != nil {
		t.Fatal(err)
	}

	// Modify versioned file in directory external (ErrClientModified) and
	// replace file external with an empty directory (ErrWCObstructedUpdate).
	dirExtFile := filepath.Join(working, "d", "ext", "file.txt")
	if err = os.WriteFile(dirExtFile, []byte("orig\ndirty\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fileExtPath := filepath.Join(working, "f", "fext.txt")
	if err = os.Remove(fileExtPath); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(fileExtPath, 0o750); err != nil {
		t.Fatal(err)
	}

	if _, err = instance.Update(ctx, working, 2, wc.UpdateOptions{Depth: svn.DepthUnknown}); err != nil {
		t.Fatalf("Update(r2) = %v, want nil", err)
	}

	// Obstructed file external stays registered for retry; modified directory
	// external is detached from EXTERNALS (matching Apache svn 1.15.0).
	db, err := wc.Open(ctx, working, wc.Options{})
	if err != nil {
		t.Fatal(err)
	}
	externals, err := db.Externals(ctx)
	_ = db.Close()
	if err != nil {
		t.Fatal(err)
	}
	if len(externals) != 1 || externals[0].LocalPath != "f/fext.txt" {
		t.Fatalf("externals after r2 = %+v, want only f/fext.txt", externals)
	}

	// Remove the obstructing empty directory and revert the modified directory
	// external; a subsequent Update must clean up f/fext.txt metadata while
	// leaving d/ext untouched on disk (Apache svn 1.15.0 parity).
	if err = os.Remove(fileExtPath); err != nil {
		t.Fatal(err)
	}
	if err = instance.Revert(ctx, filepath.Join(working, "d", "ext"), wc.RevertOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	if _, err = instance.Update(ctx, working, 2, wc.UpdateOptions{Depth: svn.DepthUnknown}); err != nil {
		t.Fatalf("retry Update(r2) = %v, want nil", err)
	}

	db, err = wc.Open(ctx, working, wc.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if externals, err = db.Externals(ctx); err != nil || len(externals) != 0 {
		t.Fatalf("externals after retry = (%+v, %v), want empty", externals, err)
	}
	if _, infoErr := db.Info(ctx, fileExtPath); !errors.Is(infoErr, svn.ErrWCPathNotFound) {
		t.Fatalf("Info(f/fext.txt) after retry = %v, want ErrWCPathNotFound", infoErr)
	}
	if _, statErr := os.Stat(filepath.Join(working, "d", "ext")); statErr != nil {
		t.Fatalf("detached directory external d/ext was unexpectedly removed: %v", statErr)
	}
}

func TestDroppedObstructedDirExternalDoesNotReregister(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionMkdir, Path: "trunk/f"},
		{Kind: client.ActionMkdir, Path: "trunk/d"},
		{Kind: client.ActionMkdir, Path: "lib"},
		{Kind: client.ActionSetProperty, Path: "trunk/f", PropertyName: "svn:externals", PropertyValue: []byte("^/lib ext\n")},
		{Kind: client.ActionSetProperty, Path: "trunk/d", PropertyName: "svn:externals", PropertyValue: []byte("^/lib ext\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("r1")}})
	if err != nil {
		t.Fatal(err)
	}

	working := filepath.Join(t.TempDir(), "working")
	if _, err = instance.Checkout(ctx, rootURL+"/trunk", working, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}

	// Drop both directory externals in r2.
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionSetProperty, Path: "trunk/f", PropertyName: "svn:externals", PropertyValue: nil},
		{Kind: client.ActionSetProperty, Path: "trunk/d", PropertyName: "svn:externals", PropertyValue: nil},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("r2")}, BaseRevision: 1})
	if err != nil {
		t.Fatal(err)
	}

	// Replace f/ext with a plain regular file and d/ext with a plain directory
	// without .svn (both trigger ErrWCObstructedUpdate from openDirectoryExternal).
	fileReplacement := filepath.Join(working, "f", "ext")
	if err = os.RemoveAll(fileReplacement); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(fileReplacement, []byte("plain file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dirReplacement := filepath.Join(working, "d", "ext")
	if err = os.RemoveAll(dirReplacement); err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(dirReplacement, 0o750); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dirReplacement, "keep.txt"), []byte("plain dir\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err = instance.Update(ctx, working, 2, wc.UpdateOptions{Depth: svn.DepthUnknown}); err != nil {
		t.Fatalf("first Update(r2) = %v, want nil", err)
	}

	// Neither obstructed directory external should be re-registered in EXTERNALS,
	// and both unversioned replacements must stay intact.
	db, err := wc.Open(ctx, working, wc.Options{})
	if err != nil {
		t.Fatal(err)
	}
	externals, err := db.Externals(ctx)
	_ = db.Close()
	if err != nil {
		t.Fatal(err)
	}
	if len(externals) != 0 {
		t.Fatalf("obstructed directory externals were re-registered: %+v", externals)
	}
	if got, readErr := os.ReadFile(fileReplacement); readErr != nil || string(got) != "plain file\n" { //nolint:gosec // test temp directory path
		t.Fatalf("f/ext = (%q, %v), want preserved regular file", got, readErr)
	}
	if got, readErr := os.ReadFile(filepath.Join(dirReplacement, "keep.txt")); readErr != nil || string(got) != "plain dir\n" { //nolint:gosec // test temp directory path
		t.Fatalf("d/ext/keep.txt = (%q, %v), want preserved directory contents", got, readErr)
	}

	// A second Update must not emit repeated ActionExternalRemoved notifications.
	var removedEvents []string
	if _, err = instance.Update(ctx, working, 2, wc.UpdateOptions{
		Depth: svn.DepthUnknown,
		Notify: func(event notify.Notify) {
			if event.Action == notify.ActionExternalRemoved {
				removedEvents = append(removedEvents, event.Path)
			}
		},
	}); err != nil {
		t.Fatalf("second Update(r2) = %v, want nil", err)
	}
	if len(removedEvents) != 0 {
		t.Fatalf("second Update emitted repeated removal notifications: %v", removedEvents)
	}
}

func TestIncomingFileCancelDoesNotResurrectRetiredFileExternal(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionMkdir, Path: "library"},
		{Kind: client.ActionPut, Path: "library/file", Content: []byte("external\n")},
		{Kind: client.ActionSetProperty, Path: "trunk", PropertyName: "svn:externals", PropertyValue: []byte("-r1 ^/library/file@1 external-file\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("r1")}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionSetProperty, Path: "trunk", PropertyName: "svn:externals", PropertyValue: nil},
	}, client.MuccOptions{BaseRevision: 1, RevisionProperties: svn.Props{"svn:log": []byte("r2")}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionPut, Path: "trunk/external-file", Content: []byte("normal\n")},
	}, client.MuccOptions{BaseRevision: 2, RevisionProperties: svn.Props{"svn:log": []byte("r3")}})
	if err != nil {
		t.Fatal(err)
	}

	working := filepath.Join(t.TempDir(), "working")
	if _, err = instance.Checkout(ctx, rootURL+"/trunk", working, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}

	// Cancel at ActionUpdateCompleted after retireFileExternal cleared file_external:
	// recovery must NOT resurrect the already-retired file external registration.
	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	_, err = instance.Update(cancelCtx, working, 3, wc.UpdateOptions{
		Depth: svn.DepthInfinity,
		Notify: func(event notify.Notify) {
			if event.Action == notify.ActionUpdateCompleted {
				cancel()
			}
		},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Update(r3) = %v, want context.Canceled", err)
	}
	db, err := wc.Open(ctx, working, wc.Options{})
	if err != nil {
		t.Fatal(err)
	}
	externals, err := db.Externals(ctx)
	_ = db.Close()
	if err != nil {
		t.Fatal(err)
	}
	if len(externals) != 0 {
		t.Fatalf("retired file external was resurrected: %+v", externals)
	}

	// Retry Update installs the ordinary file cleanly, and a follow-up Update
	// emits zero removal notifications.
	if _, err = instance.Update(ctx, working, 3, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatalf("retry Update(r3) = %v, want nil", err)
	}
	filePath := filepath.Join(working, "external-file")
	if got, readErr := os.ReadFile(filePath); readErr != nil || string(got) != "normal\n" { //nolint:gosec // test temp directory path
		t.Fatalf("ordinary file = (%q, %v), want normal", got, readErr)
	}
	var removedEvents []string
	if _, err = instance.Update(ctx, working, 3, wc.UpdateOptions{
		Depth: svn.DepthInfinity,
		Notify: func(event notify.Notify) {
			if event.Action == notify.ActionExternalRemoved {
				removedEvents = append(removedEvents, event.Path)
			}
		},
	}); err != nil {
		t.Fatalf("follow-up Update(r3) = %v, want nil", err)
	}
	if len(removedEvents) != 0 {
		t.Fatalf("follow-up Update emitted repeated removal notifications: %v", removedEvents)
	}
}

func TestResumedCheckoutDepthExcludeDoesNotRestoreDetachedFileExternal(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionMkdir, Path: "trunk/e"},
		{Kind: client.ActionMkdir, Path: "lib"},
		{Kind: client.ActionPut, Path: "lib/file", Content: []byte("orig\n")},
		{Kind: client.ActionSetProperty, Path: "trunk/e", PropertyName: "svn:externals", PropertyValue: []byte("^/lib/file edited.txt\n^/lib locked\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("r1")}})
	if err != nil {
		t.Fatal(err)
	}

	working := filepath.Join(t.TempDir(), "working")
	if _, err = instance.Checkout(ctx, rootURL+"/trunk", working, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	editedPath := filepath.Join(working, "e", "edited.txt")
	if err = os.WriteFile(editedPath, []byte("local edit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sqlDB, err := sql.Open("sqlite", filepath.Join(working, "e", "locked", ".svn", "wc.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = sqlDB.ExecContext(ctx, "INSERT INTO WC_LOCK VALUES(1,'',-1)"); err != nil {
		_ = sqlDB.Close()
		t.Fatal(err)
	}
	if closeErr := sqlDB.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}

	// Resumed Checkout with Depth: svn.DepthExclude (and SetDepth == nil) must
	// recognize exclusion, return the completed target revision alongside
	// ErrCLErrorProcessingExternals, and not restore detached edited.txt.
	rev, coErr := instance.Checkout(ctx, rootURL+"/trunk/e", filepath.Join(working, "e"), 1, wc.UpdateOptions{Depth: svn.DepthExclude})
	if !errors.Is(coErr, svn.ErrCLErrorProcessingExternals) || rev != 1 {
		t.Fatalf("resumed Checkout(DepthExclude) = (rev=%d, err=%v), want (1, ErrCLErrorProcessingExternals)", rev, coErr)
	}
	db, err := wc.Open(ctx, working, wc.Options{})
	if err != nil {
		t.Fatal(err)
	}
	externals, err := db.Externals(ctx)
	_ = db.Close()
	if err != nil {
		t.Fatal(err)
	}
	if len(externals) != 1 || externals[0].LocalPath != "e/locked" {
		t.Fatalf("externals after resumed Checkout(DepthExclude) = %+v, want only e/locked", externals)
	}
}

func TestResumedCheckoutHoldsSingleLockAcrossUpdateAndReconcile(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionMkdir, Path: "lib"},
		{Kind: client.ActionSetProperty, Path: "trunk", PropertyName: "svn:externals", PropertyValue: []byte("^/lib drop\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("r1")}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionSetProperty, Path: "trunk", PropertyName: "svn:externals", PropertyValue: nil},
	}, client.MuccOptions{BaseRevision: 1, RevisionProperties: svn.Props{"svn:log": []byte("r2")}})
	if err != nil {
		t.Fatal(err)
	}

	working := filepath.Join(t.TempDir(), "working")
	if _, err = instance.Checkout(ctx, rootURL+"/trunk", working, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}

	// Verify WC_LOCK remains continuously held across ActionUpdateCompleted and
	// ActionExternalRemoved (same single lock lifetime, no unlock/relock gap).
	// Tag the active WC_LOCK row at ActionUpdateCompleted and verify the tag
	// survives into ActionExternalRemoved (an unlock+relock would recreate it
	// with locked_levels=-1).
	const lockTag = 42
	sawUpdateCompleted, sawExternalRemoved := false, false
	dbPath := filepath.Join(working, ".svn", "wc.db")
	if _, err = instance.Checkout(ctx, rootURL+"/trunk", working, 2, wc.UpdateOptions{
		Depth: svn.DepthInfinity,
		Notify: func(event notify.Notify) {
			if event.Action != notify.ActionUpdateCompleted && event.Action != notify.ActionExternalRemoved {
				return
			}
			sqlDB, openErr := sql.Open("sqlite", dbPath)
			if openErr != nil {
				t.Errorf("open wc.db during %v: %v", event.Action, openErr)
				return
			}
			defer func() { _ = sqlDB.Close() }()
			if event.Action == notify.ActionUpdateCompleted {
				sawUpdateCompleted = true
				res, execErr := sqlDB.ExecContext(ctx, "UPDATE WC_LOCK SET locked_levels=? WHERE wc_id=1", lockTag)
				if execErr != nil {
					t.Errorf("tag WC_LOCK during ActionUpdateCompleted: %v", execErr)
					return
				}
				if rows, _ := res.RowsAffected(); rows != 1 {
					t.Errorf("tagged %d WC_LOCK rows during ActionUpdateCompleted, want 1", rows)
				}
				return
			}
			sawExternalRemoved = true
			var levels int
			if scanErr := sqlDB.QueryRowContext(ctx, "SELECT locked_levels FROM WC_LOCK WHERE wc_id=1 LIMIT 1").Scan(&levels); scanErr != nil {
				t.Errorf("read WC_LOCK during ActionExternalRemoved: %v", scanErr)
				return
			}
			if levels != lockTag {
				t.Errorf("WC_LOCK locked_levels = %d during ActionExternalRemoved, want %d (lock was released and reacquired)", levels, lockTag)
			}
		},
	}); err != nil {
		t.Fatalf("resumed Checkout(r2) = %v, want nil", err)
	}
	if !sawUpdateCompleted || !sawExternalRemoved {
		t.Fatalf("expected both checkpoints (updateCompleted=%t, externalRemoved=%t)", sawUpdateCompleted, sawExternalRemoved)
	}
}

func TestResumedCheckoutDoesNotLeakAddsAsModificationToExternals(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionMkdir, Path: "lib"},
		{Kind: client.ActionSetProperty, Path: "trunk", PropertyName: "svn:externals", PropertyValue: []byte("^/lib ext\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("r1")}})
	if err != nil {
		t.Fatal(err)
	}
	working := filepath.Join(t.TempDir(), "working")
	if _, err = instance.Checkout(ctx, rootURL+"/trunk", working, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "lib/sub"},
	}, client.MuccOptions{BaseRevision: 1, RevisionProperties: svn.Props{"svn:log": []byte("r2")}})
	if err != nil {
		t.Fatal(err)
	}

	// Schedule a local directory addition inside the existing external that
	// collides with incoming lib/sub in r2.
	localSub := filepath.Join(working, "ext", "sub")
	if err = os.Mkdir(localSub, 0o750); err != nil {
		t.Fatal(err)
	}
	if err = instance.Add(ctx, localSub, wc.AddOptions{Depth: svn.DepthEmpty}); err != nil {
		t.Fatal(err)
	}

	// Resumed Checkout must NOT leak PrepareCheckout's AddsAsModification=true
	// into ext's update, so lib/sub records a tree conflict instead of adopting
	// the local add.
	if _, err = instance.Checkout(ctx, rootURL+"/trunk", working, 2, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatalf("resumed Checkout(r2) = %v, want nil", err)
	}
	extDB, err := wc.Open(ctx, filepath.Join(working, "ext"), wc.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = extDB.Close() }()
	info, err := extDB.Info(ctx, localSub)
	if err != nil {
		t.Fatal(err)
	}
	if info.Conflict == nil || !info.Conflict.Tree {
		t.Fatalf("ext/sub conflict = %+v, want tree conflict (AddsAsModification must not leak into externals)", info.Conflict)
	}
}

func TestResumedCheckoutDepthExcludeReturnsValidRevision(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionMkdir, Path: "trunk/e"},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("r1")}})
	if err != nil {
		t.Fatal(err)
	}

	working := filepath.Join(t.TempDir(), "working")
	if _, err = instance.Checkout(ctx, rootURL+"/trunk", working, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}

	rev, err := instance.Checkout(ctx, rootURL+"/trunk/e", filepath.Join(working, "e"), 1, wc.UpdateOptions{Depth: svn.DepthExclude})
	if err != nil {
		t.Fatalf("resumed Checkout(DepthExclude) = %v, want nil", err)
	}
	if rev != 1 {
		t.Fatalf("resumed Checkout(DepthExclude) rev = %d, want 1", rev)
	}
}

func TestUpdateCancelPreservesUnchangedFileExternalKindForLaterDrop(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionMkdir, Path: "lib"},
		{Kind: client.ActionPut, Path: "lib/f.txt", Content: []byte("content\n")},
		{Kind: client.ActionSetProperty, Path: "trunk", PropertyName: "svn:externals", PropertyValue: []byte("^/lib/f.txt kept.txt\n^/lib drop\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("r1")}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionSetProperty, Path: "trunk", PropertyName: "svn:externals", PropertyValue: []byte("^/lib/f.txt kept.txt\n")},
	}, client.MuccOptions{BaseRevision: 1, RevisionProperties: svn.Props{"svn:log": []byte("r2")}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionSetProperty, Path: "trunk", PropertyName: "svn:externals", PropertyValue: nil},
	}, client.MuccOptions{BaseRevision: 2, RevisionProperties: svn.Props{"svn:log": []byte("r3")}})
	if err != nil {
		t.Fatal(err)
	}

	working := filepath.Join(t.TempDir(), "working")
	if _, err = instance.Checkout(ctx, rootURL+"/trunk", working, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}

	// Cancel r2 at ActionUpdateCompleted before processExternals runs: kept.txt
	// must retain Kind=NodeFile in EXTERNALS rather than being reset to NodeDir.
	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	_, err = instance.Update(cancelCtx, working, 2, wc.UpdateOptions{
		Depth: svn.DepthUnknown,
		Notify: func(event notify.Notify) {
			if event.Action == notify.ActionUpdateCompleted {
				cancel()
			}
		},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Update(r2) = %v, want context.Canceled", err)
	}

	// Updating to r3 drops kept.txt: it must be removed cleanly as a file external
	// (no orphaned file_external=1 node left behind).
	if _, err = instance.Update(ctx, working, 3, wc.UpdateOptions{Depth: svn.DepthUnknown}); err != nil {
		t.Fatalf("Update(r3) = %v, want nil", err)
	}
	keptPath := filepath.Join(working, "kept.txt")
	if _, statErr := os.Stat(keptPath); !os.IsNotExist(statErr) {
		t.Fatalf("kept.txt still exists after r3 drop: %v", statErr)
	}
	db, err := wc.Open(ctx, working, wc.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, infoErr := db.Info(ctx, keptPath); !errors.Is(infoErr, svn.ErrWCPathNotFound) {
		t.Fatalf("Info(kept.txt) after r3 = %v, want ErrWCPathNotFound", infoErr)
	}
}

func TestParentCleanupErrorDoesNotResurrectDetachedDirExternal(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionMkdir, Path: "lib"},
		{Kind: client.ActionSetProperty, Path: "trunk", PropertyName: "svn:externals", PropertyValue: []byte("^/lib ext\n^/lib ext/in\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("r1")}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionSetProperty, Path: "trunk", PropertyName: "svn:externals", PropertyValue: []byte("^/lib ext\n")},
	}, client.MuccOptions{BaseRevision: 1, RevisionProperties: svn.Props{"svn:log": []byte("r2")}})
	if err != nil {
		t.Fatal(err)
	}

	working := filepath.Join(t.TempDir(), "working")
	if _, err = instance.Checkout(ctx, rootURL+"/trunk", working, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	// After processExternals finishes updating registered enclosing external
	// "ext" (at ActionExternalEnd), corrupt ext/.svn/wc.db: enclosing WC
	// validation must fail BEFORE detaching ext/in (preserving ext/in on disk
	// and restoring ext/in's registration for retry).
	corrupted := false
	_, err = instance.Update(ctx, working, 2, wc.UpdateOptions{
		Depth: svn.DepthUnknown,
		Notify: func(event notify.Notify) {
			if corrupted || event.Action != notify.ActionExternalEnd {
				return
			}
			corrupted = true
			if writeErr := os.WriteFile(filepath.Join(working, "ext", ".svn", "wc.db"), []byte("not-sqlite"), 0o600); writeErr != nil {
				t.Errorf("corrupt enclosing wc.db: %v", writeErr)
			}
		},
	})
	if err == nil || errors.Is(err, wc.ErrExternalParentCleanup) {
		t.Fatalf("Update(r2 with corrupt enclosing .svn) = %v, want pre-detachment validation error", err)
	}
	if _, statErr := os.Stat(filepath.Join(working, "ext", "in", ".svn", "wc.db")); statErr != nil {
		t.Fatalf("ext/in was detached despite corrupt enclosing wc.db: %v", statErr)
	}
	db, err := wc.Open(ctx, working, wc.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	externals, extErr := db.Externals(ctx)
	if extErr != nil || len(externals) != 2 {
		t.Fatalf("EXTERNALS after pre-detachment validation error = (%+v, %v), want both ext and ext/in preserved", externals, extErr)
	}
}

func TestDetachedDirExternalRootRemovalFailureDoesNotResurrect(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("POSIX directory permission enforcement required")
	}
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionMkdir, Path: "trunk/a"},
		{Kind: client.ActionMkdir, Path: "trunk/b"},
		{Kind: client.ActionMkdir, Path: "lib"},
		{Kind: client.ActionSetProperty, Path: "trunk/a", PropertyName: "svn:externals", PropertyValue: []byte("^/lib ext1\n")},
		{Kind: client.ActionSetProperty, Path: "trunk/b", PropertyName: "svn:externals", PropertyValue: []byte("^/lib ext2\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("r1")}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionSetProperty, Path: "trunk/a", PropertyName: "svn:externals", PropertyValue: nil},
		{Kind: client.ActionSetProperty, Path: "trunk/b", PropertyName: "svn:externals", PropertyValue: nil},
	}, client.MuccOptions{BaseRevision: 1, RevisionProperties: svn.Props{"svn:log": []byte("r2")}})
	if err != nil {
		t.Fatal(err)
	}

	working := filepath.Join(t.TempDir(), "working")
	if _, err = instance.Checkout(ctx, rootURL+"/trunk", working, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}

	// Make parent "a" read-only so RemoveDirectoryExternal deletes a/ext1/.svn
	// (detaching a/ext1) and then fails removing a/ext1 itself.
	parentA := filepath.Join(working, "a")
	if err = os.Chmod(parentA, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parentA, 0o750) })

	_, err = instance.Update(ctx, working, 2, wc.UpdateOptions{Depth: svn.DepthUnknown})
	if !errors.Is(err, wc.ErrExternalDetached) || !errors.Is(err, os.ErrPermission) {
		t.Fatalf("Update(r2 with read-only parent a) = %v, want ErrExternalDetached + ErrPermission", err)
	}

	// a/ext1 was already detached and must NOT be re-registered in EXTERNALS,
	// while the unattempted pending removal b/ext2 IS preserved for retry.
	db, err := wc.Open(ctx, working, wc.Options{})
	if err != nil {
		t.Fatal(err)
	}
	externals, err := db.Externals(ctx)
	_ = db.Close()
	if err != nil {
		t.Fatal(err)
	}
	if len(externals) != 1 || externals[0].LocalPath != "b/ext2" {
		t.Fatalf("EXTERNALS after detached failure = %+v, want only b/ext2", externals)
	}

	// Restore permissions and place an independent replacement WC at a/ext1:
	// retrying Update must clean up b/ext2 without touching the replacement WC.
	if err = os.Chmod(parentA, 0o750); err != nil {
		t.Fatal(err)
	}
	if err = os.RemoveAll(filepath.Join(parentA, "ext1")); err != nil {
		t.Fatal(err)
	}
	if _, err = instance.Checkout(ctx, rootURL+"/lib", filepath.Join(parentA, "ext1"), 2, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	if _, err = instance.Update(ctx, working, 2, wc.UpdateOptions{Depth: svn.DepthUnknown}); err != nil {
		t.Fatalf("retry Update(r2) = %v, want nil", err)
	}
	if _, statErr := os.Stat(filepath.Join(parentA, "ext1", ".svn", "wc.db")); statErr != nil {
		t.Fatalf("replacement WC at a/ext1 was unexpectedly removed: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(working, "b", "ext2")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("b/ext2 still exists after retry Update: %v", statErr)
	}
}

func TestProbingCallersSkipExternalUnderFileAncestor(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionMkdir, Path: "trunk/d"},
		{Kind: client.ActionPut, Path: "trunk/note.txt", Content: []byte("one\n")},
		{Kind: client.ActionMkdir, Path: "lib"},
		{Kind: client.ActionSetProperty, Path: "trunk/d", PropertyName: "svn:externals", PropertyValue: []byte("^/lib vendor/ext\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("r1")}})
	if err != nil {
		t.Fatal(err)
	}

	working := filepath.Join(t.TempDir(), "working")
	if _, err = instance.Checkout(ctx, rootURL+"/trunk", working, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}

	// Replace the unversioned intermediate parent "d/vendor" with a regular file.
	vendorPath := filepath.Join(working, "d", "vendor")
	if err = os.RemoveAll(vendorPath); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(vendorPath, []byte("file blocking vendor\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Probing callers (status, copy, relocate, and root commit --include-externals)
	// must treat ENOTDIR under the regular-file ancestor as an absent external
	// rather than aborting (matching Apache svn 1.15.0).
	if _, err = instance.Status(ctx, working, svn.Revision{}, wc.StatusOptions{Depth: svn.DepthInfinity}, func(*wc.Status) error { return nil }); err != nil {
		t.Fatalf("Status with file-blocked external parent = %v, want nil", err)
	}
	if err = instance.Copy(ctx, filepath.Join(working, "d"), filepath.Join(working, "d-copy")); err != nil {
		t.Fatalf("Copy with file-blocked external parent = %v, want nil", err)
	}
	if err = instance.Relocate(ctx, working, rootURL); err != nil {
		t.Fatalf("Relocate with file-blocked external parent = %v, want nil", err)
	}
	if err = os.WriteFile(filepath.Join(working, "note.txt"), []byte("two\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = instance.Commit(ctx, working, wc.CommitOptions{
		Depth:              svn.DepthInfinity,
		IncludeExternals:   true,
		RevisionProperties: svn.Props{"svn:log": []byte("r2")},
	}); err != nil {
		t.Fatalf("root Commit --include-externals with file-blocked external parent = %v, want nil", err)
	}
}

func TestDirExternalDeleteSQLFailureLeavesExternalIntact(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionMkdir, Path: "trunk/k"},
		{Kind: client.ActionMkdir, Path: "trunk/a"},
		{Kind: client.ActionMkdir, Path: "trunk/b"},
		{Kind: client.ActionMkdir, Path: "lib"},
		{Kind: client.ActionSetProperty, Path: "trunk/k", PropertyName: "svn:externals", PropertyValue: []byte("^/lib keep\n")},
		{Kind: client.ActionSetProperty, Path: "trunk/a", PropertyName: "svn:externals", PropertyValue: []byte("^/lib ext1\n")},
		{Kind: client.ActionSetProperty, Path: "trunk/b", PropertyName: "svn:externals", PropertyValue: []byte("^/lib ext2\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("r1")}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionSetProperty, Path: "trunk/a", PropertyName: "svn:externals", PropertyValue: nil},
		{Kind: client.ActionSetProperty, Path: "trunk/b", PropertyName: "svn:externals", PropertyValue: nil},
	}, client.MuccOptions{BaseRevision: 1, RevisionProperties: svn.Props{"svn:log": []byte("r2")}})
	if err != nil {
		t.Fatal(err)
	}

	working := filepath.Join(t.TempDir(), "working")
	if _, err = instance.Checkout(ctx, rootURL+"/trunk", working, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(working, ".svn", "wc.db")

	// After remainingExternals and processExternals finish (at ActionExternalEnd
	// for k/keep, immediately before the removal loop), re-seed a/ext1 and block
	// DELETE on a/ext1. Because RemoveExternal retires EXTERNALS BEFORE
	// destructive detachment, a/ext1/.svn stays intact and both a/ext1 and
	// b/ext2 remain registered for a clean retry.
	armed := false
	_, err = instance.Update(ctx, working, 2, wc.UpdateOptions{
		Depth: svn.DepthUnknown,
		Notify: func(event notify.Notify) {
			if armed || event.Action != notify.ActionExternalEnd {
				return
			}
			armed = true
			sqlDB, openErr := sql.Open("sqlite", dbPath)
			if openErr != nil {
				t.Errorf("open wc.db: %v", openErr)
				return
			}
			defer func() { _ = sqlDB.Close() }()
			for _, stmt := range []string{
				`INSERT OR IGNORE INTO EXTERNALS (wc_id,local_relpath,parent_relpath,repos_id,presence,kind,def_local_relpath,def_repos_relpath) VALUES (1,'a/ext1','a',1,'normal','dir','a','lib')`,
				`CREATE TRIGGER fail_del_ext1 BEFORE DELETE ON EXTERNALS WHEN OLD.local_relpath='a/ext1' BEGIN SELECT RAISE(ABORT, 'delete ext1 blocked'); END`,
			} {
				if _, execErr := sqlDB.ExecContext(ctx, stmt); execErr != nil {
					t.Errorf("%s: %v", stmt, execErr)
				}
			}
		},
	})
	if err == nil || !strings.Contains(err.Error(), "delete ext1 blocked") || errors.Is(err, wc.ErrExternalDetached) {
		t.Fatalf("Update(r2 with DELETE failure on a/ext1) = %v, want non-detached delete ext1 blocked", err)
	}
	if _, statErr := os.Stat(filepath.Join(working, "a", "ext1", ".svn", "wc.db")); statErr != nil {
		t.Fatalf("a/ext1/.svn/wc.db was detached despite DELETE failure: %v", statErr)
	}

	// Verify both a/ext1 and the unattempted pending removal b/ext2 are registered.
	db, err := wc.Open(ctx, working, wc.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	externals, err := db.Externals(ctx)
	if err != nil {
		t.Fatal(err)
	}
	seen := make(map[string]bool, len(externals))
	for _, ext := range externals {
		seen[ext.LocalPath] = true
	}
	if !seen["a/ext1"] || !seen["b/ext2"] {
		t.Fatalf("expected both a/ext1 and b/ext2 registered for retry, got %+v", externals)
	}
}

func TestObstructedFileExternalRestoreFailureIsPropagated(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionMkdir, Path: "trunk/a"},
		{Kind: client.ActionMkdir, Path: "trunk/b"},
		{Kind: client.ActionMkdir, Path: "lib"},
		{Kind: client.ActionPut, Path: "lib/f.txt", Content: []byte("orig\n")},
		{Kind: client.ActionSetProperty, Path: "trunk/a", PropertyName: "svn:externals", PropertyValue: []byte("^/lib/f.txt fext.txt\n")},
		{Kind: client.ActionSetProperty, Path: "trunk/b", PropertyName: "svn:externals", PropertyValue: []byte("^/lib ext2\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("r1")}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionSetProperty, Path: "trunk/a", PropertyName: "svn:externals", PropertyValue: nil},
		{Kind: client.ActionSetProperty, Path: "trunk/b", PropertyName: "svn:externals", PropertyValue: nil},
	}, client.MuccOptions{BaseRevision: 1, RevisionProperties: svn.Props{"svn:log": []byte("r2")}})
	if err != nil {
		t.Fatal(err)
	}

	working := filepath.Join(t.TempDir(), "working")
	if _, err = instance.Checkout(ctx, rootURL+"/trunk", working, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}

	// Replace a/fext.txt with an empty directory so RemoveExternal hits
	// ErrWCObstructedUpdate and attempts RestoreExternal.
	fextPath := filepath.Join(working, "a", "fext.txt")
	if err = os.Remove(fextPath); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(fextPath, 0o750); err != nil {
		t.Fatal(err)
	}

	// Block INSERT on a/fext.txt after collectExternals so RestoreExternal
	// fails: Update must NOT swallow the error and must restore sibling b/ext2.
	dbPath := filepath.Join(working, ".svn", "wc.db")
	_, err = instance.Update(ctx, working, 2, wc.UpdateOptions{
		Depth: svn.DepthUnknown,
		Notify: func(event notify.Notify) {
			if event.Action != notify.ActionUpdateCompleted {
				return
			}
			sqlDB, openErr := sql.Open("sqlite", dbPath)
			if openErr != nil {
				t.Errorf("open wc.db: %v", openErr)
				return
			}
			defer func() { _ = sqlDB.Close() }()
			if _, execErr := sqlDB.ExecContext(ctx, `CREATE TRIGGER fail_restore_fext BEFORE INSERT ON EXTERNALS WHEN NEW.local_relpath='a/fext.txt' BEGIN SELECT RAISE(ABORT, 'restore fext blocked'); END`); execErr != nil {
				t.Errorf("create trigger: %v", execErr)
			}
		},
	})
	if !errors.Is(err, wc.ErrExternalRestore) || !errors.Is(err, svn.ErrWCObstructedUpdate) || !strings.Contains(err.Error(), "restore fext blocked") {
		t.Fatalf("Update(r2 with restore failure on obstructed file external) = %v, want ErrExternalRestore + ErrWCObstructedUpdate + restore fext blocked", err)
	}

	// Verify sibling pending removal b/ext2 was restored by abort recovery.
	db, err := wc.Open(ctx, working, wc.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	externals, err := db.Externals(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(externals) != 1 || externals[0].LocalPath != "b/ext2" {
		t.Fatalf("EXTERNALS after obstructed restore failure = %+v, want b/ext2 preserved", externals)
	}
}

func TestExcludeWithEditedAndObstructedDirExternalMatchesApacheSVN(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionMkdir, Path: "trunk/ed"},
		{Kind: client.ActionMkdir, Path: "trunk/ob"},
		{Kind: client.ActionMkdir, Path: "lib"},
		{Kind: client.ActionPut, Path: "lib/f.txt", Content: []byte("orig\n")},
		{Kind: client.ActionSetProperty, Path: "trunk/ed", PropertyName: "svn:externals", PropertyValue: []byte("^/lib ext\n")},
		{Kind: client.ActionSetProperty, Path: "trunk/ob", PropertyName: "svn:externals", PropertyValue: []byte("^/lib ext\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("r1")}})
	if err != nil {
		t.Fatal(err)
	}

	working := filepath.Join(t.TempDir(), "working")
	if _, err = instance.Checkout(ctx, rootURL+"/trunk", working, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}

	// 1. Modify versioned file inside ed/ext (ErrClientModified).
	edFile := filepath.Join(working, "ed", "ext", "f.txt")
	if err = os.WriteFile(edFile, []byte("local edit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 2. Replace ob/ext with a plain file (ErrWCObstructedUpdate).
	obPath := filepath.Join(working, "ob", "ext")
	if err = os.RemoveAll(obPath); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(obPath, []byte("plain file\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	exclude := svn.DepthExclude
	var edEvent, obEvent notify.Notify
	if _, err = instance.Update(ctx, filepath.Join(working, "ed"), 1, wc.UpdateOptions{
		Depth:    svn.DepthUnknown,
		SetDepth: &exclude,
		Notify: func(e notify.Notify) {
			if e.Action == notify.ActionExternalRemoved {
				edEvent = e
			}
		},
	}); err != nil {
		t.Fatalf("exclude ed with edited dir external = %v, want nil (Apache svn 1.15.0 parity)", err)
	}
	if !errors.Is(edEvent.Error, svn.ErrClientModified) {
		t.Fatalf("ed ActionExternalRemoved error = %v, want ErrClientModified", edEvent.Error)
	}
	if _, err = instance.Update(ctx, filepath.Join(working, "ob"), 1, wc.UpdateOptions{
		Depth:    svn.DepthUnknown,
		SetDepth: &exclude,
		Notify: func(e notify.Notify) {
			if e.Action == notify.ActionExternalRemoved {
				obEvent = e
			}
		},
	}); err != nil {
		t.Fatalf("exclude ob with obstructed dir external = %v, want nil (Apache svn 1.15.0 parity)", err)
	}
	if obEvent.Action != notify.ActionExternalRemoved || obEvent.Error != nil {
		t.Fatalf("ob ActionExternalRemoved = %+v, want nil error", obEvent)
	}

	db, err := wc.Open(ctx, working, wc.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	for _, rel := range []string{"ed", "ob"} {
		info, infoErr := db.Info(ctx, filepath.Join(working, rel))
		if infoErr != nil || info.Presence != wc.PresenceExcluded {
			t.Fatalf("Info(%s) = (%+v, %v), want PresenceExcluded", rel, info, infoErr)
		}
	}
	if externals, extErr := db.Externals(ctx); extErr != nil || len(externals) != 0 {
		t.Fatalf("EXTERNALS after excluding ed and ob = (%+v, %v), want empty", externals, extErr)
	}
	if got, readErr := os.ReadFile(edFile); readErr != nil || string(got) != "local edit\n" { //nolint:gosec // test temp directory path
		t.Fatalf("ed/ext/f.txt = (%q, %v), want preserved", got, readErr)
	}
	if got, readErr := os.ReadFile(obPath); readErr != nil || string(got) != "plain file\n" { //nolint:gosec // test temp directory path
		t.Fatalf("ob/ext = (%q, %v), want preserved", got, readErr)
	}
}

func TestCommitIncludeExternalsRejectsPrimaryPendingWorkBeforeExternalCommit(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionMkdir, Path: "extlib"},
		{Kind: client.ActionPut, Path: "extlib/file.txt", Content: []byte("one\n")},
		{Kind: client.ActionSetProperty, Path: "trunk", PropertyName: "svn:externals", PropertyValue: []byte("^/extlib vendor\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("r1")}})
	if err != nil {
		t.Fatal(err)
	}

	working := filepath.Join(t.TempDir(), "working")
	if _, err = instance.Checkout(ctx, rootURL+"/trunk", working, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	// Edit the external outside trunk's URL and leave pending WORK_QUEUE in the
	// primary WC: Commit --include-externals must fail with ErrWCCleanupRequired
	// BEFORE committing the external.
	if err = os.WriteFile(filepath.Join(working, "vendor", "file.txt"), []byte("two\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sqlDB, err := sql.Open("sqlite", filepath.Join(working, ".svn", "wc.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = sqlDB.ExecContext(ctx, `INSERT INTO WORK_QUEUE (work) VALUES ('(file-remove missing.txt)')`); err != nil {
		_ = sqlDB.Close()
		t.Fatal(err)
	}
	if err = sqlDB.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err = instance.Commit(ctx, working, wc.CommitOptions{
		Depth:              svn.DepthInfinity,
		IncludeExternals:   true,
		RevisionProperties: svn.Props{"svn:log": []byte("should fail")},
	}); !errors.Is(err, svn.ErrWCCleanupRequired) {
		t.Fatalf("Commit --include-externals(pending primary WORK_QUEUE) = %v, want ErrWCCleanupRequired", err)
	}
	var content bytes.Buffer
	if err = instance.Cat(ctx, rootURL+"/extlib/file.txt", &content, client.CatOptions{IgnoreKeywords: true}); err != nil || content.String() != "one\n" {
		t.Fatalf("extlib/file.txt was partially committed: content=%q err=%v", content.String(), err)
	}

	// Also verify multi-WC CommitTargets --include-externals: clean primary WC
	// plus a second primary WC with pending WORK_QUEUE must fail BEFORE
	// committing the external.
	workingClean := filepath.Join(t.TempDir(), "working-clean")
	if _, err = instance.Checkout(ctx, rootURL+"/trunk", workingClean, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(workingClean, "vendor", "file.txt"), []byte("three\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = instance.CommitTargets(ctx, []string{workingClean, working}, wc.CommitOptions{
		Depth:              svn.DepthInfinity,
		IncludeExternals:   true,
		RevisionProperties: svn.Props{"svn:log": []byte("should fail secondary")},
	}); !errors.Is(err, svn.ErrWCCleanupRequired) {
		t.Fatalf("CommitTargets(clean primary + dirty secondary WORK_QUEUE) = %v, want ErrWCCleanupRequired", err)
	}
	content.Reset()
	if err = instance.Cat(ctx, rootURL+"/extlib/file.txt", &content, client.CatOptions{IgnoreKeywords: true}); err != nil || content.String() != "one\n" {
		t.Fatalf("extlib/file.txt was partially committed on secondary pending work: content=%q err=%v", content.String(), err)
	}
}

func TestDroppingEditedEnclosingAndCleanNestedExternalRemovesNested(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionMkdir, Path: "enc"},
		{Kind: client.ActionPut, Path: "enc/file.txt", Content: []byte("enc\n")},
		{Kind: client.ActionMkdir, Path: "inner"},
		{Kind: client.ActionPut, Path: "inner/file.txt", Content: []byte("inner\n")},
		{Kind: client.ActionSetProperty, Path: "trunk", PropertyName: "svn:externals", PropertyValue: []byte("^/enc enc\n^/inner enc/inner\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("r1")}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionSetProperty, Path: "trunk", PropertyName: "svn:externals", PropertyValue: nil},
	}, client.MuccOptions{BaseRevision: 1, RevisionProperties: svn.Props{"svn:log": []byte("r2")}})
	if err != nil {
		t.Fatal(err)
	}

	working := filepath.Join(t.TempDir(), "working")
	if _, err = instance.Checkout(ctx, rootURL+"/trunk", working, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	// Modify enc so enc stays on disk with enc/.svn intact while enc/inner is clean.
	encFile := filepath.Join(working, "enc", "file.txt")
	if err = os.WriteFile(encFile, []byte("enc-edited\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err = instance.Update(ctx, working, 2, wc.UpdateOptions{Depth: svn.DepthUnknown}); err != nil {
		t.Fatalf("Update(r2 dropping edited enc and clean enc/inner) = %v, want nil", err)
	}
	// enc stays preserved with its local modification, while clean enc/inner
	// must be removed rather than misidentified as an independent replacement WC.
	if got, readErr := os.ReadFile(encFile); readErr != nil || string(got) != "enc-edited\n" { //nolint:gosec // test temp directory path
		t.Fatalf("enc/file.txt = (%q, %v), want preserved local edit", got, readErr)
	}
	if _, statErr := os.Stat(filepath.Join(working, "enc", "inner")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("clean nested external enc/inner still exists: %v", statErr)
	}
	db, err := wc.Open(ctx, working, wc.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if externals, extErr := db.Externals(ctx); extErr != nil || len(externals) != 0 {
		t.Fatalf("EXTERNALS after dropping enc and enc/inner = (%+v, %v), want empty", externals, extErr)
	}
}

func TestDroppedFileExternalQueueDeleteFailureSelfHealsOnNextUpdate(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionMkdir, Path: "lib"},
		{Kind: client.ActionPut, Path: "lib/f.txt", Content: []byte("orig\n")},
		{Kind: client.ActionSetProperty, Path: "trunk", PropertyName: "svn:externals", PropertyValue: []byte("^/lib/f.txt vendor/fext.txt\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("r1")}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionSetProperty, Path: "trunk", PropertyName: "svn:externals", PropertyValue: nil},
	}, client.MuccOptions{BaseRevision: 1, RevisionProperties: svn.Props{"svn:log": []byte("r2")}})
	if err != nil {
		t.Fatal(err)
	}

	working := filepath.Join(t.TempDir(), "working")
	if _, err = instance.Checkout(ctx, rootURL+"/trunk", working, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(working, ".svn", "wc.db")
	fextPath := filepath.Join(working, "vendor", "fext.txt")
	vendorDir := filepath.Join(working, "vendor")

	// Right after collectExternals finishes (at ActionUpdateCompleted), fail
	// DELETE FROM WORK_QUEUE so file-remove unlinks vendor/fext.txt and then
	// rolls back (completed == 0). reconcileExternals must restore EXTERNALS
	// (because file_external=1 was rolled back and ErrExternalDetached is unset).
	armed := false
	_, err = instance.Update(ctx, working, 2, wc.UpdateOptions{
		Depth: svn.DepthUnknown,
		Notify: func(event notify.Notify) {
			if armed || event.Action != notify.ActionUpdateCompleted {
				return
			}
			armed = true
			sqlDB, openErr := sql.Open("sqlite", dbPath)
			if openErr != nil {
				t.Errorf("open wc.db: %v", openErr)
				return
			}
			defer func() { _ = sqlDB.Close() }()
			if _, execErr := sqlDB.ExecContext(ctx, `CREATE TRIGGER fail_wq_delete BEFORE DELETE ON WORK_QUEUE BEGIN SELECT RAISE(ABORT, 'wq delete blocked'); END`); execErr != nil {
				t.Errorf("create trigger: %v", execErr)
			}
		},
	})
	if err == nil || !strings.Contains(err.Error(), "wq delete blocked") || errors.Is(err, wc.ErrExternalDetached) {
		t.Fatalf("Update(r2 with WORK_QUEUE delete failure) = %v, want non-detached wq delete blocked", err)
	}
	if _, statErr := os.Stat(fextPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected vendor/fext.txt already unlinked on disk: %v", statErr)
	}

	db, err := wc.Open(ctx, working, wc.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if info, infoErr := db.Info(ctx, fextPath); infoErr != nil || !info.FileExternal {
		_ = db.Close()
		t.Fatalf("Info(vendor/fext.txt) after rollback = (%+v, %v), want file_external=1 preserved", info, infoErr)
	}
	externals, err := db.Externals(ctx)
	_ = db.Close()
	if err != nil || len(externals) != 1 || externals[0].LocalPath != "vendor/fext.txt" {
		t.Fatalf("EXTERNALS after rollback = (%+v, %v), want vendor/fext.txt restored for retry", externals, err)
	}

	// Remove the trigger and retry Update: self-heals via missing == true,
	// detaching NODES + EXTERNALS and pruning the empty parent vendor/.
	sqlDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = sqlDB.ExecContext(ctx, `DROP TRIGGER fail_wq_delete`); err != nil {
		_ = sqlDB.Close()
		t.Fatal(err)
	}
	if err = sqlDB.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = instance.Update(ctx, working, 2, wc.UpdateOptions{Depth: svn.DepthUnknown}); err != nil {
		t.Fatalf("retry Update(r2) = %v, want nil", err)
	}
	if _, statErr := os.Stat(vendorDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("empty parent vendor still exists after retry Update: %v", statErr)
	}
	db, err = wc.Open(ctx, working, wc.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, infoErr := db.Info(ctx, fextPath); !errors.Is(infoErr, svn.ErrWCPathNotFound) {
		t.Fatalf("Info(vendor/fext.txt) after retry Update = %v, want ErrWCPathNotFound", infoErr)
	}
	if externals, err = db.Externals(ctx); err != nil || len(externals) != 0 {
		t.Fatalf("EXTERNALS after retry Update = (%+v, %v), want empty", externals, err)
	}
}

func TestDroppingEditedEnclosingAndLockedNestedExternalRemovesNestedOnRetry(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionMkdir, Path: "enc"},
		{Kind: client.ActionPut, Path: "enc/file.txt", Content: []byte("enc\n")},
		{Kind: client.ActionMkdir, Path: "inner"},
		{Kind: client.ActionPut, Path: "inner/file.txt", Content: []byte("inner\n")},
		{Kind: client.ActionSetProperty, Path: "trunk", PropertyName: "svn:externals", PropertyValue: []byte("^/enc enc\n^/inner enc/inner\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("r1")}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionSetProperty, Path: "trunk", PropertyName: "svn:externals", PropertyValue: nil},
	}, client.MuccOptions{BaseRevision: 1, RevisionProperties: svn.Props{"svn:log": []byte("r2")}})
	if err != nil {
		t.Fatal(err)
	}

	working := filepath.Join(t.TempDir(), "working")
	if _, err = instance.Checkout(ctx, rootURL+"/trunk", working, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	// Edit enc and lock enc/inner, then drop both in r2.
	encFile := filepath.Join(working, "enc", "file.txt")
	if err = os.WriteFile(encFile, []byte("enc-edited\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sqlDB, err := sql.Open("sqlite", filepath.Join(working, "enc", "inner", ".svn", "wc.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = sqlDB.ExecContext(ctx, `INSERT INTO WC_LOCK VALUES(1,'',-1)`); err != nil {
		_ = sqlDB.Close()
		t.Fatal(err)
	}
	if err = sqlDB.Close(); err != nil {
		t.Fatal(err)
	}

	// First Update detaches enc (ErrClientModified) and keeps enc/inner registered.
	if _, err = instance.Update(ctx, working, 2, wc.UpdateOptions{Depth: svn.DepthUnknown}); !errors.Is(err, svn.ErrCLErrorProcessingExternals) {
		t.Fatalf("first Update(r2) = %v, want ErrCLErrorProcessingExternals", err)
	}
	// Unlock enc/inner and retry Update: matches Apache svn 1.15.0 by removing
	// enc/inner while preserving edited enc.
	if err = instance.Cleanup(ctx, filepath.Join(working, "enc", "inner")); err != nil {
		t.Fatal(err)
	}
	if _, err = instance.Update(ctx, working, 2, wc.UpdateOptions{Depth: svn.DepthUnknown}); err != nil {
		t.Fatalf("retry Update(r2) = %v, want nil", err)
	}
	if got, readErr := os.ReadFile(encFile); readErr != nil || string(got) != "enc-edited\n" { //nolint:gosec // test temp directory path
		t.Fatalf("enc/file.txt = (%q, %v), want preserved", got, readErr)
	}
	if _, statErr := os.Stat(filepath.Join(working, "enc", "inner")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("enc/inner still exists after unlock + retry Update: %v", statErr)
	}
}

func TestMergeAndPatchRejectNonEmptyWorkQueueBeforeEditingExistingFiles(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionPut, Path: "trunk/file.txt", Content: []byte("one\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("r1")}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionCopy, Path: "branch", Source: rootURL + "/trunk", Revision: 1},
	}, client.MuccOptions{BaseRevision: 1, RevisionProperties: svn.Props{"svn:log": []byte("r2")}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionPut, Path: "branch/file.txt", Content: []byte("two\n")},
	}, client.MuccOptions{BaseRevision: 2, RevisionProperties: svn.Props{"svn:log": []byte("r3")}})
	if err != nil {
		t.Fatal(err)
	}

	working := filepath.Join(t.TempDir(), "working")
	if _, err = instance.Checkout(ctx, rootURL+"/trunk", working, 3, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	sqlDB, err := sql.Open("sqlite", filepath.Join(working, ".svn", "wc.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = sqlDB.ExecContext(ctx, `INSERT INTO WORK_QUEUE (work) VALUES ('(file-remove missing.txt)')`); err != nil {
		_ = sqlDB.Close()
		t.Fatal(err)
	}
	if err = sqlDB.Close(); err != nil {
		t.Fatal(err)
	}

	filePath := filepath.Join(working, "file.txt")
	// Edit-only Merge must fail with ErrWCCleanupRequired before modifying file.txt.
	if err = instance.Merge(ctx, rootURL+"/branch", working, client.MergeOptions{
		Ranges: []svn.RevisionRange{{Start: svn.Revision{Kind: svn.RevisionNumber, Number: 2}, End: svn.Revision{Kind: svn.RevisionNumber, Number: 3}}},
	}); !errors.Is(err, svn.ErrWCCleanupRequired) {
		t.Fatalf("Merge(non-empty WORK_QUEUE) = %v, want ErrWCCleanupRequired", err)
	}
	if got, readErr := os.ReadFile(filePath); readErr != nil || string(got) != "one\n" { //nolint:gosec // test temp directory path
		t.Fatalf("file.txt modified by failed Merge: (%q, %v)", got, readErr)
	}

	// Edit-only Patch must fail with ErrWCCleanupRequired before modifying file.txt.
	patchFile := filepath.Join(t.TempDir(), "edit.patch")
	if err = os.WriteFile(patchFile, []byte("Index: file.txt\n===================================================================\n--- file.txt\t(revision 3)\n+++ file.txt\t(working copy)\n@@ -1 +1 @@\n-one\n+patched\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = instance.Patch(ctx, patchFile, working, client.PatchOptions{}); !errors.Is(err, svn.ErrWCCleanupRequired) {
		t.Fatalf("Patch(non-empty WORK_QUEUE) = %v, want ErrWCCleanupRequired", err)
	}
	if got, readErr := os.ReadFile(filePath); readErr != nil || string(got) != "one\n" { //nolint:gosec // test temp directory path
		t.Fatalf("file.txt modified by failed Patch: (%q, %v)", got, readErr)
	}
}

func TestIncomingDirectoryDeletionWithTouchedChildDoesNotDeadlock(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionMkdir, Path: "trunk/dir"},
		{Kind: client.ActionPut, Path: "trunk/dir/file.txt", Content: []byte("clean\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("r1")}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionDelete, Path: "trunk/dir", Revision: 1},
	}, client.MuccOptions{BaseRevision: 1, RevisionProperties: svn.Props{"svn:log": []byte("r2")}})
	if err != nil {
		t.Fatal(err)
	}

	working := filepath.Join(t.TempDir(), "working")
	if _, err = instance.Checkout(ctx, rootURL+"/trunk", working, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	// Touch dir/file.txt's mtime without modifying content so the incoming
	// directory deletion's Diff -> Status walk triggers flushStatusFileInfo
	// while updateEditor already holds txGate.
	touched := filepath.Join(working, "dir", "file.txt")
	future := time.Now().Add(10 * time.Second)
	if err = os.Chtimes(touched, future, future); err != nil {
		t.Fatal(err)
	}

	if _, err = instance.Update(ctx, working, 2, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatalf("Update(incoming dir delete with touched clean child) = %v, want nil", err)
	}
	if _, statErr := os.Stat(filepath.Join(working, "dir")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("deleted dir still exists: %v", statErr)
	}
}

func TestCommitTargetsHoldsSecondaryWCLockAcrossExternalCommit(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionPut, Path: "trunk/note.txt", Content: []byte("one\n")},
		{Kind: client.ActionMkdir, Path: "extlib"},
		{Kind: client.ActionPut, Path: "extlib/file.txt", Content: []byte("ext-one\n")},
		{Kind: client.ActionSetProperty, Path: "trunk", PropertyName: "svn:externals", PropertyValue: []byte("^/extlib vendor\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("r1")}})
	if err != nil {
		t.Fatal(err)
	}

	working1 := filepath.Join(t.TempDir(), "working1")
	working2 := filepath.Join(t.TempDir(), "working2")
	if _, err = instance.Checkout(ctx, rootURL+"/trunk", working1, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	if _, err = instance.Checkout(ctx, rootURL+"/trunk", working2, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(working1, "vendor", "file.txt"), []byte("ext-two\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(working2, "note.txt"), []byte("two\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Verify working2's WC_LOCK is already held while working1's external
	// commit is in progress (continuous lock lifetime from preflight through
	// external and main commits).
	sawExternalCommit := false
	secondaryLockedDuringExternal := false
	secondaryDBPath := filepath.Join(working2, ".svn", "wc.db")
	if _, err = instance.CommitTargets(ctx, []string{working1, working2}, wc.CommitOptions{
		Depth:              svn.DepthInfinity,
		IncludeExternals:   true,
		RevisionProperties: svn.Props{"svn:log": []byte("multi-wc with externals")},
		Notify: func(event notify.Notify) {
			if event.Action != notify.ActionCommitModified || !strings.HasSuffix(filepath.ToSlash(event.Path), "vendor/file.txt") {
				return
			}
			sawExternalCommit = true
			sqlDB, openErr := sql.Open("sqlite", secondaryDBPath)
			if openErr != nil {
				t.Errorf("open secondary wc.db: %v", openErr)
				return
			}
			defer func() { _ = sqlDB.Close() }()
			var locks int
			if scanErr := sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM WC_LOCK`).Scan(&locks); scanErr != nil {
				t.Errorf("query secondary WC_LOCK: %v", scanErr)
				return
			}
			secondaryLockedDuringExternal = locks > 0
		},
	}); err != nil {
		t.Fatalf("CommitTargets(working1, working2, IncludeExternals) = %v, want nil", err)
	}
	if !sawExternalCommit || !secondaryLockedDuringExternal {
		t.Fatalf("sawExternalCommit=%t secondaryLockedDuringExternal=%t, want both true", sawExternalCommit, secondaryLockedDuringExternal)
	}
}

func TestSwitchEnclosingExternalAndDropNestedRemovesNested(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionMkdir, Path: "old"},
		{Kind: client.ActionPut, Path: "old/f.txt", Content: []byte("old\n")},
		{Kind: client.ActionMkdir, Path: "new"},
		{Kind: client.ActionPut, Path: "new/f.txt", Content: []byte("new\n")},
		{Kind: client.ActionMkdir, Path: "inner"},
		{Kind: client.ActionPut, Path: "inner/i.txt", Content: []byte("inner\n")},
		{Kind: client.ActionSetProperty, Path: "trunk", PropertyName: "svn:externals", PropertyValue: []byte("^/old enc\n^/inner enc/inner\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("r1")}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionSetProperty, Path: "trunk", PropertyName: "svn:externals", PropertyValue: []byte("^/new enc\n")},
	}, client.MuccOptions{BaseRevision: 1, RevisionProperties: svn.Props{"svn:log": []byte("r2")}})
	if err != nil {
		t.Fatal(err)
	}

	working := filepath.Join(t.TempDir(), "working")
	if _, err = instance.Checkout(ctx, rootURL+"/trunk", working, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	if _, err = instance.Update(ctx, working, 2, wc.UpdateOptions{Depth: svn.DepthUnknown}); err != nil {
		t.Fatalf("Update(r2 switching enc to ^/new and dropping enc/inner) = %v, want nil", err)
	}
	if got, readErr := os.ReadFile(filepath.Join(working, "enc", "f.txt")); readErr != nil || string(got) != "new\n" { //nolint:gosec // test temp directory path
		t.Fatalf("switched enc/f.txt = (%q, %v), want new", got, readErr)
	}
	if _, statErr := os.Stat(filepath.Join(working, "enc", "inner")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("dropped enc/inner still exists after switching enclosing external: %v", statErr)
	}
}

func TestPegRenamedEnclosingExternalAllowsNestedDrop(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionMkdir, Path: "orig"},
		{Kind: client.ActionPut, Path: "orig/f.txt", Content: []byte("orig\n")},
		{Kind: client.ActionMkdir, Path: "inner"},
		{Kind: client.ActionPut, Path: "inner/i.txt", Content: []byte("inner\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("r1")}})
	if err != nil {
		t.Fatal(err)
	}
	// Rename orig -> renamed in r2, then define -r1 ^/renamed@2 enc in r3
	// (so enc's checked-out URL is /orig at r1 while DefinitionReposPath is renamed).
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionCopy, Path: "renamed", Source: rootURL + "/orig", Revision: 1, NodeKind: svn.NodeDir},
		{Kind: client.ActionDelete, Path: "orig", Revision: 1},
	}, client.MuccOptions{BaseRevision: 1, RevisionProperties: svn.Props{"svn:log": []byte("r2")}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionSetProperty, Path: "trunk", PropertyName: "svn:externals", PropertyValue: []byte("-r1 ^/renamed@2 enc\n^/inner enc/inner\n")},
	}, client.MuccOptions{BaseRevision: 2, RevisionProperties: svn.Props{"svn:log": []byte("r3")}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionSetProperty, Path: "trunk", PropertyName: "svn:externals", PropertyValue: []byte("-r1 ^/renamed@2 enc\n")},
	}, client.MuccOptions{BaseRevision: 3, RevisionProperties: svn.Props{"svn:log": []byte("r4")}})
	if err != nil {
		t.Fatal(err)
	}

	working := filepath.Join(t.TempDir(), "working")
	if _, err = instance.Checkout(ctx, rootURL+"/trunk", working, 3, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	if _, err = instance.Update(ctx, working, 4, wc.UpdateOptions{Depth: svn.DepthUnknown}); err != nil {
		t.Fatalf("Update(r4 dropping enc/inner under peg-renamed enc) = %v, want nil", err)
	}
	if _, statErr := os.Stat(filepath.Join(working, "enc", "inner")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("enc/inner still exists under peg-renamed enclosing external: %v", statErr)
	}
}

func TestCommitTargetsDepthImmediatesReusesPrelockedExternalHandle(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionMkdir, Path: "trunk/sub"},
		{Kind: client.ActionPut, Path: "trunk/sub/f.txt", Content: []byte("one\n")},
		{Kind: client.ActionSetProperty, Path: "trunk", PropertyName: "svn:externals", PropertyValue: []byte("^/trunk/sub vendor\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("r1")}})
	if err != nil {
		t.Fatal(err)
	}

	working := filepath.Join(t.TempDir(), "working")
	if _, err = instance.Checkout(ctx, rootURL+"/trunk", working, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	vendor := filepath.Join(working, "vendor")
	if err = instance.SetProperty(ctx, vendor, "custom:p", []byte("val"), false); err != nil {
		t.Fatal(err)
	}

	// Targets [working, working/vendor] with IncludeExternals=true and
	// DepthImmediates prelocks vendor in LockCommitTargets; the external pass
	// must reuse that handle instead of deadlocking with ErrWCLocked.
	if _, err = instance.CommitTargets(ctx, []string{working, vendor}, wc.CommitOptions{
		Depth:              svn.DepthImmediates,
		IncludeExternals:   true,
		RevisionProperties: svn.Props{"svn:log": []byte("immediates with prelocked external")},
	}); err != nil {
		t.Fatalf("CommitTargets([w, w/vendor], DepthImmediates, IncludeExternals) = %v, want nil", err)
	}
}

func TestCommitIncludeExternalsPreflightsNestedExternalBeforeSeparateExternalCommit(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionMkdir, Path: "trunk/nested"},
		{Kind: client.ActionPut, Path: "trunk/nested/n.txt", Content: []byte("n1\n")},
		{Kind: client.ActionMkdir, Path: "other"},
		{Kind: client.ActionPut, Path: "other/o.txt", Content: []byte("o1\n")},
		{Kind: client.ActionSetProperty, Path: "trunk", PropertyName: "svn:externals", PropertyValue: []byte("^/other a_sep\n^/trunk/nested b_nest\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("r1")}})
	if err != nil {
		t.Fatal(err)
	}

	working := filepath.Join(t.TempDir(), "working")
	if _, err = instance.Checkout(ctx, rootURL+"/trunk", working, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(working, "a_sep", "o.txt"), []byte("o2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sqlDB, err := sql.Open("sqlite", filepath.Join(working, "b_nest", ".svn", "wc.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = sqlDB.ExecContext(ctx, `INSERT INTO WORK_QUEUE (work) VALUES ('(file-remove missing.txt)')`); err != nil {
		_ = sqlDB.Close()
		t.Fatal(err)
	}
	if err = sqlDB.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err = instance.Commit(ctx, working, wc.CommitOptions{
		Depth:              svn.DepthInfinity,
		IncludeExternals:   true,
		RevisionProperties: svn.Props{"svn:log": []byte("should fail before separate external commit")},
	}); !errors.Is(err, svn.ErrWCCleanupRequired) {
		t.Fatalf("Commit --include-externals(pending work in b_nest) = %v, want ErrWCCleanupRequired", err)
	}
	var content bytes.Buffer
	if err = instance.Cat(ctx, rootURL+"/other/o.txt", &content, client.CatOptions{IgnoreKeywords: true}); err != nil || content.String() != "o1\n" {
		t.Fatalf("separate external a_sep was partially committed before b_nest preflight failed: %q err=%v", content.String(), err)
	}
}

func TestSubtreeUpdateDoesNotReplaySiblingWorkQueueItems(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionMkdir, Path: "trunk/left"},
		{Kind: client.ActionPut, Path: "trunk/left/keep.txt", Content: []byte("left\n")},
		{Kind: client.ActionMkdir, Path: "trunk/right"},
		{Kind: client.ActionPut, Path: "trunk/right/r.txt", Content: []byte("r1\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("r1")}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionPut, Path: "trunk/right/r.txt", Content: []byte("r2\n")},
	}, client.MuccOptions{BaseRevision: 1, RevisionProperties: svn.Props{"svn:log": []byte("r2")}})
	if err != nil {
		t.Fatal(err)
	}

	working := filepath.Join(t.TempDir(), "working")
	if _, err = instance.Checkout(ctx, rootURL+"/trunk", working, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	// Seed a WORK_QUEUE item targeting sibling subtree left/keep.txt.
	sqlDB, err := sql.Open("sqlite", filepath.Join(working, ".svn", "wc.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = sqlDB.ExecContext(ctx, `INSERT INTO WORK_QUEUE (work) VALUES ('(file-remove left/keep.txt)')`); err != nil {
		_ = sqlDB.Close()
		t.Fatal(err)
	}
	if err = sqlDB.Close(); err != nil {
		t.Fatal(err)
	}

	// Updating only right/ must replay only right/'s own work items and leave
	// sibling left/keep.txt and its WORK_QUEUE item completely untouched.
	if _, err = instance.Update(ctx, filepath.Join(working, "right"), 2, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatalf("Update(right/) = %v, want nil", err)
	}
	if got, readErr := os.ReadFile(filepath.Join(working, "right", "r.txt")); readErr != nil || string(got) != "r2\n" { //nolint:gosec // test temp directory path
		t.Fatalf("right/r.txt = (%q, %v), want r2", got, readErr)
	}
	if got, readErr := os.ReadFile(filepath.Join(working, "left", "keep.txt")); readErr != nil || string(got) != "left\n" { //nolint:gosec // test temp directory path
		t.Fatalf("sibling left/keep.txt was deleted by right/ update: (%q, %v)", got, readErr)
	}
	sqlDB, err = sql.Open("sqlite", filepath.Join(working, ".svn", "wc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sqlDB.Close() }()
	var remaining int
	if err = sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM WORK_QUEUE`).Scan(&remaining); err != nil || remaining != 1 {
		t.Fatalf("sibling WORK_QUEUE count = (%d, %v), want (1, nil)", remaining, err)
	}

	// Conversely, an overlapping pending WORK_QUEUE item on right/ must be
	// rejected with ErrWCCleanupRequired before updating right/ so an older
	// file-remove cannot survive and later delete the freshly installed BASE file.
	if _, err = sqlDB.ExecContext(ctx, `INSERT INTO WORK_QUEUE (work) VALUES ('(file-remove right/r.txt)')`); err != nil {
		t.Fatal(err)
	}
	if _, err = instance.Update(ctx, filepath.Join(working, "right"), 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); !errors.Is(err, svn.ErrWCCleanupRequired) {
		t.Fatalf("Update(right/) with overlapping WORK_QUEUE = %v, want ErrWCCleanupRequired", err)
	}
	if got, readErr := os.ReadFile(filepath.Join(working, "right", "r.txt")); readErr != nil || string(got) != "r2\n" { //nolint:gosec // test temp directory path
		t.Fatalf("right/r.txt mutated despite ErrWCCleanupRequired: (%q, %v)", got, readErr)
	}
}

func TestPegRenamedEnclosingExternalRejectsSameRepoSameRevReplacementWC(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "orig"},
		{Kind: client.ActionPut, Path: "orig/o.txt", Content: []byte("orig\n")},
		{Kind: client.ActionMkdir, Path: "other"},
		{Kind: client.ActionPut, Path: "other/x.txt", Content: []byte("other\n")},
		{Kind: client.ActionMkdir, Path: "inner"},
		{Kind: client.ActionPut, Path: "inner/i.txt", Content: []byte("inner\n")},
		{Kind: client.ActionMkdir, Path: "trunk"},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("r1")}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionCopy, Path: "renamed", Source: rootURL + "/orig", Revision: 1, NodeKind: svn.NodeDir},
		{Kind: client.ActionDelete, Path: "orig", Revision: 1},
	}, client.MuccOptions{BaseRevision: 1, RevisionProperties: svn.Props{"svn:log": []byte("r2 rename")}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionSetProperty, Path: "trunk", PropertyName: "svn:externals", PropertyValue: []byte("-r1 ^/renamed@2 enc\n^/inner enc/inner\n")},
	}, client.MuccOptions{BaseRevision: 2, RevisionProperties: svn.Props{"svn:log": []byte("r3 externals")}})
	if err != nil {
		t.Fatal(err)
	}

	working := filepath.Join(t.TempDir(), "working")
	if _, err = instance.Checkout(ctx, rootURL+"/trunk", working, 3, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}

	// Replace enc with a WC from the SAME repository at the SAME revision r1,
	// pointing to unrelated URL ^/other instead of peg-history ^/orig, with a
	// local edit so dropping enc preserves it at ^/other@1 while enc/inner is
	// evaluated.
	encPath := filepath.Join(working, "enc")
	if err = os.RemoveAll(encPath); err != nil {
		t.Fatal(err)
	}
	if _, err = instance.Checkout(ctx, rootURL+"/other", encPath, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(encPath, "x.txt"), []byte("modified\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Place an independent nested WC at enc/inner inside the replacement WC.
	innerPath := filepath.Join(encPath, "inner")
	if _, err = instance.Checkout(ctx, rootURL+"/inner", innerPath, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}

	// Dropping both enc and enc/inner must NOT trust the unrelated ^/other@1
	// replacement WC as the peg-history external -r1 ^/renamed@2 (whose proven
	// operative URL is ^/orig@1): enc/inner must be preserved untouched.
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionSetProperty, Path: "trunk", PropertyName: "svn:externals", PropertyValue: []byte("")},
	}, client.MuccOptions{BaseRevision: 3, RevisionProperties: svn.Props{"svn:log": []byte("r4 drop externals")}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = instance.Update(ctx, working, 4, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatalf("Update dropping enc/inner inside same-repo/same-rev unrelated replacement = %v", err)
	}
	if got, readErr := os.ReadFile(filepath.Join(innerPath, "i.txt")); readErr != nil || string(got) != "inner\n" { //nolint:gosec // test temp directory path
		t.Fatalf("enc/inner inside unrelated ^/other@1 replacement WC was removed: (%q, %v)", got, readErr)
	}
}

func TestSwitchedDirectoryExternalRemovedCleanlyAndModifiedReplacementPreserved(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	otherRepo, err := repos.Create(ctx, filepath.Join(t.TempDir(), "other"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = otherRepo.Close() })
	rootURL := repository.URL()
	otherURL := otherRepo.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, otherURL, []client.Action{
		{Kind: client.ActionPut, Path: "precious.txt", Content: []byte("other\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("other r1")}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "lib1"},
		{Kind: client.ActionPut, Path: "lib1/a.txt", Content: []byte("v1\n")},
		{Kind: client.ActionMkdir, Path: "d"},
		{Kind: client.ActionSetProperty, Path: "d", PropertyName: "svn:externals", PropertyValue: []byte("^/lib1 ext\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("r1")}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionCopy, Path: "lib2", Source: rootURL + "/lib1", Revision: 1, NodeKind: svn.NodeDir},
	}, client.MuccOptions{BaseRevision: 1, RevisionProperties: svn.Props{"svn:log": []byte("r2")}})
	if err != nil {
		t.Fatal(err)
	}

	// Apache svn 1.15.0 parity: a locally switched clean directory external is
	// removed cleanly when dropped.
	w1 := filepath.Join(t.TempDir(), "w1")
	if _, err = instance.Checkout(ctx, rootURL, w1, 2, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	if _, err = instance.Switch(ctx, filepath.Join(w1, "d", "ext"), rootURL+"/lib2", 2, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	if err = instance.SetProperty(ctx, filepath.Join(w1, "d"), "svn:externals", nil, false); err != nil {
		t.Fatal(err)
	}
	if _, err = instance.Update(ctx, w1, 2, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatalf("Update dropping switched clean directory external = %v, want nil", err)
	}
	if _, statErr := os.Stat(filepath.Join(w1, "d", "ext")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("switched clean directory external still exists: %v", statErr)
	}

	// After rm --keep-local d, a replacement WC with local edits is preserved
	// on disk (ErrClientModified) and never loses uncommitted work.
	w2 := filepath.Join(t.TempDir(), "w2")
	if _, err = instance.Checkout(ctx, rootURL, w2, 2, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	if err = instance.Delete(ctx, filepath.Join(w2, "d"), wc.DeleteOptions{KeepLocal: true}); err != nil {
		t.Fatal(err)
	}
	extPath := filepath.Join(w2, "d", "ext")
	if err = os.RemoveAll(extPath); err != nil {
		t.Fatal(err)
	}
	if _, err = instance.Checkout(ctx, otherURL, extPath, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(extPath, "precious.txt"), []byte("local edit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = instance.Update(ctx, w2, 2, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatalf("Update with rm --keep-local d and modified replacement WC = %v, want nil", err)
	}
	if got, readErr := os.ReadFile(filepath.Join(extPath, "precious.txt")); readErr != nil || string(got) != "local edit\n" { //nolint:gosec // test temp directory path
		t.Fatalf("modified replacement WC file lost: (%q, %v)", got, readErr)
	}
}

func TestUpdateReplayMovedAddsInstallsDestinationFilesAndDrainsWorkQueue(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionMkdir, Path: "trunk/dir"},
		{Kind: client.ActionPut, Path: "trunk/dir/existing.txt", Content: []byte("one\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("r1")}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk/dir/sub"},
		{Kind: client.ActionPut, Path: "trunk/dir/sub/added.txt", Content: []byte("incoming\n")},
	}, client.MuccOptions{BaseRevision: 1, RevisionProperties: svn.Props{"svn:log": []byte("r2")}})
	if err != nil {
		t.Fatal(err)
	}

	working := filepath.Join(t.TempDir(), "working")
	if _, err = instance.Checkout(ctx, rootURL+"/trunk", working, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	if err = instance.Move(ctx, filepath.Join(working, "dir"), filepath.Join(working, "moved"), false); err != nil {
		t.Fatal(err)
	}
	if _, err = instance.Update(ctx, working, 2, wc.UpdateOptions{Depth: svn.DepthInfinity, Accept: wc.ConflictMineConflict}); err != nil {
		t.Fatalf("Update with incoming adds under locally moved dir = %v, want nil", err)
	}
	if got, readErr := os.ReadFile(filepath.Join(working, "moved", "sub", "added.txt")); readErr != nil || string(got) != "incoming\n" { //nolint:gosec // test temp directory path
		t.Fatalf("moved/sub/added.txt = (%q, %v), want incoming", got, readErr)
	}
	sqlDB, err := sql.Open("sqlite", filepath.Join(working, ".svn", "wc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sqlDB.Close() }()
	var remaining int
	if err = sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM WORK_QUEUE`).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("WORK_QUEUE count after replayMovedAdds update = (%d, %v), want (0, nil)", remaining, err)
	}
}

func TestUpdateSetDepthEmptyAndExcludeRejectOverlappingPendingWork(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repository, err := repos.Create(ctx, filepath.Join(t.TempDir(), "repository"), repos.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	rootURL := repository.URL()
	instance := client.New(nil)
	_, err = instance.Mucc(ctx, rootURL, []client.Action{
		{Kind: client.ActionMkdir, Path: "trunk"},
		{Kind: client.ActionMkdir, Path: "trunk/right"},
		{Kind: client.ActionPut, Path: "trunk/right/r.txt", Content: []byte("r1\n")},
		{Kind: client.ActionMkdir, Path: "lib"},
		{Kind: client.ActionPut, Path: "lib/l.txt", Content: []byte("l1\n")},
		{Kind: client.ActionSetProperty, Path: "trunk/right", PropertyName: "svn:externals", PropertyValue: []byte("^/lib ext\n")},
	}, client.MuccOptions{RevisionProperties: svn.Props{"svn:log": []byte("r1")}})
	if err != nil {
		t.Fatal(err)
	}

	working := filepath.Join(t.TempDir(), "working")
	if _, err = instance.Checkout(ctx, rootURL+"/trunk", working, 1, wc.UpdateOptions{Depth: svn.DepthInfinity}); err != nil {
		t.Fatal(err)
	}
	sqlDB, err := sql.Open("sqlite", filepath.Join(working, ".svn", "wc.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = sqlDB.ExecContext(ctx, `INSERT INTO WORK_QUEUE (work) VALUES ('(file-remove right/r.txt)')`); err != nil {
		_ = sqlDB.Close()
		t.Fatal(err)
	}
	if err = sqlDB.Close(); err != nil {
		t.Fatal(err)
	}

	rightDir := filepath.Join(working, "right")
	empty := svn.DepthEmpty
	if _, err = instance.Update(ctx, rightDir, 1, wc.UpdateOptions{Depth: svn.DepthInfinity, SetDepth: &empty}); !errors.Is(err, svn.ErrWCCleanupRequired) {
		t.Fatalf("Update(right, --set-depth empty) with overlapping work = %v, want ErrWCCleanupRequired", err)
	}
	if got, readErr := os.ReadFile(filepath.Join(rightDir, "r.txt")); readErr != nil || string(got) != "r1\n" { //nolint:gosec // test temp directory path
		t.Fatalf("right/r.txt deleted by --set-depth empty despite pending work: (%q, %v)", got, readErr)
	}
	db, err := wc.Open(ctx, working, wc.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if info, infoErr := db.Info(ctx, rightDir); infoErr != nil || info.Depth != svn.DepthInfinity {
		t.Fatalf("right depth mutated by --set-depth empty despite pending work: (%+v, %v)", info, infoErr)
	}

	exclude := svn.DepthExclude
	if _, err = instance.Update(ctx, rightDir, 1, wc.UpdateOptions{Depth: svn.DepthInfinity, SetDepth: &exclude}); !errors.Is(err, svn.ErrWCCleanupRequired) {
		t.Fatalf("Update(right, --set-depth exclude) with overlapping work = %v, want ErrWCCleanupRequired", err)
	}
	if got, readErr := os.ReadFile(filepath.Join(rightDir, "ext", "l.txt")); readErr != nil || string(got) != "l1\n" { //nolint:gosec // test temp directory path
		t.Fatalf("right/ext removed by --set-depth exclude despite pending work: (%q, %v)", got, readErr)
	}
	if info, infoErr := db.Info(ctx, rightDir); infoErr != nil || info.Depth != svn.DepthInfinity || info.Presence != wc.PresenceNormal {
		t.Fatalf("right excluded despite pending work: (%+v, %v)", info, infoErr)
	}
}
