//go:build windows

package fsfs

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestWindowsDeniedTxnDirsSingleLinkReadsSucceedAndMultiLinkFailsClosed(t *testing.T) {
	ctx := t.Context()
	whoamiOut, err := exec.CommandContext(ctx, "whoami").Output()
	if err != nil {
		t.Skipf("whoami unavailable: %v", err)
	}
	principal := strings.TrimSpace(string(whoamiOut))
	if principal == "" {
		t.Skip("empty whoami principal")
	}

	repoDir := filepath.Join(t.TempDir(), "win-acl-repo")
	seedFS, err := Create(ctx, repoDir, CreateOptions{Format: 8})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	testutil.Close(t, seedFS)

	dbDir := filepath.Join(repoDir, "db")
	protoDir := filepath.Join(dbDir, "txn-protorevs")
	txnsDir := filepath.Join(dbDir, "transactions")

	// Deny directory-data/listing (RD) on private transaction directories while
	// keeping committed metadata and revision files readable.
	for _, dir := range []string{protoDir, txnsDir} {
		if out, cErr := exec.CommandContext(ctx, "icacls", dir, "/deny", principal+":(RD)").CombinedOutput(); cErr != nil { //nolint:gosec // test-controlled directory and whoami principal
			t.Skipf("icacls /deny on %s unsupported (%v): %s", dir, cErr, out)
		}
	}
	t.Cleanup(func() {
		for _, dir := range []string{protoDir, txnsDir} {
			_ = exec.CommandContext(context.Background(), "icacls", dir, "/remove:d", principal).Run() //nolint:gosec // cleanup ACL
		}
	})

	// Confirm directory listing is actually denied in this process; on elevated
	// processes holding SeBackupPrivilege only when explicitly enabled, os.ReadDir
	// uses normal traversal and fails with access denied.
	if _, rErr := os.ReadDir(protoDir); rErr == nil {
		t.Skip("current Windows token bypasses icacls RD deny on directory listing")
	}

	// 1. Single-link committed metadata and revision reads succeed without
	// enumerating denied txn-protorevs or transactions directories.
	cache := NewCache(DefaultCacheConfig())
	fsys, err := OpenWithCache(ctx, repoDir, cache)
	if err != nil {
		t.Fatalf("OpenWithCache with denied txn dirs: %v", err)
	}
	t.Cleanup(func() { testutil.Close(t, fsys) })

	youngest, err := fsys.YoungestRevision(ctx)
	if err != nil || youngest != 0 {
		t.Fatalf("YoungestRevision = (%d, %v), want (0, nil)", youngest, err)
	}
	for range 2 {
		root, rErr := fsys.RevisionRoot(ctx, 0)
		if rErr != nil {
			t.Fatalf("RevisionRoot(0) = %v, want nil", rErr)
		}
		entries, dErr := root.DirEntries(ctx, "/")
		if dErr != nil || len(entries) != 0 {
			t.Fatalf("DirEntries(/) = (%v, %v), want empty", entries, dErr)
		}
	}

	// 2. Alias-capable multi-link candidate (NumberOfLinks == 2) MUST attempt to
	// enumerate transaction directories and fail closed with ErrFSCorrupt when
	// listing is denied.
	curPath := filepath.Join(dbDir, "current")
	extraCurLink := filepath.Join(dbDir, "current-extra-link")
	if err = os.Link(curPath, extraCurLink); err != nil {
		t.Fatalf("Link(current -> current-extra-link): %v", err)
	}
	if _, err = fsys.YoungestRevision(ctx); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("YoungestRevision(multi-link current with denied txn dirs) = %v, want ErrFSCorrupt", err)
	}
	_ = os.Remove(extraCurLink)

	r0Path := filepath.Join(dbDir, "revs", "0", "0")
	extraRevLink := filepath.Join(dbDir, "r0-extra-link")
	if err = os.Link(r0Path, extraRevLink); err != nil {
		t.Fatalf("Link(r0 -> r0-extra-link): %v", err)
	}
	if _, err = fsys.RevisionRoot(ctx, 0); !errors.Is(err, svn.ErrFSCorrupt) {
		t.Fatalf("RevisionRoot(0, multi-link rev with denied txn dirs) = %v, want ErrFSCorrupt", err)
	}
	_ = os.Remove(extraRevLink)
}
