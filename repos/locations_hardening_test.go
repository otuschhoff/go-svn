package repos

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otuschhoff/go-svn/mergeinfo"
	svnprops "github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/svn"
)

func TestInheritedPropsAndMergeinfoConformityAndPathGuards(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repo, err := Create(ctx, filepath.Join(t.TempDir(), "repo"), CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	txn, err := repo.BeginTxnForCommit(ctx, CommitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	root, err := txn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = root.ChangeNodeProp(ctx, "/", "root:prop", []byte("root-val")); err != nil {
		t.Fatal(err)
	}
	// Store a non-regular entry property directly in FSFS to verify GetInheritedProps strips it.
	if err = root.ChangeNodeProp(ctx, "/", "svn:entry:secret", []byte("internal")); err != nil {
		t.Fatal(err)
	}
	if err = root.MakeDir(ctx, "/hidden"); err != nil {
		t.Fatal(err)
	}
	if err = root.ChangeNodeProp(ctx, "/hidden", "hidden:prop", []byte("secret-val")); err != nil {
		t.Fatal(err)
	}
	if err = root.MakeDir(ctx, "/hidden/open"); err != nil {
		t.Fatal(err)
	}
	if err = root.ChangeNodeProp(ctx, "/hidden/open", svnprops.Mergeinfo, []byte("/branches/b:1\n")); err != nil {
		t.Fatal(err)
	}
	if err = root.MakeFile(ctx, "/hidden/open/file.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err = repo.CommitTxn(ctx, txn, CommitOptions{}); err != nil {
		t.Fatal(err)
	}

	// 1. Missing leaf under an existing directory must return ErrFSNotFound (matches Apache fs-wrap.c).
	if _, err = repo.GetInheritedProps(ctx, "/hidden/open/no-such-file.txt", 1); !errors.Is(err, svn.ErrFSNotFound) {
		t.Fatalf("GetInheritedProps(missing leaf) = %v, want ErrFSNotFound", err)
	}

	// 2. WithHistoryAuthz: unreadable intermediate directory (/hidden) is skipped,
	// non-regular svn:entry:* props are stripped, and unreadable target returns ErrAuthzUnreadable.
	restricted := repo.WithHistoryAuthz(func(_ context.Context, p string) (bool, error) {
		return p != "/hidden", nil
	})
	if _, err = restricted.GetInheritedProps(ctx, "/hidden", 1); !errors.Is(err, svn.ErrAuthzUnreadable) {
		t.Fatalf("GetInheritedProps(unreadable target) = %v, want ErrAuthzUnreadable", err)
	}
	iprops, err := restricted.GetInheritedProps(ctx, "/hidden/open/file.txt", 1)
	if err != nil {
		t.Fatalf("GetInheritedProps(readable leaf under unreadable parent) = %v", err)
	}
	if len(iprops) != 2 || iprops[0].Path != "" || iprops[1].Path != "hidden/open" {
		t.Fatalf("unexpected inherited prop ancestors: %+v", iprops)
	}
	if _, leaked := iprops[0].Props["svn:entry:secret"]; leaked {
		t.Fatalf("non-regular svn:entry:* property leaked in GetInheritedProps: %+v", iprops[0].Props)
	}

	// 3. GetMergeinfo under WithHistoryAuthz omits unreadable requested targets AND unreadable descendants.
	mi, err := restricted.GetMergeinfo(ctx, []string{"/hidden", "/hidden/open"}, 1, mergeinfo.InheritanceExplicit, false)
	if err != nil {
		t.Fatalf("GetMergeinfo(restricted) = %v", err)
	}
	if _, leaked := mi["/hidden"]; leaked {
		t.Fatalf("GetMergeinfo leaked unreadable target /hidden: %+v", mi)
	}
	if _, ok := mi["/hidden/open"]; !ok {
		t.Fatalf("GetMergeinfo omitted readable target /hidden/open: %+v", mi)
	}
	denyLeafMI := repo.WithHistoryAuthz(func(_ context.Context, p string) (bool, error) {
		return p != "/hidden/open", nil
	})
	descMI, err := denyLeafMI.GetMergeinfo(ctx, []string{"/"}, 1, mergeinfo.InheritanceExplicit, true)
	if err != nil {
		t.Fatalf("GetMergeinfo(descendants restricted) = %v", err)
	}
	if len(descMI) != 0 {
		t.Fatalf("GetMergeinfo(descendants=true) leaked unreadable descendant mergeinfo: %+v", descMI)
	}
	// Unlike GetInheritedProps, GetMergeinfo inherits ancestor svn:mergeinfo for a
	// readable target without authz-filtering intermediate ancestors.
	inheritedMI, err := denyLeafMI.GetMergeinfo(ctx, []string{"/hidden/open/file.txt"}, 1, mergeinfo.InheritanceInherited, false)
	if err != nil {
		t.Fatalf("GetMergeinfo(inherited from unreadable ancestor) = %v", err)
	}
	if got := inheritedMI["/hidden/open/file.txt"]; len(got["/branches/b/file.txt"]) == 0 {
		t.Fatalf("GetMergeinfo(InheritanceInherited) = %+v, want inherited /branches/b/file.txt range", inheritedMI)
	}

	// Unreadable descendant with malformed svn:mergeinfo must be skipped before
	// loading/parsing its properties, without hiding readable sibling descendants
	// under an unreadable parent directory.
	badTxn, err := repo.BeginTxnForCommit(ctx, CommitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	badRoot, err := badTxn.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = badRoot.MakeFile(ctx, "/hidden/bad-mi.txt"); err != nil {
		t.Fatal(err)
	}
	// Write malformed mergeinfo directly to FSFS (bypassing CommitEditor validation).
	if err = badRoot.ChangeNodeProp(ctx, "/hidden/bad-mi.txt", svnprops.Mergeinfo, []byte("not-valid-mergeinfo")); err != nil {
		t.Fatal(err)
	}
	if _, err = repo.CommitTxn(ctx, badTxn, CommitOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err = repo.GetMergeinfo(ctx, []string{"/"}, 2, mergeinfo.InheritanceExplicit, true); !errors.Is(err, svn.ErrMergeinfoParseError) {
		t.Fatalf("unrestricted GetMergeinfo(malformed descendant) = %v, want ErrMergeinfoParseError", err)
	}
	denyBadAndParent := repo.WithHistoryAuthz(func(_ context.Context, p string) (bool, error) {
		return p != "/hidden" && p != "/hidden/bad-mi.txt", nil
	})
	filteredDescMI, err := denyBadAndParent.GetMergeinfo(ctx, []string{"/"}, 2, mergeinfo.InheritanceExplicit, true)
	if err != nil {
		t.Fatalf("restricted GetMergeinfo(unreadable malformed descendant) = %v, want nil", err)
	}
	if _, ok := filteredDescMI["hidden/open"]; !ok {
		t.Fatalf("restricted GetMergeinfo omitted readable descendant hidden/open: %+v", filteredDescMI)
	}
	if _, leaked := filteredDescMI["hidden/bad-mi.txt"]; leaked {
		t.Fatalf("restricted GetMergeinfo leaked unreadable descendant: %+v", filteredDescMI)
	}

	// 4. NUL bytes and "../" backpaths are rejected consistently with ErrFSPathSyntax.
	revRoot, _, err := repo.Root(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"../escape", "a/../b", "bad\x00path"} {
		if _, err = repo.GetInheritedProps(ctx, bad, 1); !errors.Is(err, svn.ErrFSPathSyntax) {
			t.Errorf("GetInheritedProps(%q) = %v, want ErrFSPathSyntax", bad, err)
		}
		if _, err = repo.GetMergeinfo(ctx, []string{bad}, 1, mergeinfo.InheritanceExplicit, false); !errors.Is(err, svn.ErrFSPathSyntax) {
			t.Errorf("GetMergeinfo(%q) = %v, want ErrFSPathSyntax", bad, err)
		}
		if _, err = repo.MergeinfoChanges(ctx, 1, []string{bad}); !errors.Is(err, svn.ErrFSPathSyntax) {
			t.Errorf("MergeinfoChanges(%q) = %v, want ErrFSPathSyntax", bad, err)
		}
		if _, err = repo.GetLocations(ctx, bad, 1, []svn.Revnum{1}); !errors.Is(err, svn.ErrFSPathSyntax) {
			t.Errorf("GetLocations(%q) = %v, want ErrFSPathSyntax", bad, err)
		}
		if err = repo.GetLocationSegments(ctx, bad, 1, 1, 0, nil); !errors.Is(err, svn.ErrFSPathSyntax) {
			t.Errorf("GetLocationSegments(%q) = %v, want ErrFSPathSyntax", bad, err)
		}
		if _, err = repo.GetDeletedRev(ctx, bad, 0, 1); !errors.Is(err, svn.ErrFSPathSyntax) {
			t.Errorf("GetDeletedRev(%q) = %v, want ErrFSPathSyntax", bad, err)
		}
		if _, err = repo.Dirent(ctx, revRoot, bad, svn.DirentAll); !errors.Is(err, svn.ErrFSPathSyntax) {
			t.Errorf("Dirent(%q) = %v, want ErrFSPathSyntax", bad, err)
		}
		if _, err = ReadFile(ctx, revRoot, bad); !errors.Is(err, svn.ErrFSPathSyntax) {
			t.Errorf("ReadFile(%q) = %v, want ErrFSPathSyntax", bad, err)
		}
		if err = CopyFile(ctx, revRoot, bad, &bytes.Buffer{}); !errors.Is(err, svn.ErrFSPathSyntax) {
			t.Errorf("CopyFile(%q) = %v, want ErrFSPathSyntax", bad, err)
		}
	}

	// Empty-string edge cases remain valid root references.
	if ip, ipErr := repo.GetInheritedProps(ctx, strings.TrimSpace(""), 1); ipErr != nil || len(ip) != 0 {
		t.Fatalf("GetInheritedProps(\"\") = (%v, %v), want ([], nil)", ip, ipErr)
	}

	// 5. Cross-check missing-leaf behavior against Apache svn CLI when installed.
	if svnBin, lookErr := exec.LookPath("svn"); lookErr == nil {
		cmd := exec.CommandContext(ctx, svnBin, "propget", "--show-inherited-props", "root:prop", repo.URL()+"/hidden/open/no-such-file.txt@1") //nolint:gosec // local svn CLI conformity check against t.TempDir() repository
		out, runErr := cmd.CombinedOutput()
		if runErr == nil || !bytes.Contains(out, []byte("E150000")) && !bytes.Contains(out, []byte("E200009")) && !bytes.Contains(out, []byte("E160013")) {
			t.Fatalf("Apache svn propget --show-inherited-props on missing leaf = (%v, %s), want non-zero missing-target error", runErr, out)
		}
	}
}
