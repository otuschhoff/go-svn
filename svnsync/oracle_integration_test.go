//go:build integration

package svnsync

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/ra"
	_ "github.com/otuschhoff/go-svn/ra/ralocal"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

// TestOracleSvnsyncParity mirrors fixture repositories (basic.dump and
// mergeinfo.dump) with both go-svn's svnsync.Mirror and Apache's native
// `svnsync` CLI, asserting semantic canonical dump equivalence and Apache
// `svnadmin verify` success.
func TestOracleSvnsyncParity(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX pre-revprop-change hook")
	}
	svnadmin := testutil.RequireTool(t, "svnadmin", "GOSVN_SVNADMIN")
	svnsyncBin := testutil.RequireTool(t, "svnsync", "GOSVN_SVNSYNC")

	for _, fixture := range []string{"basic.dump", "mergeinfo.dump"} {
		t.Run(fixture, func(t *testing.T) {
			ctx := t.Context()
			root := t.TempDir()
			srcRepo := filepath.Join(root, "src")
			apDst := filepath.Join(root, "ap-dst")
			goDst := filepath.Join(root, "go-dst")

			createRepo := func(dir string) {
				t.Helper()
				if out, err := exec.CommandContext(ctx, svnadmin, "create", dir).CombinedOutput(); err != nil { //nolint:gosec // integration test invokes local svnadmin
					t.Fatalf("svnadmin create %s: %v\n%s", dir, err, out)
				}
				hook := filepath.Join(dir, "hooks", "pre-revprop-change")
				if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}

			createRepo(srcRepo)
			dumpBytes, err := os.ReadFile(filepath.Join("..", "testdata", "repos", fixture)) //nolint:gosec // test fixture name from fixed table
			if err != nil {
				t.Fatal(err)
			}
			loadCmd := exec.CommandContext(ctx, svnadmin, "load", "-q", srcRepo) //nolint:gosec // integration test invokes local svnadmin
			loadCmd.Stdin = bytes.NewReader(dumpBytes)
			if out, loadErr := loadCmd.CombinedOutput(); loadErr != nil {
				t.Fatalf("svnadmin load: %v\n%s", loadErr, out)
			}

			createRepo(apDst)
			createRepo(goDst)
			const mirrorUUID = "11111111-2222-3333-4444-555555555555"
			for _, dst := range []string{apDst, goDst} {
				if out, uErr := exec.CommandContext(ctx, svnadmin, "setuuid", dst, mirrorUUID).CombinedOutput(); uErr != nil { //nolint:gosec // integration test invokes local svnadmin
					t.Fatalf("svnadmin setuuid %s: %v\n%s", dst, uErr, out)
				}
			}

			srcURL, err := svnpath.DirentToFileURL(srcRepo)
			if err != nil {
				t.Fatal(err)
			}
			apURL, err := svnpath.DirentToFileURL(apDst)
			if err != nil {
				t.Fatal(err)
			}
			goURL, err := svnpath.DirentToFileURL(goDst)
			if err != nil {
				t.Fatal(err)
			}

			// Mirror with Apache svnsync CLI.
			if out, initErr := exec.CommandContext(ctx, svnsyncBin, "init", "--non-interactive", apURL, srcURL).CombinedOutput(); initErr != nil { //nolint:gosec // integration test invokes local svnsync
				t.Fatalf("svnsync init: %v\n%s", initErr, out)
			}
			if out, syncErr := exec.CommandContext(ctx, svnsyncBin, "sync", "--non-interactive", apURL).CombinedOutput(); syncErr != nil { //nolint:gosec // integration test invokes local svnsync
				t.Fatalf("svnsync sync: %v\n%s", syncErr, out)
			}

			// Mirror with go-svn svnsync.Mirror.
			srcSess, _, err := ra.Open(ctx, srcURL, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if closeErr := srcSess.Close(); closeErr != nil {
					t.Errorf("close source RA session: %v", closeErr)
				}
			})
			dstSess, _, err := ra.Open(ctx, goURL, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if closeErr := dstSess.Close(); closeErr != nil {
					t.Errorf("close destination RA session: %v", closeErr)
				}
			})

			m := Mirror{Source: srcSess, Destination: dstSess}
			if err = m.Init(ctx, false); err != nil {
				t.Fatalf("Mirror.Init: %v", err)
			}
			if err = m.Sync(ctx); err != nil {
				t.Fatalf("Mirror.Sync: %v", err)
			}

			if out, vErr := exec.CommandContext(ctx, svnadmin, "verify", "-q", goDst).CombinedOutput(); vErr != nil { //nolint:gosec // integration test invokes local svnadmin
				t.Fatalf("svnadmin verify go-dst: %v\n%s", vErr, out)
			}

			dumpCanonical := func(dir string) string {
				t.Helper()
				// Start at r1 because r0 carries differing svn:sync-from-uuid/UUID metadata per target repo.
				out, dErr := exec.CommandContext(ctx, svnadmin, "dump", "-q", "-r", "1:HEAD", "--incremental", dir).CombinedOutput() //nolint:gosec // integration test invokes local svnadmin
				if dErr != nil {
					t.Fatalf("svnadmin dump %s: %v\n%s", dir, dErr, out)
				}
				c, cErr := testutil.CanonicalizeDumpStream(out)
				if cErr != nil {
					t.Fatal(cErr)
				}
				return c
			}
			apCanon, goCanon := dumpCanonical(apDst), dumpCanonical(goDst)
			if apCanon != goCanon {
				t.Fatalf("svnsync mirror dumps diverged for %s:\n%s", fixture, testutil.DiffLines("apache svnsync", apCanon, "gosvnsync", goCanon))
			}
		})
	}
}
