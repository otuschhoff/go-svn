package cmdlineharness

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPrepareSVNServeFixtureMatchesSvnserveautocheckLayout(t *testing.T) {
	t.Parallel()
	if _, err := PrepareSVNServeFixture("", t.TempDir()); err == nil {
		t.Fatal("expected empty workDir to fail")
	}
	if err := (*SVNServeFixture)(nil).ResetSharedAuthz(); err == nil {
		t.Fatal("expected nil SVNServeFixture.ResetSharedAuthz to fail")
	}
	if _, err := (*SVNServeFixture)(nil).GosvnserveArgs("127.0.0.1:13690", false, -1); err == nil {
		t.Fatal("expected nil SVNServeFixture.GosvnserveArgs to fail")
	}

	fix, err := PrepareSVNServeFixture(t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatalf("PrepareSVNServeFixture: %v", err)
	}
	// Dirty shared authz and verify ResetSharedAuthz restores permissive rules.
	if err = os.WriteFile(fix.SharedAuthzPath, []byte("[/]\n* =\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = fix.ResetSharedAuthz(); err != nil {
		t.Fatal(err)
	}
	authzRaw, err := os.ReadFile(fix.SharedAuthzPath)
	if err != nil || string(authzRaw) != defaultAuthzRules {
		t.Fatalf("ResetSharedAuthz = (%q, %v), want %q", authzRaw, err, defaultAuthzRules)
	}

	args, err := fix.GosvnserveArgs("127.0.0.1:13690", true, 0)
	if err != nil {
		t.Fatalf("GosvnserveArgs: %v", err)
	}
	for _, want := range []string{"-d", "--foreground", "-T", "-c", "0", "--pid-file", fix.PIDPath, "--log-file", fix.LogPath} {
		if !slices.Contains(args, want) {
			t.Errorf("GosvnserveArgs missing %q: %v", want, args)
		}
	}
	if _, err = fix.GosvnserveArgs("bad-addr", false, -1); err == nil {
		t.Fatal("expected bad listen address error")
	}
	if _, err = fix.GosvnserveArgs("127.0.0.1:13690", false, 10); err == nil {
		t.Fatal("expected out-of-range compression error")
	}
}

func TestPrepareHTTPDFixtureMatchesDavautocheckLayout(t *testing.T) {
	t.Parallel()
	if _, err := PrepareHTTPDFixture("", t.TempDir()); err == nil {
		t.Fatal("expected empty workDir to fail")
	}
	if err := (*HTTPDFixture)(nil).ResetSharedAuthz(); err == nil {
		t.Fatal("expected nil ResetSharedAuthz to fail")
	}

	workDir := t.TempDir()
	cmdlineDir := t.TempDir()
	fix, err := PrepareHTTPDFixture(workDir, cmdlineDir)
	if err != nil {
		t.Fatalf("PrepareHTTPDFixture: %v", err)
	}

	// Verify all 5 davautocheck.sh users exist in passwd as bcrypt ($2a$) hashes.
	passwdRaw, err := os.ReadFile(fix.PasswdPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, wantUser := range []string{"jrandom:$2a$", "jconstant:$2a$", "__dumpster__:$2a$", "JRANDOM:$2a$", "JCONSTANT:$2a$"} {
		if !strings.Contains(string(passwdRaw), wantUser) {
			t.Errorf("passwd missing %q:\n%s", wantUser, passwdRaw)
		}
	}

	// Verify groups and shared authz file.
	groupsRaw, err := os.ReadFile(fix.GroupsPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(groupsRaw) != "random: jrandom\nconstant: jconstant\n" {
		t.Fatalf("unexpected groups content: %q", groupsRaw)
	}

	// Dirty shared authz and verify ResetSharedAuthz restores default rules.
	if err = os.Remove(fix.SharedAuthzPath); err != nil {
		t.Fatal(err)
	}
	if err = fix.ResetSharedAuthz(); err != nil {
		t.Fatal(err)
	}
	authzRaw, err := os.ReadFile(fix.SharedAuthzPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(authzRaw) != defaultAuthzRules {
		t.Fatalf("ResetSharedAuthz wrote %q, want %q", authzRaw, defaultAuthzRules)
	}

	// Verify 12 locations + 2 redirects in locations.json.
	locRaw, err := os.ReadFile(fix.LocationsCfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var parsed jsonConfig
	dec := json.NewDecoder(bytes.NewReader(locRaw))
	dec.DisallowUnknownFields()
	if err = dec.Decode(&parsed); err != nil {
		t.Fatalf("decode locations.json: %v", err)
	}
	if len(parsed.Locations) != 12 || len(parsed.Redirects) != 2 {
		t.Fatalf("locations=%d redirects=%d, want 12 and 2", len(parsed.Locations), len(parsed.Redirects))
	}

	args := fix.GosvnHTTPDArgs("127.0.0.1:18080", true)
	for _, want := range []string{"--require-user", "--disable-v2=true", "--locations", "--authz-file"} {
		if !slices.Contains(args, want) {
			t.Errorf("GosvnHTTPDArgs missing %q: %v", want, args)
		}
	}
}

func TestSuiteClassificationBuildArgsAndParsing(t *testing.T) {
	t.Parallel()
	if got := ParseSuites(" basic_tests.py, dav_tests.py\n./basic_tests.py  mod_authz_svn_tests.py "); !slices.Equal(got, []string{"basic_tests.py", "dav_tests.py", "mod_authz_svn_tests.py"}) {
		t.Fatalf("ParseSuites = %v", got)
	}

	if len(DefaultHTTPDSuites()) != 50 || len(DefaultSVNServeSuites()) != 46 || len(LocalOnlyUpstreamSuites()) != 12 {
		t.Fatalf("unexpected suite counts: httpd=%d svnserve=%d local=%d (want 50, 46, 12)",
			len(DefaultHTTPDSuites()), len(DefaultSVNServeSuites()), len(LocalOnlyUpstreamSuites()))
	}
	for _, wantSvnserve := range []string{
		"lock_tests.py",
		"merge_tests.py",
		"relocate_tests.py",
		"store_pristine_tests.py",
		"merge_tree_conflict_tests.py",
		"patch_tests.py",
	} {
		if !slices.Contains(DefaultSVNServeSuites(), wantSvnserve) {
			t.Errorf("DefaultSVNServeSuites missing %q", wantSvnserve)
		}
	}
	for _, s := range DefaultSVNServeSuites() {
		if IsDAVOnlySuite(s) {
			t.Errorf("DefaultSVNServeSuites unexpectedly contains DAV-only suite %q", s)
		}
	}
	for _, davSuite := range []string{"dav_tests.py", "mod_dav_svn_tests.py", "mod_authz_svn_tests.py", "redirect_tests.py"} {
		if !IsDAVOnlySuite(davSuite) {
			t.Errorf("IsDAVOnlySuite(%q) = false, want true", davSuite)
		}
	}
	if IsDAVOnlySuite("relocate_tests.py") {
		t.Error("IsDAVOnlySuite(\"relocate_tests.py\") = true, want false (relocate_tests.py applies to svn:// as well)")
	}

	httpSerialArgs := BuildSuiteArgs("mod_authz_svn_tests.py", "http://127.0.0.1:18080", "/usr/bin", "")
	if !slices.Contains(httpSerialArgs, "--parallel-instances=0") || !slices.Contains(httpSerialArgs, "--httpd-version=2.4.62") {
		t.Fatalf("unexpected HTTP serial suite args: %v", httpSerialArgs)
	}
	svnParallelArgs := BuildSuiteArgs("basic_tests.py", "svn://127.0.0.1:13690", "/usr/bin", "2.4.62")
	if !slices.Contains(svnParallelArgs, "--parallel") {
		t.Fatalf("expected --parallel for basic_tests.py: %v", svnParallelArgs)
	}
	for _, a := range svnParallelArgs {
		if strings.HasPrefix(a, "--httpd-version=") {
			t.Fatalf("svn:// args unexpectedly included %q", a)
		}
	}
}

func TestParseSuiteOutputAndSummaries(t *testing.T) {
	t.Parallel()
	sampleOut := strings.Join([]string{
		"PASS:  mod_authz_svn_tests.py 1: test anonymous access",
		"PASS:  mod_authz_svn_tests.py 2: test mixed anonymous and authenticated access",
		"XFAIL: mod_authz_svn_tests.py 3: test mixed with noauthwhenanon directive",
		"SKIP:  mod_authz_svn_tests.py 4: skipped case",
	}, "\n")
	m1 := ParseSuiteOutput("mod_authz_svn_tests.py", sampleOut, 0, 2*time.Second)
	if !m1.OK() || !m1.Serial || m1.Pass != 2 || m1.XFail != 1 || m1.Skip != 1 || m1.TotalTests() != 4 {
		t.Fatalf("unexpected parsed metric: %+v", m1)
	}
	if m1.AvgTestTime != 500*time.Millisecond || m1.TestsPerSec < 1.99 || m1.TestsPerSec > 2.01 {
		t.Fatalf("unexpected timing stats: avg=%s rate=%v", m1.AvgTestTime, m1.TestsPerSec)
	}

	mSkip := SuiteRunMetric{Suite: "dav_tests.py", Skipped: true}
	mFail := ParseSuiteOutput("basic_tests.py", "PASS: basic_tests.py 1: ok\nXPASS: basic_tests.py 50: auth\n", 1, time.Second)
	if mFail.OK() || mFail.XPass != 1 {
		t.Fatalf("expected XPASS suite to fail OK(): %+v", mFail)
	}

	metrics := []SuiteRunMetric{m1, mSkip, mFail}
	tbl := FormatSummaryTable("gosvn-httpd (HTTPv2)", metrics, 3*time.Second)
	for _, want := range []string{"mod_authz_svn_tests.py", "dav_tests.py", "SKIP", "FAIL", "TOTAL"} {
		if !strings.Contains(tbl, want) {
			t.Errorf("FormatSummaryTable missing %q:\n%s", want, tbl)
		}
	}

	md := FormatSummaryMarkdown("gosvn-httpd (HTTPv2)", "1.15.0", metrics, 3*time.Second)
	for _, want := range []string{
		"### Apache Subversion `1.15.0` Cmdline Conformance",
		"serial (`--parallel-instances=0`)",
		"SKIP (DAV-only)",
		"| **Total (6 tests)** |",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("FormatSummaryMarkdown missing %q:\n%s", want, md)
		}
	}

	summaryFile := filepath.Join(t.TempDir(), "summary.md")
	if err := AppendSummaryFile("", md); err != nil {
		t.Fatalf("AppendSummaryFile(\"\"): %v", err)
	}
	if err := AppendSummaryFile(summaryFile, md); err != nil {
		t.Fatalf("AppendSummaryFile: %v", err)
	}
	written, err := os.ReadFile(summaryFile) //nolint:gosec // test temp file
	if err != nil || string(written) != md {
		t.Fatalf("summary file mismatch: err=%v", err)
	}
	if got := tailLines("a\nb\nc\nd\n", 2); got != "c\nd" {
		t.Fatalf("tailLines = %q, want %q", got, "c\nd")
	}
}

func TestExecuteValidationAndEndToEndMockSuite(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell mock python script")
	}
	var outBuf, errBuf bytes.Buffer
	if _, err := Execute(t.Context(), RunConfig{Mode: "invalid"}, &outBuf, &errBuf); err == nil {
		t.Fatal("expected invalid mode error")
	}
	if _, err := Execute(t.Context(), RunConfig{Mode: "httpd"}, &outBuf, &errBuf); err == nil {
		t.Fatal("expected missing paths error")
	}

	// Build a tiny mock python3 script and use a real compiled gosvnserve to
	// exercise Execute() end-to-end (including DAV-only suite skipping, serial
	// authz handling, summary file generation, and clean daemon shutdown).
	cmdlineDir := t.TempDir()
	workDir := t.TempDir()
	mockPy := filepath.Join(workDir, "mock-python.sh")
	script := "#!/bin/sh\n" +
		"echo 'PASS:  mock 1: first case'\n" +
		"echo 'XFAIL: mock 2: expected failure'\n" +
		"exit 0\n"
	if err := os.WriteFile(mockPy, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	// Mock svnserve binary that listens on the requested TCP port until SIGTERM.
	mockSrvSrc := filepath.Join(workDir, "mocksrv.go")
	mockSrvCode := `package main
import (
	"flag"
	"net"
	"os"
	"os/signal"
	"syscall"
)
func main() {
	var d, fg bool
	var host, port, root string
	flag.BoolVar(&d, "d", false, "")
	flag.BoolVar(&fg, "foreground", false, "")
	flag.StringVar(&host, "listen-host", "127.0.0.1", "")
	flag.StringVar(&port, "listen-port", "0", "")
	flag.StringVar(&root, "r", ".", "")
	flag.String("pid-file", "", "")
	flag.String("log-file", "", "")
	flag.Bool("T", false, "")
	flag.Int("c", 5, "")
	flag.Parse()
	ln, err := net.Listen("tcp", net.JoinHostPort(host, port))
	if err != nil { os.Exit(1) }
	defer ln.Close()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig
}
`
	if err := os.WriteFile(mockSrvSrc, []byte(mockSrvCode), 0o600); err != nil {
		t.Fatal(err)
	}
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	mockSrvBin := filepath.Join(workDir, "mocksrv")
	buildCmd := exec.CommandContext(t.Context(), "go", "build", "-o", mockSrvBin, mockSrvSrc) //nolint:gosec // compiles local test helper
	if out, bErr := buildCmd.CombinedOutput(); bErr != nil {
		t.Fatalf("build mocksrv: %v\n%s", bErr, out)
	}

	summaryPath := filepath.Join(workDir, "summary.md")
	outBuf.Reset()
	errBuf.Reset()
	metrics, err := Execute(t.Context(), RunConfig{
		Mode:        "svnserve",
		ServerBin:   mockSrvBin,
		CmdlineDir:  cmdlineDir,
		WorkDir:     workDir,
		ListenAddr:  addr,
		Threaded:    true,
		Compression: 0,
		PythonBin:   mockPy,
		SVNTag:      "1.15.0",
		SummaryFile: summaryPath,
		Suites:      []string{"dav_tests.py", "authz_tests.py", "basic_tests.py"},
	}, &outBuf, &errBuf)
	if err != nil {
		t.Fatalf("Execute failed: %v\nstderr:\n%s", err, errBuf.String())
	}
	if len(metrics) != 3 || !metrics[0].Skipped || !metrics[1].Serial || metrics[2].Pass != 1 {
		t.Fatalf("unexpected metrics: %+v", metrics)
	}
	summaryBytes, err := os.ReadFile(summaryPath) //nolint:gosec // test temp file
	if err != nil || !strings.Contains(string(summaryBytes), "SKIP (DAV-only)") {
		t.Fatalf("unexpected summary file: err=%v content=%q", err, summaryBytes)
	}

	// Verify an early FAIL + traceback followed by >80 PASS lines is printed in
	// full to stderr rather than truncated away.
	failPy := filepath.Join(workDir, "mock-fail-python.sh")
	failScript := "#!/bin/sh\n" +
		"echo 'Traceback (most recent call last):'\n" +
		"echo '  File \"basic_tests.py\", line 42, in early_failure'\n" +
		"echo 'FAIL:  basic_tests.py 1: early failure must survive'\n" +
		"i=2\n" +
		"while [ \"$i\" -le 105 ]; do\n" +
		"  echo \"PASS:  basic_tests.py $i: trailing pass\"\n" +
		"  i=$((i + 1))\n" +
		"done\n" +
		"exit 1\n"
	if err = os.WriteFile(failPy, []byte(failScript), 0o755); err != nil {
		t.Fatal(err)
	}
	outBuf.Reset()
	errBuf.Reset()
	failMetric, stepErr := executeSuiteStep(t.Context(), RunConfig{
		Mode:       "svnserve",
		CmdlineDir: cmdlineDir,
		PythonBin:  failPy,
		Label:      "mock",
	}, "svn://"+addr, nil, "basic_tests.py", &outBuf, &errBuf)
	if stepErr != nil {
		t.Fatalf("executeSuiteStep returned unexpected err: %v", stepErr)
	}
	if failMetric.OK() || failMetric.Fail != 1 || failMetric.Pass != 104 {
		t.Fatalf("unexpected fail metric: %+v", failMetric)
	}
	for _, want := range []string{"Traceback (most recent call last):", "FAIL:  basic_tests.py 1: early failure must survive", "PASS:  basic_tests.py 105: trailing pass"} {
		if !strings.Contains(errBuf.String(), want) {
			t.Errorf("failure stderr lost %q:\n%s", want, errBuf.String())
		}
	}

	// Missing python executable must surface the exec launch error in stderr
	// rather than printing an empty failure transcript.
	outBuf.Reset()
	errBuf.Reset()
	launchMetric, launchStepErr := executeSuiteStep(t.Context(), RunConfig{
		Mode:       "svnserve",
		CmdlineDir: cmdlineDir,
		PythonBin:  filepath.Join(workDir, "no-such-python-binary"),
		Label:      "mock",
	}, "svn://"+addr, nil, "basic_tests.py", &outBuf, &errBuf)
	if launchStepErr != nil {
		t.Fatalf("executeSuiteStep(missing python) returned unexpected err: %v", launchStepErr)
	}
	if launchMetric.OK() || !strings.Contains(errBuf.String(), "exec error:") {
		t.Fatalf("missing python launch failure = (%+v, stderr=%q), want failed metric with exec error diagnostic", launchMetric, errBuf.String())
	}
}

func TestLockedBufferConcurrentWriteAndSnapshot(t *testing.T) {
	t.Parallel()
	var buf lockedBuffer
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 200 {
				_, _ = buf.Write([]byte("daemon log line\n"))
			}
		})
	}
	for range 4 {
		wg.Go(func() {
			for range 200 {
				_ = buf.String()
			}
		})
	}
	wg.Wait()
	if got := strings.Count(buf.String(), "daemon log line\n"); got != 800 {
		t.Fatalf("lockedBuffer line count = %d, want 800", got)
	}
}

func TestRunSingleSuiteCancellationKillsProcessTreeAndBoundsPipes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX background child holding inherited pipe")
	}
	workDir := t.TempDir()
	hangPy := filepath.Join(workDir, "hang-tree.sh")
	// Spawn a background descendant holding stdout/stderr open and sleeping 60s;
	// process-group SIGKILL + WaitDelay must return promptly on cancellation.
	script := "#!/bin/sh\n(sleep 60) &\nsleep 60\n"
	if err := os.WriteFile(hangPy, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()

	t0 := time.Now()
	metric, _ := runSingleSuite(ctx, RunConfig{
		CmdlineDir: workDir,
		PythonBin:  hangPy,
	}, "http://127.0.0.1:18080", "basic_tests.py")
	elapsed := time.Since(t0)
	if metric.OK() {
		t.Fatalf("expected canceled suite to report non-OK metric: %+v", metric)
	}
	if elapsed > 4*time.Second {
		t.Fatalf("runSingleSuite hung on child pipes after cancel: %s", elapsed)
	}
}

func TestNormalizeRunConfigResolvesRelativePathsBeforeChdir(t *testing.T) {
	base := t.TempDir()
	t.Chdir(base)

	cfg := RunConfig{
		Mode:       "httpd",
		ServerBin:  "./gosvn-httpd",
		CmdlineDir: "./subversion/tests/cmdline",
		WorkDir:    "./work",
		SVNBinDir:  "./local-svn/bin",
		PythonBin:  "./venv/bin/python3",
	}
	if err := normalizeAndValidateRunConfig(&cfg); err != nil {
		t.Fatalf("normalizeAndValidateRunConfig: %v", err)
	}
	for label, got := range map[string]string{
		"CmdlineDir": cfg.CmdlineDir,
		"WorkDir":    cfg.WorkDir,
		"SVNBinDir":  cfg.SVNBinDir,
		"PythonBin":  cfg.PythonBin,
	} {
		if !filepath.IsAbs(got) {
			t.Errorf("%s = %q, want absolute path", label, got)
		}
	}

	// Bare interpreter names (without path separators) must remain unexpanded for PATH lookup.
	bareCfg := RunConfig{
		Mode:       "svnserve",
		ServerBin:  "./gosvnserve",
		CmdlineDir: "./subversion/tests/cmdline",
		WorkDir:    "./work",
		PythonBin:  "python3",
	}
	if err := normalizeAndValidateRunConfig(&bareCfg); err != nil {
		t.Fatalf("normalizeAndValidateRunConfig(bare python): %v", err)
	}
	if bareCfg.PythonBin != "python3" {
		t.Fatalf("bare PythonBin = %q, want %q", bareCfg.PythonBin, "python3")
	}
}

func TestUpstreamApache1150SuitePartitionIsCompleteAndDisjoint(t *testing.T) {
	t.Parallel()

	// Complete sorted list of all 62 *_tests.py files in Apache Subversion 1.15.0
	// subversion/tests/cmdline/.
	wantUpstream62 := []string{
		"authz_tests.py",
		"autoprop_tests.py",
		"basic_tests.py",
		"blame_tests.py",
		"cat_tests.py",
		"changelist_tests.py",
		"checkout_tests.py",
		"commit_tests.py",
		"copy_tests.py",
		"dav_tests.py",
		"depth_tests.py",
		"diff_tests.py",
		"entries_tests.py",
		"export_tests.py",
		"externals_tests.py",
		"getopt_tests.py",
		"history_tests.py",
		"import_tests.py",
		"info_tests.py",
		"input_validation_tests.py",
		"iprop_authz_tests.py",
		"iprop_tests.py",
		"lock_tests.py",
		"log_tests.py",
		"merge_authz_tests.py",
		"merge_automatic_tests.py",
		"merge_reintegrate_tests.py",
		"merge_tests.py",
		"merge_tree_conflict_tests.py",
		"mergeinfo_tests.py",
		"mod_authz_svn_tests.py",
		"mod_dav_svn_tests.py",
		"move_tests.py",
		"patch_tests.py",
		"pegrev_parse_tests.py",
		"prop_tests.py",
		"redirect_tests.py",
		"relocate_tests.py",
		"resolve_tests.py",
		"revert_tests.py",
		"schedule_tests.py",
		"shelf2_tests.py",
		"shelf_tests.py",
		"special_tests.py",
		"stat_tests.py",
		"store_pristine_tests.py",
		"svnadmin_tests.py",
		"svnauthz_tests.py",
		"svndumpfilter_tests.py",
		"svnfsfs_tests.py",
		"svnlook_tests.py",
		"svnmucc_tests.py",
		"svnrdump_tests.py",
		"svnsync_authz_tests.py",
		"svnsync_tests.py",
		"svnversion_tests.py",
		"switch_tests.py",
		"trans_tests.py",
		"tree_conflict_tests.py",
		"update_tests.py",
		"upgrade_tests.py",
		"wc_tests.py",
	}

	httpd := DefaultHTTPDSuites()
	svnserve := DefaultSVNServeSuites()
	localOnly := LocalOnlyUpstreamSuites()

	// Verify defensive copies prevent caller mutation of internal tables.
	httpd[0] = "mutated_tests.py"
	svnserve[0] = "mutated_tests.py"
	localOnly[0] = "mutated_tests.py"
	httpd = DefaultHTTPDSuites()
	svnserve = DefaultSVNServeSuites()
	localOnly = LocalOnlyUpstreamSuites()

	seen := make(map[string]string, len(wantUpstream62))
	for _, s := range httpd {
		if prev, dup := seen[s]; dup {
			t.Fatalf("duplicate suite %q in %s and DefaultHTTPDSuites", s, prev)
		}
		seen[s] = "DefaultHTTPDSuites"
		if IsLocalOnlyUpstreamSuite(s) {
			t.Errorf("RA suite %q misclassified as local-only", s)
		}
		if IsDAVOnlySuite(s) == slices.Contains(svnserve, s) {
			t.Errorf("suite %q DAV-only=%v inconsistent with DefaultSVNServeSuites membership", s, IsDAVOnlySuite(s))
		}
	}
	for _, s := range localOnly {
		if prev, dup := seen[s]; dup {
			t.Fatalf("suite %q overlaps between %s and LocalOnlyUpstreamSuites", s, prev)
		}
		seen[s] = "LocalOnlyUpstreamSuites"
		if !IsLocalOnlyUpstreamSuite(filepath.Join("/tmp/cmdline", s)) {
			t.Errorf("IsLocalOnlyUpstreamSuite(%q) = false, want true", s)
		}
		if IsDAVOnlySuite(s) {
			t.Errorf("local-only suite %q misclassified as DAV-only", s)
		}
	}

	gotUnion := make([]string, 0, len(seen))
	for s := range seen {
		gotUnion = append(gotUnion, s)
	}
	slices.Sort(gotUnion)
	if !slices.Equal(gotUnion, wantUpstream62) {
		t.Fatalf("62-suite union mismatch:\ngot (%d):  %v\nwant (%d): %v",
			len(gotUnion), gotUnion, len(wantUpstream62), wantUpstream62)
	}
}
