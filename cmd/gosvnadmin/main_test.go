package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/internal/buildinfo"
	"github.com/otuschhoff/go-svn/internal/testutil"
	svnprops "github.com/otuschhoff/go-svn/props"
	"github.com/otuschhoff/go-svn/repos"
)

func execCLI(t *testing.T, stdin string, args ...string) (int, string, string) {
	t.Helper()
	var outBuf, errBuf bytes.Buffer
	code := run(t.Context(), args, strings.NewReader(stdin), &outBuf, &errBuf)
	return code, outBuf.String(), errBuf.String()
}

func commitTestFile(t *testing.T, repoPath, relPath, content, logMsg string) {
	t.Helper()
	ctx := t.Context()
	repo, err := repos.Open(ctx, repoPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = repo.Close() }()

	ed, err := repo.GetCommitEditor(ctx, repos.CommitOptions{
		Properties: map[string][]byte{svnprops.Log: []byte(logMsg)},
	})
	if err != nil {
		t.Fatal(err)
	}
	youngest, err := repo.Youngest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rootDir, err := ed.OpenRoot(ctx, youngest)
	if err != nil {
		t.Fatal(err)
	}
	fEd, err := rootDir.AddFile(ctx, strings.TrimPrefix(relPath, "/"), nil)
	if err != nil {
		t.Fatal(err)
	}
	win, err := fEd.ApplyTextDelta(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = win.Close(); err != nil {
		t.Fatal(err)
	}
	if err = fEd.Close(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err = rootDir.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err = ed.CloseEdit(ctx); err != nil {
		t.Fatal(err)
	}
	_ = content
}

func TestVersionAndHelpSubcommands(t *testing.T) {
	t.Parallel()

	code, out, errOut := execCLI(t, "", "--version")
	if code != 0 || errOut != "" || !strings.Contains(out, buildinfo.String()) || !strings.Contains(out, "* fs_fs") {
		t.Fatalf("--version = (%d, %q, %q)", code, out, errOut)
	}
	code, out, errOut = execCLI(t, "", "--version", "-q")
	if code != 0 || errOut != "" || out != buildinfo.String()+"\n" {
		t.Fatalf("--version -q = (%d, %q, %q)", code, out, errOut)
	}
	code, _, errOut = execCLI(t, "", "info", "--version")
	if code == 0 || !strings.Contains(errOut, "E205000") {
		t.Fatalf("info --version = (%d, %q), want E205000", code, errOut)
	}

	for _, alias := range []string{"help", "?", "h"} {
		code, out, errOut = execCLI(t, "", alias)
		if code != 0 || errOut != "" || !strings.Contains(out, "Available subcommands:") {
			t.Fatalf("%s = (%d, %q, %q)", alias, code, out, errOut)
		}
	}

	allTopics := []string{
		"help", "create", "pack", "verify", "lstxns", "rmtxns",
		"hotcopy", "dump", "load", "setuuid", "lslocks", "rmlocks",
		"setrevprop", "delrevprop", "info",
	}
	code, out, errOut = execCLI(t, "", append([]string{"help"}, allTopics...)...)
	if code != 0 || errOut != "" || !strings.Contains(out, "hotcopy: usage:") || !strings.Contains(out, "verify: usage:") {
		t.Fatalf("help all topics = (%d, %q)", code, errOut)
	}
	code, _, errOut = execCLI(t, "", "help", "no-such-cmd")
	if code == 0 || !strings.Contains(errOut, "E205000") {
		t.Fatalf("help unknown = (%d, %q)", code, errOut)
	}
	code, _, errOut = execCLI(t, "")
	if code == 0 || !strings.Contains(errOut, "help") {
		t.Fatalf("no args = (%d, %q)", code, errOut)
	}
	code, _, errOut = execCLI(t, "", "bogus")
	if code == 0 || !strings.Contains(errOut, "E205000") {
		t.Fatalf("unknown subcommand = (%d, %q)", code, errOut)
	}
}

func TestCreateCompatibleVersionsPackVerifyAndInfo(t *testing.T) {
	t.Parallel()

	cases := []struct {
		flagArg    string
		wantFormat string
		wantCompat string
	}{
		{"1.3", "Filesystem Format: 1", "Compatible With Version: 1.0.0"},
		{"1.4", "Filesystem Format: 2", "Compatible With Version: 1.4.0"},
		{"1.5", "Filesystem Format: 3", "Compatible With Version: 1.5.0"},
		{"1.6", "Filesystem Format: 4", "Compatible With Version: 1.6.0"},
		{"1.8", "Filesystem Format: 6", "Compatible With Version: 1.8.0"},
		{"1.9", "Filesystem Format: 7", "Compatible With Version: 1.9.0"},
		{"1.15.0", "Filesystem Format: 8", "Compatible With Version: 1.10.0"},
	}
	for _, tc := range cases {
		repoDir := filepath.Join(t.TempDir(), "r-"+tc.flagArg)
		code, _, errOut := execCLI(t, "", "create", "--compatible-version", tc.flagArg, repoDir)
		if code != 0 {
			t.Fatalf("create --compatible-version %s failed: %s", tc.flagArg, errOut)
		}
		code, out, errOut := execCLI(t, "", "info", repoDir)
		if code != 0 || !strings.Contains(out, tc.wantFormat) || !strings.Contains(out, tc.wantCompat) {
			t.Fatalf("info(%s) = (%d, %q, %q)", tc.flagArg, code, out, errOut)
		}
	}

	// Unsupported fs-type and invalid compatible-version.
	if code, _, errOut := execCLI(t, "", "create", "--fs-type", "bdb", filepath.Join(t.TempDir(), "bdb")); code == 0 || !strings.Contains(errOut, "E160033") {
		t.Fatalf("create bdb = (%d, %q), want E160033", code, errOut)
	}
	if code, _, errOut := execCLI(t, "", "create", "--compatible-version", "2.0", filepath.Join(t.TempDir(), "v2")); code == 0 || !strings.Contains(errOut, "E205000") {
		t.Fatalf("create 2.0 = (%d, %q), want E205000", code, errOut)
	}

	// Create sharded=2 repository, commit 3 revisions, pack, and verify with -M, -r, --metadata-only, --skip-rep-cache.
	packRepoDir := filepath.Join(t.TempDir(), "packrepo")
	r, err := repos.Create(t.Context(), packRepoDir, repos.CreateOptions{Format: 8, ShardSize: 2})
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	commitTestFile(t, packRepoDir, "/f1", "1", "c1")
	commitTestFile(t, packRepoDir, "/f2", "2", "c2")
	commitTestFile(t, packRepoDir, "/f3", "3", "c3")

	code, out, errOut := execCLI(t, "", "pack", "-M32", packRepoDir)
	if code != 0 || errOut != "" || !strings.Contains(out, "Packing revisions in shard 0...done.") || !strings.Contains(out, "Packing revisions in shard 1...done.") {
		t.Fatalf("pack = (%d, %q, %q)", code, out, errOut)
	}

	code, out, errOut = execCLI(t, "", "verify", "-r1:HEAD", packRepoDir)
	if code != 0 || errOut != "" || strings.Contains(out, "Verified revision 0.") || !strings.Contains(out, "* Verified revision 1.\n* Verified revision 2.\n* Verified revision 3.\n") {
		t.Fatalf("verify -r1:HEAD = (%d, %q, %q)", code, out, errOut)
	}

	code, out, errOut = execCLI(t, "", "verify", "--metadata-only", "--skip-rep-cache", packRepoDir)
	if code != 0 || errOut != "" || !strings.Contains(out, "Verified metadata for revisions 0 to 3.") {
		t.Fatalf("verify --metadata-only = (%d, %q, %q)", code, out, errOut)
	}

	// Bad revision ranges on verify.
	if code, _, errOut = execCLI(t, "", "verify", "-r", "99", packRepoDir); code == 0 || !strings.Contains(errOut, "E205000") {
		t.Fatalf("verify -r 99 = (%d, %q), want E205000", code, errOut)
	}
	if code, _, errOut = execCLI(t, "", "verify", "-r", "3:1", packRepoDir); code == 0 || !strings.Contains(errOut, "E205000") {
		t.Fatalf("verify -r 3:1 = (%d, %q), want E205000", code, errOut)
	}
}

func TestTxnsLocksUUIDRevpropsDumpLoadAndHotcopyWorkflow(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repoDir := filepath.Join(t.TempDir(), "workflow")
	if code, _, errOut := execCLI(t, "", "create", repoDir); code != 0 {
		t.Fatalf("create: %s", errOut)
	}

	// Open t0 based at r0 BEFORE committing r1..r2, then open t2 based at r2.
	opened0, err := repos.Open(ctx, repoDir)
	if err != nil {
		t.Fatal(err)
	}
	t0, err := opened0.BeginTxnForCommit(ctx, repos.CommitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_ = opened0.Close()

	commitTestFile(t, repoDir, "/a.txt", "a", "r1")
	commitTestFile(t, repoDir, "/b.txt", "b", "r2")

	opened, err := repos.Open(ctx, repoDir)
	if err != nil {
		t.Fatal(err)
	}
	t2, err := opened.BeginTxnForCommit(ctx, repos.CommitOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = opened.WithUser("alice").Lock(ctx, "/a.txt", "", "alice", "line1\nline2", time.Time{}, false); err != nil {
		t.Fatal(err)
	}
	_ = opened.Close()

	// Incomplete/crashed modern txn "2-z.txn" must be excluded by "lstxns -r 0".
	repoRoot, err := os.OpenRoot(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	if err = repoRoot.MkdirAll(filepath.Join("db", "transactions", "2-z.txn"), 0o755); err != nil {
		_ = repoRoot.Close()
		t.Fatal(err)
	}
	_ = repoRoot.Close()

	code, out, _ := execCLI(t, "", "lstxns", "-r", "0", repoDir)
	if code != 0 || strings.TrimSpace(out) != t0.Name() {
		t.Fatalf("lstxns -r 0 = (%d, %q), want only %s", code, out, t0.Name())
	}

	// setrevprop / delrevprop on transaction via stdin ("-") and file.
	var errOut string
	if code, _, errOut = execCLI(t, "txn log msg", "setrevprop", repoDir, "-t"+t0.Name(), "svn:log", "-"); code != 0 {
		t.Fatalf("setrevprop -t: %s", errOut)
	}
	if code, _, errOut = execCLI(t, "", "delrevprop", repoDir, "-t", t0.Name(), "svn:log"); code != 0 {
		t.Fatalf("delrevprop -t: %s", errOut)
	}

	code, out, errOut = execCLI(t, "", "rmtxns", repoDir, t0.Name(), t2.Name(), "2-z")
	if code != 0 || !strings.Contains(out, "Transaction '"+t0.Name()+"' removed.") {
		t.Fatalf("rmtxns = (%d, %q, %q)", code, out, errOut)
	}
	if code, out, _ = execCLI(t, "", "lstxns", repoDir); code != 0 || strings.TrimSpace(out) != "" {
		t.Fatalf("lstxns after rmtxns = (%d, %q)", code, out)
	}

	// lslocks & rmlocks.
	code, out, errOut = execCLI(t, "", "lslocks", repoDir)
	if code != 0 || !strings.Contains(out, "Path: /a.txt") || !strings.Contains(out, "Comment (2 lines):") {
		t.Fatalf("lslocks = (%d, %q, %q)", code, out, errOut)
	}
	code, out, errOut = execCLI(t, "", "rmlocks", repoDir, "/missing.txt", "a.txt")
	if code != 0 || !strings.Contains(out, "Path '/missing.txt' isn't locked.") || !strings.Contains(out, "Removed lock on '/a.txt'.") {
		t.Fatalf("rmlocks = (%d, %q, %q)", code, out, errOut)
	}

	// setuuid explicit + auto, setrevprop / delrevprop on revision.
	const customUUID = "12345678-9abc-def0-1234-56789abcdef0"
	if code, _, errOut = execCLI(t, "", "setuuid", repoDir, customUUID); code != 0 {
		t.Fatalf("setuuid explicit: %s", errOut)
	}
	if code, out, _ = execCLI(t, "", "info", repoDir); code != 0 || !strings.Contains(out, "UUID: "+customUUID) {
		t.Fatalf("info after setuuid = %q", out)
	}
	if code, _, errOut = execCLI(t, "", "setuuid", repoDir, "bad-uuid"); code == 0 || !strings.Contains(errOut, "E125008") {
		t.Fatalf("setuuid bad = (%d, %q), want E125008", code, errOut)
	}

	propFile := filepath.Join(t.TempDir(), "prop.val")
	if err = os.WriteFile(propFile, []byte("custom-value"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut = execCLI(t, "", "setrevprop", repoDir, "-r", "1", "custom:key", propFile); code != 0 {
		t.Fatalf("setrevprop -r: %s", errOut)
	}
	if code, _, errOut = execCLI(t, "", "delrevprop", repoDir, "-r", "1", "custom:key"); code != 0 {
		t.Fatalf("delrevprop -r: %s", errOut)
	}
	if code, _, errOut = execCLI(t, "", "setrevprop", repoDir, "-r", "1", "-t", "0-1", "k", propFile); code == 0 || !strings.Contains(errOut, "E205002") {
		t.Fatalf("setrevprop -r and -t = (%d, %q), want E205002", code, errOut)
	}

	// dump -F --deltas & load -F --force-uuid + load -r HEAD rejection.
	dumpPath := filepath.Join(t.TempDir(), "repo.dump")
	code, out, errOut = execCLI(t, "", "dump", "--deltas", "-F"+dumpPath, repoDir)
	if code != 0 || out != "" || !strings.Contains(errOut, "* Dumped revision 2.") {
		t.Fatalf("dump -F = (%d, %q, %q)", code, out, errOut)
	}

	loadedDir := filepath.Join(t.TempDir(), "loaded")
	if code, _, errOut = execCLI(t, "", "create", loadedDir); code != 0 {
		t.Fatalf("create loaded: %s", errOut)
	}
	for _, nonNum := range []string{"HEAD", "0:HEAD"} {
		if code, _, errOut = execCLI(t, "", "load", "-r", nonNum, "-F", dumpPath, loadedDir); code == 0 || !strings.Contains(errOut, "E205000") {
			t.Fatalf("load -r %s = (%d, %q), want E205000", nonNum, code, errOut)
		}
	}
	if code, _, errOut = execCLI(t, "", "load", "--ignore-uuid", "--force-uuid", loadedDir); code == 0 || !strings.Contains(errOut, "E205002") {
		t.Fatalf("load --ignore-uuid --force-uuid = (%d, %q), want E205002", code, errOut)
	}
	code, out, errOut = execCLI(t, "", "load", "--force-uuid", "-F", dumpPath, loadedDir)
	if code != 0 || errOut != "" || !strings.Contains(out, "Committed revision 2 >>>") {
		t.Fatalf("load -F = (%d, %q, %q)", code, out, errOut)
	}

	// hotcopy fresh & --incremental.
	hcDir := filepath.Join(t.TempDir(), "hotcopy")
	if code, _, errOut = execCLI(t, "", "hotcopy", loadedDir, hcDir); code != 0 {
		t.Fatalf("hotcopy fresh: %s", errOut)
	}
	commitTestFile(t, loadedDir, "/c.txt", "c", "r3")
	if code, _, errOut = execCLI(t, "", "hotcopy", "--incremental", "-q", loadedDir, hcDir); code != 0 {
		t.Fatalf("hotcopy --incremental: %s", errOut)
	}
	if code, out, _ = execCLI(t, "", "info", hcDir); code != 0 || !strings.Contains(out, "Revisions: 3") || !strings.Contains(out, "UUID: "+customUUID) {
		t.Fatalf("hotcopy info = (%d, %q)", code, out)
	}

	// Seed an uncommitted txn and a lock on hcDir so lstxns and lslocks emit non-empty stdout.
	hcOpened, err := repos.Open(ctx, hcDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = hcOpened.BeginTxnForCommit(ctx, repos.CommitOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err = hcOpened.WithUser("alice").Lock(ctx, "/c.txt", "", "alice", "lk", time.Time{}, false); err != nil {
		t.Fatal(err)
	}
	_ = hcOpened.Close()

	// Failing stdout writer (e.g. ENOSPC on redirected output) must return exit code 1 across read commands,
	// and failing progress writers must abort dump (stderr) and load (stdout) at the first revision boundary.
	for _, subArgs := range [][]string{{"--version"}, {"help"}, {"info", hcDir}, {"lstxns", hcDir}, {"lslocks", hcDir}} {
		var errBuf bytes.Buffer
		rc := run(ctx, subArgs, strings.NewReader(""), failingStdoutWriter{}, &errBuf)
		if rc == 0 || errBuf.Len() == 0 {
			t.Fatalf("run(%v) with failing stdout = (rc=%d, stderr=%q), want non-zero exit", subArgs, rc, errBuf.String())
		}
	}
	var dumpOut bytes.Buffer
	if rc := run(ctx, []string{"dump", hcDir}, strings.NewReader(""), &dumpOut, failingStdoutWriter{}); rc == 0 {
		t.Fatal("expected dump with failing stderr progress writer to return non-zero exit")
	}
	stopLoadDir := filepath.Join(t.TempDir(), "stop-load")
	if code, _, errOut = execCLI(t, "", "create", stopLoadDir); code != 0 {
		t.Fatalf("create stopLoadDir: %s", errOut)
	}
	var loadErrBuf bytes.Buffer
	if rc := run(ctx, []string{"load", "-F", dumpPath, stopLoadDir}, strings.NewReader(""), failingStdoutWriter{}, &loadErrBuf); rc == 0 {
		t.Fatal("expected load with failing stdout progress writer to return non-zero exit")
	}
	if code, out, _ = execCLI(t, "", "info", stopLoadDir); code != 0 || !strings.Contains(out, "Revisions: 1\n") {
		t.Fatalf("expected load to stop after r1 on stdout write failure, got info:\n%s", out)
	}
}

type failingStdoutWriter struct{}

func (failingStdoutWriter) Write([]byte) (int, error) {
	return 0, os.ErrClosed
}

func TestDashPrefixedFlagValueNotRewritten(t *testing.T) {
	workDir := t.TempDir()
	t.Chdir(workDir)
	repoDir := filepath.Join(workDir, "repo")
	if code, _, errOut := execCLI(t, "", "create", repoDir); code != 0 {
		t.Fatalf("create: %s", errOut)
	}
	code, out, errOut := execCLI(t, "", "dump", "-q", "--file", "-report.dump", repoDir)
	if code != 0 || out != "" || errOut != "" {
		t.Fatalf("dump --file -report.dump = (%d, %q, %q)", code, out, errOut)
	}
	if _, err := os.Stat(filepath.Join(workDir, "-report.dump")); err != nil {
		t.Fatalf("expected literal -report.dump file: %v", err)
	}
}

func TestParityWithReferenceSvnadmin(t *testing.T) {
	t.Parallel()
	svnadminPath, err := exec.LookPath("svnadmin")
	if err != nil {
		t.Skip("Apache svnadmin is not installed")
	}

	ctx := t.Context()
	goRepo := filepath.Join(t.TempDir(), "go-repo")
	if code, _, errOut := execCLI(t, "", "create", "--compatible-version", "1.10", goRepo); code != 0 {
		t.Fatalf("gosvnadmin create: %s", errOut)
	}
	// Shrink shard size to 2 so packing is exercised on small history.
	goOSRoot, err := os.OpenRoot(goRepo)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = goOSRoot.Close() }()
	dbFmtRel := filepath.Join("db", "format")
	rawFmt, err := goOSRoot.ReadFile(dbFmtRel)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		_ = goOSRoot.Chmod(dbFmtRel, 0o666)
	}
	if err = goOSRoot.WriteFile(dbFmtRel, bytes.Replace(rawFmt, []byte("sharded 1000"), []byte("sharded 2"), 1), 0o444); err != nil {
		t.Fatal(err)
	}

	commitTestFile(t, goRepo, "/trunk.txt", "hello", "r1")
	commitTestFile(t, goRepo, "/branch.txt", "world", "r2")
	if code, _, errOut := execCLI(t, "", "pack", goRepo); code != 0 {
		t.Fatalf("gosvnadmin pack: %s", errOut)
	}

	hcRepo := filepath.Join(t.TempDir(), "go-hotcopy")
	if code, _, errOut := execCLI(t, "", "hotcopy", goRepo, hcRepo); code != 0 {
		t.Fatalf("gosvnadmin hotcopy: %s", errOut)
	}

	// Both packed goRepo and hotcopied hcRepo must pass reference svnadmin verify AND match svnadmin info line-for-line!
	for _, target := range []string{goRepo, hcRepo} {
		vCmd, cErr := testutil.SVNCommand(ctx, svnadminPath, "verify", target)
		if cErr != nil {
			t.Fatal(cErr)
		}
		if vOut, vErr := vCmd.CombinedOutput(); vErr != nil {
			t.Fatalf("reference svnadmin verify %s failed: %v\n%s", target, vErr, vOut)
		}

		iCmd, cErr := testutil.SVNCommand(ctx, svnadminPath, "info", target)
		if cErr != nil {
			t.Fatal(cErr)
		}
		apInfoBytes, iErr := iCmd.CombinedOutput()
		if iErr != nil {
			t.Fatalf("reference svnadmin info %s failed: %v\n%s", target, iErr, apInfoBytes)
		}
		code, goInfo, errOut := execCLI(t, "", "info", target)
		if code != 0 {
			t.Fatalf("gosvnadmin info %s failed: %s", target, errOut)
		}
		apNorm := strings.ReplaceAll(string(apInfoBytes), "\r\n", "\n")
		if goInfo != apNorm {
			t.Fatalf("info output diverged from Apache svnadmin:\n--- apache ---\n%s--- gosvnadmin ---\n%s", apNorm, goInfo)
		}
	}
}
