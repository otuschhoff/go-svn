package repos

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/mergeinfo"
	svnprops "github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

func TestDatedRevisionAuthzIsolationAndMissingDateConformity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repo, err := Create(ctx, filepath.Join(t.TempDir(), "dated-repo"), CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	// Set deterministic monotonic svn:date stamps on r0, r1 (/secret), and r2 (/public).
	t0 := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	t1 := time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)
	t2 := time.Date(2024, 1, 3, 0, 0, 0, 0, time.UTC)
	if err = repo.fs.ChangeRevisionProp(ctx, 0, svnprops.Date, []byte(svn.FormatDate(t0)), nil, true); err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct {
		dir   string
		stamp time.Time
	}{
		{"/secret", t1},
		{"/public", t2},
	} {
		txn, bErr := repo.BeginTxnForCommit(ctx, CommitOptions{})
		if bErr != nil {
			t.Fatal(bErr)
		}
		root, rErr := txn.Root(ctx)
		if rErr != nil {
			t.Fatal(rErr)
		}
		if err = root.MakeDir(ctx, item.dir); err != nil {
			t.Fatal(err)
		}
		info, cErr := repo.CommitTxn(ctx, txn, CommitOptions{})
		if cErr != nil {
			t.Fatal(cErr)
		}
		if err = repo.fs.ChangeRevisionProp(ctx, info.Revision, svnprops.Date, []byte(svn.FormatDate(item.stamp)), nil, true); err != nil {
			t.Fatal(err)
		}
	}

	// Restrict /secret so r1 has noAccess in RevisionProps. DatedRevision must
	// still read fs svn:date directly without treating r1 as year 0001.
	restricted := repo.WithHistoryAuthz(func(_ context.Context, p string) (bool, error) {
		return p != "/secret", nil
	})
	gotBeforeR1, err := restricted.DatedRevision(ctx, t0.Add(12*time.Hour))
	if err != nil || gotBeforeR1 != 0 {
		t.Fatalf("DatedRevision(between r0 and unreadable r1) = (%d, %v), want (0, nil)", gotBeforeR1, err)
	}
	gotAtR1, err := restricted.DatedRevision(ctx, t1.Add(time.Hour))
	if err != nil || gotAtR1 != 1 {
		t.Fatalf("DatedRevision(between unreadable r1 and r2) = (%d, %v), want (1, nil)", gotAtR1, err)
	}

	// Exact match stops immediately (Apache rev_hunt.c): with r0/r1 valid and r2
	// malformed, querying r1's exact timestamp returns r1 without probing r2.
	if err = repo.fs.ChangeRevisionProp(ctx, 2, svnprops.Date, []byte("not-a-date"), nil, true); err != nil {
		t.Fatal(err)
	}
	gotExactR1, err := repo.DatedRevision(ctx, t1)
	if err != nil || gotExactR1 != 1 {
		t.Fatalf("DatedRevision(exact t1 with malformed r2) = (%d, %v), want (1, nil)", gotExactR1, err)
	}
	svnBin, lookErr := exec.LookPath("svn")
	if lookErr == nil {
		out, runErr := exec.CommandContext(ctx, svnBin, "log", "-q", "-r", "{2024-01-02T00:00:00Z}", repo.URL()).CombinedOutput() //nolint:gosec // local svn CLI conformity check in t.TempDir()
		if runErr != nil || !bytes.Contains(out, []byte("r1 |")) {
			t.Fatalf("Apache svn log exact match with malformed r2 = (%v, %s), want r1", runErr, out)
		}
	}
	// Conversely, a non-exact search after r1 probes r2 and intentionally fails
	// with ErrBadDate (E125003), matching Apache svn_repos_dated_revision.
	_, err = repo.DatedRevision(ctx, t1.Add(12*time.Hour))
	if code, ok := svn.ErrorCode(err); !ok || code != svn.ErrBadDate {
		t.Fatalf("DatedRevision(non-exact t1+12h with malformed r2) = %v (code=%v ok=%v), want ErrBadDate", err, code, ok)
	}
	if lookErr == nil {
		out, runErr := exec.CommandContext(ctx, svnBin, "log", "-q", "-r", "{2024-01-02T12:00:00Z}", repo.URL()).CombinedOutput() //nolint:gosec // local svn CLI conformity check in t.TempDir()
		if runErr == nil || !bytes.Contains(out, []byte("E125003")) {
			t.Fatalf("Apache svn log non-exact with malformed r2 = (%v, %s), want E125003", runErr, out)
		}
	}
	if err = repo.fs.ChangeRevisionProp(ctx, 2, svnprops.Date, []byte(svn.FormatDate(t2)), nil, true); err != nil {
		t.Fatal(err)
	}

	// Missing svn:date on a probed revision returns ErrFSGeneral (Apache E160000).
	if err = repo.fs.ChangeRevisionProp(ctx, 1, svnprops.Date, nil, nil, true); err != nil {
		t.Fatal(err)
	}
	_, err = repo.DatedRevision(ctx, t1)
	if code, ok := svn.ErrorCode(err); !ok || code != svn.ErrFSGeneral {
		t.Fatalf("DatedRevision(missing svn:date) = %v (code=%v ok=%v), want ErrFSGeneral", err, code, ok)
	}
	if lookErr == nil {
		out, runErr := exec.CommandContext(ctx, svnBin, "log", "-r", "{2024-01-02T00:00:00Z}", repo.URL()).CombinedOutput() //nolint:gosec // local svn CLI conformity check in t.TempDir()
		if runErr == nil || !bytes.Contains(out, []byte("E160000")) {
			t.Fatalf("Apache svn log on missing svn:date = (%v, %s), want E160000", runErr, out)
		}
	}

	// Present empty or malformed svn:date propagates ErrBadDate (Apache E125003) directly.
	for _, badDate := range []string{"", "not-a-date"} {
		if err = repo.fs.ChangeRevisionProp(ctx, 1, svnprops.Date, []byte(badDate), nil, true); err != nil {
			t.Fatal(err)
		}
		_, err = repo.DatedRevision(ctx, t1)
		if code, ok := svn.ErrorCode(err); !ok || code != svn.ErrBadDate {
			t.Fatalf("DatedRevision(svn:date=%q) = %v (code=%v ok=%v), want ErrBadDate", badDate, err, code, ok)
		}
	}
	if lookErr == nil {
		out, runErr := exec.CommandContext(ctx, svnBin, "log", "-r", "{2024-01-02T00:00:00Z}", repo.URL()).CombinedOutput() //nolint:gosec // local svn CLI conformity check in t.TempDir()
		if runErr == nil || !bytes.Contains(out, []byte("E125003")) {
			t.Fatalf("Apache svn log on malformed svn:date = (%v, %s), want E125003", runErr, out)
		}
	}
}

func TestMergeinfoChangesHEADAndAuthzAndLogPathValidation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repo, err := Create(ctx, filepath.Join(t.TempDir(), "mi-repo"), CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	// 1. MergeinfoChanges on InvalidRevnum (HEAD) when HEAD == 0 returns empty map cleanly.
	mi0, err := repo.MergeinfoChanges(ctx, svn.InvalidRevnum, []string{"/"})
	if err != nil || len(mi0) != 0 {
		t.Fatalf("MergeinfoChanges(HEAD=0) = (%v, %v), want (empty, nil)", mi0, err)
	}

	// Create /trunk and /secret in r1, then add svn:mergeinfo to both in r2.
	txn1, err := repo.BeginTxnForCommit(ctx, CommitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	r1, err := txn1.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r1.MakeDir(ctx, "/trunk"); err != nil {
		t.Fatal(err)
	}
	if err = r1.MakeDir(ctx, "/secret"); err != nil {
		t.Fatal(err)
	}
	if _, err = repo.CommitTxn(ctx, txn1, CommitOptions{}); err != nil {
		t.Fatal(err)
	}

	txn2, err := repo.BeginTxnForCommit(ctx, CommitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	r2, err := txn2.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r2.ChangeNodeProp(ctx, "/trunk", svnprops.Mergeinfo, []byte("/branches/pub:1\n")); err != nil {
		t.Fatal(err)
	}
	if err = r2.ChangeNodeProp(ctx, "/secret", svnprops.Mergeinfo, []byte("/branches/sec:1\n")); err != nil {
		t.Fatal(err)
	}
	if _, err = repo.CommitTxn(ctx, txn2, CommitOptions{}); err != nil {
		t.Fatal(err)
	}

	// 2. MergeinfoChanges(InvalidRevnum) resolves HEAD (r2) against r1 and omits unreadable targets.
	restricted := repo.WithHistoryAuthz(func(_ context.Context, p string) (bool, error) {
		return p != "/secret", nil
	})
	changesHEAD, err := restricted.MergeinfoChanges(ctx, svn.InvalidRevnum, []string{"/trunk", "/secret"})
	if err != nil {
		t.Fatalf("MergeinfoChanges(HEAD=2) = %v", err)
	}
	if _, ok := changesHEAD["/branches/pub"]; !ok {
		t.Fatalf("MergeinfoChanges(HEAD=2) missed /branches/pub: %+v", changesHEAD)
	}
	if _, leaked := changesHEAD["/branches/sec"]; leaked {
		t.Fatalf("MergeinfoChanges(HEAD=2) leaked unreadable /secret mergeinfo: %+v", changesHEAD)
	}

	// 3. Log rejects ".." backpaths and NUL bytes with ErrFSPathSyntax before calling authz/history.
	for _, bad := range []string{"../secret", "trunk/../secret", "bad\x00path"} {
		err = restricted.Log(ctx, ra.LogOptions{Paths: []string{bad}}, func(*svn.LogEntry) error { return nil })
		if !errors.Is(err, svn.ErrFSPathSyntax) {
			t.Fatalf("Log(%q) = %v, want ErrFSPathSyntax", bad, err)
		}
	}

	// 4. Deep GetInheritedProps and GetMergeinfo (Inherited & NearestAncestor) preserve
	// exact relative ancestor paths while walking canonical /-prefixed fspaths, and
	// ascending/descending multi-path Log preserves distinct revisions without aliasing.
	txn3, err := repo.BeginTxnForCommit(ctx, CommitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	r3, err := txn3.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r3.ChangeNodeProp(ctx, "/", "org:root", []byte("rval")); err != nil {
		t.Fatal(err)
	}
	if err = r3.ChangeNodeProp(ctx, "/trunk", "org:trunk", []byte("tval")); err != nil {
		t.Fatal(err)
	}
	if err = r3.MakeDir(ctx, "/trunk/pkg"); err != nil {
		t.Fatal(err)
	}
	if err = r3.MakeFile(ctx, "/trunk/pkg/main.go"); err != nil {
		t.Fatal(err)
	}
	if _, err = repo.CommitTxn(ctx, txn3, CommitOptions{}); err != nil {
		t.Fatal(err)
	}

	iprops, err := restricted.GetInheritedProps(ctx, "trunk/pkg/main.go", 3)
	if err != nil || len(iprops) != 2 || iprops[0].Path != "" || iprops[1].Path != "trunk" {
		t.Fatalf("GetInheritedProps(trunk/pkg/main.go) = (%+v, %v), want ['', 'trunk']", iprops, err)
	}
	miNear, err := restricted.GetMergeinfo(ctx, []string{"trunk/pkg/main.go"}, 3, mergeinfo.InheritanceNearestAncestor, false)
	if err != nil || len(miNear["trunk/pkg/main.go"]["/branches/pub/pkg/main.go"]) != 1 {
		t.Fatalf("GetMergeinfo(NearestAncestor) = (%+v, %v)", miNear, err)
	}

	var ascRevs, descRevs []svn.Revnum
	if err = restricted.Log(ctx, ra.LogOptions{Paths: []string{"trunk", "trunk/pkg/main.go"}, Start: 1, End: 3, Limit: 2}, func(e *svn.LogEntry) error {
		ascRevs = append(ascRevs, e.Revision)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err = restricted.Log(ctx, ra.LogOptions{Paths: []string{"trunk", "trunk/pkg/main.go"}, Start: 3, End: 1, Limit: 2}, func(e *svn.LogEntry) error {
		descRevs = append(descRevs, e.Revision)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(ascRevs) != 2 || ascRevs[0] != 1 || ascRevs[1] != 2 || len(descRevs) != 2 || descRevs[0] != 3 || descRevs[1] != 2 {
		t.Fatalf("Log revs asc=%v desc=%v", ascRevs, descRevs)
	}
}

func TestReportKeysSmallMapStackScratchAlloc(t *testing.T) {
	// reportKeys with 2..16 entries uses stack bucket scratch (1 heap alloc for result slice only).
	smallMap := map[string]int{"a": 1, "b": 2, "c": 3, "d": 4}
	allocs := testing.AllocsPerRun(50, func() {
		keys := reportKeys(smallMap)
		if len(keys) != 4 {
			t.Fatalf("len(keys) = %d", len(keys))
		}
	})
	if allocs != 1 {
		t.Fatalf("reportKeys(4 entries) allocs/op = %v, want 1", allocs)
	}
}

func TestLogAscendingIncludeMergedPreservesCopiedTargetPaths(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	repo, err := Create(ctx, filepath.Join(t.TempDir(), "log-asc-merged"), CreateOptions{Format: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	// r1: create /trunk and /feature.
	txn1, err := repo.BeginTxnForCommit(ctx, CommitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	r1, err := txn1.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r1.MakeDir(ctx, "/trunk"); err != nil {
		t.Fatal(err)
	}
	if err = r1.MakeDir(ctx, "/feature"); err != nil {
		t.Fatal(err)
	}
	if _, err = repo.CommitTxn(ctx, txn1, CommitOptions{}); err != nil {
		t.Fatal(err)
	}

	// r2: add /feature/f.txt.
	txn2, err := repo.BeginTxnForCommit(ctx, CommitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	r2, err := txn2.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r2.MakeFile(ctx, "/feature/f.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err = repo.CommitTxn(ctx, txn2, CommitOptions{}); err != nil {
		t.Fatal(err)
	}

	// r3: copy /trunk@1 -> /branch so historical log targets shift from /branch to /trunk.
	txn3, err := repo.BeginTxnForCommit(ctx, CommitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	r3, err := txn3.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r3.Copy(ctx, 1, "/trunk", "/branch"); err != nil {
		t.Fatal(err)
	}
	if _, err = repo.CommitTxn(ctx, txn3, CommitOptions{}); err != nil {
		t.Fatal(err)
	}

	// r4: record merge of /feature:2 onto /branch (not /trunk).
	txn4, err := repo.BeginTxnForCommit(ctx, CommitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	r4, err := txn4.Root(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = r4.MakeFile(ctx, "/branch/f.txt"); err != nil {
		t.Fatal(err)
	}
	if err = r4.ChangeNodeProp(ctx, "/branch", "svn:mergeinfo", []byte("/feature:2\n")); err != nil {
		t.Fatal(err)
	}
	if _, err = repo.CommitTxn(ctx, txn4, CommitOptions{}); err != nil {
		t.Fatal(err)
	}

	// Ascending Log with IncludeMerged buffers descending logHistory steps before
	// calling sendLog. Without cloning targetScratch per buffered step, step r4's
	// buffered target ["/branch"] would be overwritten by earlier step r1's ["/trunk"],
	// dropping r4's merged child r2.
	type logRec struct {
		rev         svn.Revnum
		hasChildren bool
	}
	var got []logRec
	if err = repo.Log(ctx, ra.LogOptions{
		Paths:         []string{"branch"},
		Start:         1,
		End:           4,
		IncludeMerged: true,
	}, func(e *svn.LogEntry) error {
		got = append(got, logRec{rev: e.Revision, hasChildren: e.HasChildren})
		return nil
	}); err != nil {
		t.Fatalf("Log(ascending IncludeMerged): %v", err)
	}

	want := []logRec{
		{rev: 1, hasChildren: false},
		{rev: 3, hasChildren: false},
		{rev: 4, hasChildren: true},
		{rev: 2, hasChildren: false},
		{rev: svn.InvalidRevnum, hasChildren: false},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("Log(ascending IncludeMerged) = %+v, want %+v", got, want)
	}
}
