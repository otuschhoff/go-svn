// Package cmdlineharness prepares Apache Subversion 1.15.0 davautocheck-style
// server fixtures, executes upstream Python cmdline *_tests.py suites against
// gosvn-httpd or gosvnserve, and records per-suite runtime, latency, and
// throughput telemetry.
package cmdlineharness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/crypto/bcrypt"
)

const (
	DefaultHTTPDVersion = "2.4.62"
	defaultAuthzRules   = "[/]\n* = rw\n"
	readinessTimeout    = 10 * time.Second
	readinessPoll       = 100 * time.Millisecond
	shutdownWait        = 5 * time.Second
	suiteWaitDelay      = 2 * time.Second
)

// DefaultHTTPDSuites returns all 50 verified Apache Subversion 1.15.0
// RA-exercising cmdline test suites (4 HTTP/WebDAV-only suites + 46
// protocol-agnostic RA suites) run against gosvn-httpd across HTTPv2 and
// HTTPv1.
func DefaultHTTPDSuites() []string {
	dav := []string{
		"dav_tests.py",
		"mod_dav_svn_tests.py",
		"mod_authz_svn_tests.py",
		"redirect_tests.py",
	}
	shared := DefaultSVNServeSuites()
	out := make([]string, 0, len(dav)+len(shared))
	out = append(out, dav...)
	return append(out, shared...)
}

// DefaultSVNServeSuites returns all 46 verified Apache Subversion 1.15.0
// protocol-agnostic RA cmdline test suites run against gosvnserve (svn://).
func DefaultSVNServeSuites() []string {
	return []string{
		"basic_tests.py",
		"commit_tests.py",
		"update_tests.py",
		"lock_tests.py",
		"prop_tests.py",
		"log_tests.py",
		"copy_tests.py",
		"stat_tests.py",
		"diff_tests.py",
		"switch_tests.py",
		"authz_tests.py",
		"merge_authz_tests.py",
		"iprop_authz_tests.py",
		"svnsync_authz_tests.py",
		"iprop_tests.py",
		"mergeinfo_tests.py",
		"merge_reintegrate_tests.py",
		"merge_automatic_tests.py",
		"merge_tests.py",
		"blame_tests.py",
		"externals_tests.py",
		"svnmucc_tests.py",
		"svnsync_tests.py",
		"svnrdump_tests.py",
		"relocate_tests.py",
		"depth_tests.py",
		"move_tests.py",
		"special_tests.py",
		"store_pristine_tests.py",
		"checkout_tests.py",
		"export_tests.py",
		"import_tests.py",
		"cat_tests.py",
		"info_tests.py",
		"history_tests.py",
		"merge_tree_conflict_tests.py",
		"tree_conflict_tests.py",
		"resolve_tests.py",
		"revert_tests.py",
		"trans_tests.py",
		"autoprop_tests.py",
		"changelist_tests.py",
		"patch_tests.py",
		"pegrev_parse_tests.py",
		"input_validation_tests.py",
		"schedule_tests.py",
	}
}

// LocalOnlyUpstreamSuites returns the 12 remaining *_tests.py files in Apache
// Subversion 1.15.0 subversion/tests/cmdline/ that exercise local CLI argument
// parsing, repository administration binaries, or experimental offline WC
// features rather than an RA server. Together with DefaultHTTPDSuites() (50),
// this accounts for all 62 upstream suites.
func LocalOnlyUpstreamSuites() []string {
	return []string{
		"entries_tests.py",
		"getopt_tests.py",
		"shelf_tests.py",
		"shelf2_tests.py",
		"svnadmin_tests.py",
		"svnauthz_tests.py",
		"svndumpfilter_tests.py",
		"svnfsfs_tests.py",
		"svnlook_tests.py",
		"svnversion_tests.py",
		"upgrade_tests.py",
		"wc_tests.py",
	}
}

// IsLocalOnlyUpstreamSuite reports whether suite is one of the 12 offline/admin
// upstream cmdline suites that do not exercise an RA server.
func IsLocalOnlyUpstreamSuite(suite string) bool {
	switch filepath.Base(suite) {
	case "entries_tests.py", "getopt_tests.py", "shelf_tests.py", "shelf2_tests.py",
		"svnadmin_tests.py", "svnauthz_tests.py", "svndumpfilter_tests.py",
		"svnfsfs_tests.py", "svnlook_tests.py", "svnversion_tests.py",
		"upgrade_tests.py", "wc_tests.py":
		return true
	default:
		return false
	}
}

// IsSerialAuthzSuite reports whether suite mutates the shared
// svn-test-work/authz file and therefore must run with --parallel-instances=0.
//
// Special case (subversion/tests/cmdline/svntest/sandbox.py:180):
// sbox._ensure_authz() checks `svntest.main.options.parallel == 0`, whereas
// options.parallel defaults to None (`None == 0` is False in Python). Passing
// --parallel-instances=0 explicitly sets options.parallel = 0 so tests such as
// mod_authz_svn_tests.py #10 (which moves svn-test-work/authz into its WC)
// always restore the shared authz file before subsequent tests run.
func IsSerialAuthzSuite(suite string) bool {
	switch filepath.Base(suite) {
	case "authz_tests.py", "mod_authz_svn_tests.py", "merge_authz_tests.py",
		"iprop_authz_tests.py", "svnsync_authz_tests.py":
		return true
	default:
		return false
	}
}

// IsDAVOnlySuite reports whether suite specifically exercises HTTP/WebDAV
// endpoints or redirects and does not apply to svn:// (gosvnserve).
func IsDAVOnlySuite(suite string) bool {
	switch filepath.Base(suite) {
	case "dav_tests.py", "mod_dav_svn_tests.py", "mod_authz_svn_tests.py",
		"redirect_tests.py":
		return true
	default:
		return false
	}
}

// ParseSuites splits a whitespace- or comma-separated suite list into clean
// *_tests.py basenames, preserving order and deduplicating repeated entries.
func ParseSuites(raw string) []string {
	seen := make(map[string]struct{})
	var out []string
	for tok := range strings.FieldsFuncSeq(raw, func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\r' || r == '\n' || r == ','
	}) {
		base := filepath.Base(strings.TrimSpace(tok))
		if base == "" || base == "." || base == "/" {
			continue
		}
		if _, dup := seen[base]; dup {
			continue
		}
		seen[base] = struct{}{}
		out = append(out, base)
	}
	return out
}

type jsonLocation struct {
	Prefix            string `json:"Prefix"`
	Parent            string `json:"Parent,omitempty"`
	Mode              string `json:"Mode"`
	AuthzFile         string `json:"AuthzFile,omitempty"`
	GroupFile         string `json:"GroupFile,omitempty"`
	Group             string `json:"Group,omitempty"`
	Header            string `json:"Header,omitempty"`
	Value             string `json:"Value,omitempty"`
	Lowercase         bool   `json:"Lowercase,omitempty"`
	ListParentPath    bool   `json:"ListParentPath,omitempty"`
	DenyRecursiveRoot bool   `json:"DenyRecursiveRoot,omitempty"`
}

type jsonRedirect struct {
	From   string `json:"From"`
	To     string `json:"To"`
	Status int    `json:"Status"`
}

type jsonConfig struct {
	Locations []jsonLocation `json:"Locations"`
	Redirects []jsonRedirect `json:"Redirects"`
}

// SVNServeFixture holds the generated svnserveautocheck.sh-compatible
// filesystem paths for running Apache Subversion's cmdline test suite against
// gosvnserve.
type SVNServeFixture struct {
	WorkDir         string
	CmdlineDir      string
	RepositoriesDir string
	LocalTmpDir     string
	SharedAuthzPath string
	PIDPath         string
	LogPath         string
}

// ResetSharedAuthz restores svn-test-work/authz to permissive default rules so
// serial authz suites never pollute subsequent suites.
func (f *SVNServeFixture) ResetSharedAuthz() error {
	if f == nil || f.SharedAuthzPath == "" {
		return errors.New("nil SVNServeFixture or empty SharedAuthzPath")
	}
	if err := os.MkdirAll(filepath.Dir(f.SharedAuthzPath), 0o755); err != nil { //nolint:gosec // test workdir
		return fmt.Errorf("create authz parent dir: %w", err)
	}
	if err := os.WriteFile(f.SharedAuthzPath, []byte(defaultAuthzRules), 0o600); err != nil {
		return fmt.Errorf("write shared authz: %w", err)
	}
	return nil
}

// GosvnserveArgs returns the CLI flags launching gosvnserve with
// svnserveautocheck.sh:172-186 parity (-d --foreground -r <cmdlineDir>
// --listen-host --listen-port --pid-file --log-file plus optional -T and -c).
func (f *SVNServeFixture) GosvnserveArgs(listenAddr string, threaded bool, compressionLevel int) ([]string, error) {
	if f == nil {
		return nil, errors.New("nil SVNServeFixture")
	}
	host, port, err := net.SplitHostPort(listenAddr)
	if err != nil {
		return nil, fmt.Errorf("invalid svnserve listen address %q: %w", listenAddr, err)
	}
	if compressionLevel > 9 {
		return nil, fmt.Errorf("invalid svnserve compression level %d (want -1 or 0..9)", compressionLevel)
	}
	args := []string{
		"-d", "--foreground",
		"-r", f.CmdlineDir,
		"--listen-host", host,
		"--listen-port", port,
		"--pid-file", f.PIDPath,
		"--log-file", f.LogPath,
	}
	if threaded {
		args = append(args, "-T")
	}
	if compressionLevel >= 0 {
		args = append(args, "-c", strconv.Itoa(compressionLevel))
	}
	return args, nil
}

// PrepareSVNServeFixture materializes the svn-test-work directory tree, shared
// authz file, and PID/log paths matching Apache Subversion 1.15.0
// svnserveautocheck.sh.
func PrepareSVNServeFixture(workDir, cmdlineDir string) (*SVNServeFixture, error) {
	if strings.TrimSpace(workDir) == "" || strings.TrimSpace(cmdlineDir) == "" {
		return nil, errors.New("workDir and cmdlineDir must not be empty")
	}
	absWork, err := filepath.Abs(workDir)
	if err != nil {
		return nil, fmt.Errorf("abs workDir: %w", err)
	}
	absCmdline, err := filepath.Abs(cmdlineDir)
	if err != nil {
		return nil, fmt.Errorf("abs cmdlineDir: %w", err)
	}
	reposDir := filepath.Join(absCmdline, "svn-test-work", "repositories")
	localTmp := filepath.Join(absCmdline, "svn-test-work", "local_tmp")
	for _, dir := range []string{absWork, reposDir, localTmp} {
		if mkErr := os.MkdirAll(dir, 0o755); mkErr != nil { //nolint:gosec // test fixture directories
			return nil, fmt.Errorf("mkdir %s: %w", dir, mkErr)
		}
	}
	fix := &SVNServeFixture{
		WorkDir:         absWork,
		CmdlineDir:      absCmdline,
		RepositoriesDir: reposDir,
		LocalTmpDir:     localTmp,
		SharedAuthzPath: filepath.Join(absCmdline, "svn-test-work", "authz"),
		PIDPath:         filepath.Join(absWork, "gosvnserve.pid"),
		LogPath:         filepath.Join(absWork, "gosvnserve.log"),
	}
	if err = fix.ResetSharedAuthz(); err != nil {
		return nil, err
	}
	return fix, nil
}

// HTTPDFixture holds the generated davautocheck.sh-compatible filesystem paths
// for running Apache Subversion's cmdline test suite against gosvn-httpd.
type HTTPDFixture struct {
	WorkDir          string
	CmdlineDir       string
	RepositoriesDir  string
	LocalTmpDir      string
	SharedAuthzPath  string
	PasswdPath       string
	GroupsPath       string
	LocationsCfgPath string
}

// ResetSharedAuthz restores svn-test-work/authz to permissive default rules so
// serial authz suites never pollute subsequent suites.
func (f *HTTPDFixture) ResetSharedAuthz() error {
	if f == nil || f.SharedAuthzPath == "" {
		return errors.New("nil HTTPDFixture or empty SharedAuthzPath")
	}
	if err := os.MkdirAll(filepath.Dir(f.SharedAuthzPath), 0o755); err != nil { //nolint:gosec // test workdir
		return fmt.Errorf("create authz parent dir: %w", err)
	}
	if err := os.WriteFile(f.SharedAuthzPath, []byte(defaultAuthzRules), 0o600); err != nil {
		return fmt.Errorf("write shared authz: %w", err)
	}
	return nil
}

// GosvnHTTPDArgs returns the CLI flags launching gosvn-httpd with full
// davautocheck.sh:442-748 parity (--require-user, primary/pristine mounts,
// 12 --locations entries, and 2 RedirectMatch rules).
func (f *HTTPDFixture) GosvnHTTPDArgs(listenAddr string, disableV2 bool) []string {
	return []string{
		"--listen", listenAddr,
		"--require-user",
		"--location", "/svn-test-work/repositories=parent:" + f.RepositoriesDir,
		"--location", "/svn-test-work/local_tmp/repos=repo:" + filepath.Join(f.LocalTmpDir, "repos"),
		"--location", "/svn-test-work/local_tmp/trojan=repo:" + filepath.Join(f.LocalTmpDir, "trojan"),
		"--locations", f.LocationsCfgPath,
		"--password-file", f.PasswdPath,
		"--authz-file", f.SharedAuthzPath,
		"--disable-v2=" + strconv.FormatBool(disableV2),
	}
}

func bcryptHTPasswdHash(secret string) (string, error) {
	hash, err := bcrypt.GenerateFromPassword([]byte(secret), bcrypt.MinCost)
	if err != nil {
		return "", fmt.Errorf("hash test credential: %w", err)
	}
	return string(hash), nil
}

// PrepareHTTPDFixture materializes the users, groups, shared authz file, and
// 12-location + 2-redirect JSON configuration matching Apache Subversion 1.15.0
// davautocheck.sh.
func PrepareHTTPDFixture(workDir, cmdlineDir string) (*HTTPDFixture, error) {
	if strings.TrimSpace(workDir) == "" || strings.TrimSpace(cmdlineDir) == "" {
		return nil, errors.New("workDir and cmdlineDir must not be empty")
	}
	absWork, err := filepath.Abs(workDir)
	if err != nil {
		return nil, fmt.Errorf("abs workDir: %w", err)
	}
	absCmdline, err := filepath.Abs(cmdlineDir)
	if err != nil {
		return nil, fmt.Errorf("abs cmdlineDir: %w", err)
	}

	reposDir := filepath.Join(absCmdline, "svn-test-work", "repositories")
	localTmp := filepath.Join(absCmdline, "svn-test-work", "local_tmp")
	for _, dir := range []string{absWork, reposDir, localTmp} {
		if mkErr := os.MkdirAll(dir, 0o755); mkErr != nil { //nolint:gosec // test fixture directories
			return nil, fmt.Errorf("mkdir %s: %w", dir, mkErr)
		}
	}

	fix := &HTTPDFixture{
		WorkDir:          absWork,
		CmdlineDir:       absCmdline,
		RepositoriesDir:  reposDir,
		LocalTmpDir:      localTmp,
		SharedAuthzPath:  filepath.Join(absCmdline, "svn-test-work", "authz"),
		PasswdPath:       filepath.Join(absWork, "passwd"),
		GroupsPath:       filepath.Join(absWork, "groups"),
		LocationsCfgPath: filepath.Join(absWork, "locations.json"),
	}
	if err = fix.ResetSharedAuthz(); err != nil {
		return nil, err
	}

	// Match davautocheck.sh:442-446 (jrandom, jconstant, __dumpster__, JRANDOM,
	// JCONSTANT) using bcrypt.MinCost rather than unsalted {SHA} so CodeQL
	// go/weak-sensitive-data-hashing stays clean while gosvn-httpd's
	// userdb.HTPasswdFile verifies credentials identically.
	rayHash, err := bcryptHTPasswdHash("rayjandom")
	if err != nil {
		return nil, err
	}
	dumpHash, err := bcryptHTPasswdHash("__loadster__")
	if err != nil {
		return nil, err
	}
	passwdContent := strings.Join([]string{
		"jrandom:" + rayHash,
		"jconstant:" + rayHash,
		"__dumpster__:" + dumpHash,
		"JRANDOM:" + rayHash,
		"JCONSTANT:" + rayHash,
		"",
	}, "\n")
	if err = os.WriteFile(fix.PasswdPath, []byte(passwdContent), 0o600); err != nil {
		return nil, fmt.Errorf("write passwd: %w", err)
	}

	// Match davautocheck.sh:463-466.
	groupsContent := "random: jrandom\nconstant: jconstant\n"
	if err = os.WriteFile(fix.GroupsPath, []byte(groupsContent), 0o600); err != nil {
		return nil, fmt.Errorf("write groups: %w", err)
	}

	cfg := buildDavautocheckLocationsConfig(reposDir, localTmp, fix.GroupsPath)
	rawJSON, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal locations.json: %w", err)
	}
	if err := os.WriteFile(fix.LocationsCfgPath, rawJSON, 0o600); err != nil {
		return nil, fmt.Errorf("write locations.json: %w", err)
	}
	return fix, nil
}

func buildDavautocheckLocationsConfig(reposDir, localTmp, groupsPath string) jsonConfig {
	return jsonConfig{
		Locations: []jsonLocation{
			{Prefix: "/nodavroot", Mode: "plain"},
			{Prefix: "/ddt-test-work/repositories", Parent: reposDir, Mode: "user", ListParentPath: true, DenyRecursiveRoot: true},
			{Prefix: "/authz-test-work/anon", Parent: localTmp, Mode: "anonymous", ListParentPath: true},
			{Prefix: "/authz-test-work/in-repos-authz", Parent: reposDir, Mode: "mixed", AuthzFile: "^/authz", ListParentPath: true},
			{Prefix: "/authz-test-work/mixed", Parent: localTmp, Mode: "mixed", ListParentPath: true},
			{Prefix: "/authz-test-work/mixed-noauthwhenanon", Parent: localTmp, Mode: "no-auth-when-anonymous", ListParentPath: true},
			{Prefix: "/authz-test-work/authn", Parent: localTmp, Mode: "user", ListParentPath: true},
			{Prefix: "/authz-test-work/authn-anonoff", Parent: localTmp, Mode: "anonymous-off", ListParentPath: true},
			{Prefix: "/authz-test-work/authn-lcuser", Parent: localTmp, Mode: "user", Lowercase: true, ListParentPath: true},
			{Prefix: "/authz-test-work/authn-group", Parent: localTmp, Mode: "group", GroupFile: groupsPath, Group: "random", ListParentPath: true},
			{Prefix: "/authz-test-work/sallrany", Parent: localTmp, Mode: "any", Header: "ALLOW", Value: "1", ListParentPath: true},
			{Prefix: "/authz-test-work/sallrall", Parent: localTmp, Mode: "all", Header: "ALLOW", Value: "1", ListParentPath: true},
		},
		Redirects: []jsonRedirect{
			{From: "/svn-test-work/repositories/REDIRECT-PERM-", To: "/svn-test-work/repositories/", Status: 301},
			{From: "/svn-test-work/repositories/REDIRECT-TEMP-", To: "/svn-test-work/repositories/", Status: 302},
		},
	}
}

// BuildSuiteArgs constructs the Python CLI arguments for running one *_tests.py
// suite against baseURL.
func BuildSuiteArgs(suite, baseURL, svnBinDir, httpdVersion string) []string {
	args := []string{
		"./" + filepath.Base(suite),
		"--url=" + baseURL,
		"--fs-type=fsfs",
	}
	if svnBinDir != "" {
		args = append(args, "--bin="+svnBinDir)
	}
	if strings.HasPrefix(baseURL, "http://") || strings.HasPrefix(baseURL, "https://") {
		ver := httpdVersion
		if ver == "" {
			ver = DefaultHTTPDVersion
		}
		args = append(args, "--httpd-version="+ver)
	}
	if IsSerialAuthzSuite(suite) {
		args = append(args, "--parallel-instances=0")
	} else {
		args = append(args, "--parallel")
	}
	return args
}

// SuiteRunMetric captures pass/fail counts and runtime/throughput telemetry for
// one executed Apache Subversion cmdline *_tests.py suite.
type SuiteRunMetric struct {
	Suite       string
	Serial      bool
	Skipped     bool
	ExitCode    int
	Pass        int
	XFail       int
	Skip        int
	Fail        int
	XPass       int
	Duration    time.Duration
	AvgTestTime time.Duration
	TestsPerSec float64
}

// TotalTests returns the number of individual test cases reported by svntest.
func (m SuiteRunMetric) TotalTests() int {
	return m.Pass + m.XFail + m.Skip + m.Fail + m.XPass
}

// OK reports whether the suite succeeded without unexpected failures or XPASSes.
func (m SuiteRunMetric) OK() bool {
	return m.Skipped || (m.ExitCode == 0 && m.Fail == 0 && m.XPass == 0)
}

// ParseSuiteOutput extracts PASS/XFAIL/SKIP/FAIL/XPASS counts and computes
// latency/throughput metrics from an svntest stdout/stderr transcript.
func ParseSuiteOutput(suite, output string, exitCode int, dur time.Duration) SuiteRunMetric {
	dur = max(time.Duration(0), dur)
	m := SuiteRunMetric{
		Suite:    filepath.Base(suite),
		Serial:   IsSerialAuthzSuite(suite),
		ExitCode: exitCode,
		Duration: dur,
	}
	for raw := range strings.SplitSeq(output, "\n") {
		line := strings.TrimSpace(raw)
		switch {
		case strings.HasPrefix(line, "PASS:"):
			m.Pass++
		case strings.HasPrefix(line, "XFAIL:"):
			m.XFail++
		case strings.HasPrefix(line, "SKIP:"):
			m.Skip++
		case strings.HasPrefix(line, "FAIL:"):
			m.Fail++
		case strings.HasPrefix(line, "XPASS:"):
			m.XPass++
		}
	}
	total := m.TotalTests()
	if total > 0 && dur > 0 {
		m.AvgTestTime = dur / time.Duration(total)
		m.TestsPerSec = float64(total) / dur.Seconds()
	}
	return m
}

// FormatSummaryTable formats a plain-text conformance and timing summary.
func FormatSummaryTable(label string, metrics []SuiteRunMetric, wall time.Duration) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Apache cmdline conformance [%s] (wall=%s):\n", label, wall.Round(time.Millisecond))
	fmt.Fprintf(&b, "  %-28s %6s %5s %5s %5s %5s %9s %9s %8s\n",
		"SUITE", "STATUS", "PASS", "XFAIL", "SKIP", "FAIL", "DURATION", "MS/TEST", "TESTS/S")
	var totPass, totXFail, totSkip, totFail int
	for _, m := range metrics {
		status := "PASS"
		if m.Skipped {
			status = "SKIP"
		} else if !m.OK() {
			status = "FAIL"
		}
		bad := m.Fail + m.XPass
		totPass += m.Pass
		totXFail += m.XFail
		totSkip += m.Skip
		totFail += bad
		fmt.Fprintf(&b, "  %-28s %6s %5d %5d %5d %5d %9s %9.1f %8.2f\n",
			m.Suite, status, m.Pass, m.XFail, m.Skip, bad,
			m.Duration.Round(time.Millisecond),
			float64(m.AvgTestTime.Microseconds())/1000.0,
			m.TestsPerSec,
		)
	}
	fmt.Fprintf(&b, "  %-28s %6s %5d %5d %5d %5d %9s\n",
		"TOTAL", "", totPass, totXFail, totSkip, totFail, wall.Round(time.Millisecond))
	return b.String()
}

// FormatSummaryMarkdown formats a GitHub Actions $GITHUB_STEP_SUMMARY Markdown
// report with per-suite pass/XFAIL/skip/fail counts and runtime/throughput stats.
func FormatSummaryMarkdown(label, svnTag string, metrics []SuiteRunMetric, wall time.Duration) string {
	var b strings.Builder
	if svnTag != "" {
		fmt.Fprintf(&b, "### Apache Subversion `%s` Cmdline Conformance — %s (wall `%s`)\n\n",
			svnTag, label, wall.Round(time.Millisecond))
	} else {
		fmt.Fprintf(&b, "### Apache Subversion Cmdline Conformance — %s (wall `%s`)\n\n",
			label, wall.Round(time.Millisecond))
	}
	b.WriteString("| Suite | Mode | Status | Pass | XFAIL | Skip | Fail/XPASS | Runtime | ms/test | tests/s |\n")
	b.WriteString("| --- | --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |\n")
	var totPass, totXFail, totSkip, totBad int
	var sumSuiteDur time.Duration
	for _, m := range metrics {
		mode := "parallel"
		if m.Serial {
			mode = "serial (`--parallel-instances=0`)"
		}
		if m.Skipped {
			fmt.Fprintf(&b, "| `%s` | — | SKIP (DAV-only) | 0 | 0 | 0 | 0 | — | — | — |\n", m.Suite)
			continue
		}
		status := "PASS"
		if !m.OK() {
			status = "FAIL"
		}
		bad := m.Fail + m.XPass
		totPass += m.Pass
		totXFail += m.XFail
		totSkip += m.Skip
		totBad += bad
		sumSuiteDur += m.Duration
		fmt.Fprintf(&b, "| `%s` | %s | %s | %d | %d | %d | %d | %.2fs | %.1f | %.2f |\n",
			m.Suite, mode, status, m.Pass, m.XFail, m.Skip, bad,
			m.Duration.Seconds(),
			float64(m.AvgTestTime.Microseconds())/1000.0,
			m.TestsPerSec,
		)
	}
	totTests := totPass + totXFail + totSkip + totBad
	var overallRate float64
	if wall > 0 && totTests > 0 {
		overallRate = float64(totTests) / wall.Seconds()
	}
	fmt.Fprintf(&b, "| **Total (%d tests)** | — | — | **%d** | **%d** | **%d** | **%d** | **%.2fs** | — | **%.2f** |\n\n",
		totTests, totPass, totXFail, totSkip, totBad, sumSuiteDur.Seconds(), overallRate)
	return b.String()
}

// AppendSummaryFile appends content to summaryPath when summaryPath is non-empty.
func AppendSummaryFile(summaryPath, content string) error {
	if strings.TrimSpace(summaryPath) == "" || content == "" {
		return nil
	}
	f, err := os.OpenFile(summaryPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600) //nolint:gosec // explicit summary output path
	if err != nil {
		return fmt.Errorf("open summary %s: %w", summaryPath, err)
	}
	_, writeErr := f.WriteString(content)
	closeErr := f.Close()
	if writeErr != nil {
		return fmt.Errorf("write summary %s: %w", summaryPath, writeErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close summary %s: %w", summaryPath, closeErr)
	}
	return nil
}

// RunConfig configures an end-to-end execution of Apache Subversion's Python
// cmdline suite against either gosvn-httpd ("httpd") or gosvnserve ("svnserve").
type RunConfig struct {
	Mode         string
	ServerBin    string
	CmdlineDir   string
	WorkDir      string
	ListenAddr   string
	DisableV2    bool
	Threaded     bool
	Compression  int // -1 uses daemon default; 0..9 passes -c <level> to gosvnserve
	HTTPDVersion string
	SVNBinDir    string
	PythonBin    string
	SVNTag       string
	Label        string
	SummaryFile  string
	Suites       []string
}

// Execute starts the target go-svn daemon, runs all configured cmdline suites,
// prints live progress and final runtime/throughput tables, appends optional
// Markdown output to SummaryFile, and returns an error if any suite fails.
func Execute(ctx context.Context, cfg RunConfig, stdout, stderr io.Writer) ([]SuiteRunMetric, error) {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	if err := normalizeAndValidateRunConfig(&cfg); err != nil {
		return nil, err
	}

	daemon, baseURL, resetAuthz, err := startTargetDaemon(ctx, cfg)
	if err != nil {
		return nil, err
	}
	defer daemon.stop()

	wallStart := time.Now()
	metrics := make([]SuiteRunMetric, 0, len(cfg.Suites))
	var failedSuites []string

	for _, suite := range cfg.Suites {
		metric, err := executeSuiteStep(ctx, cfg, baseURL, resetAuthz, suite, stdout, stderr)
		if err != nil {
			return metrics, err
		}
		metrics = append(metrics, metric)
		if !metric.OK() {
			failedSuites = append(failedSuites, metric.Suite)
		}
	}

	wall := time.Since(wallStart)
	fmt.Fprint(stdout, "\n"+FormatSummaryTable(cfg.Label, metrics, wall))
	if mdErr := AppendSummaryFile(cfg.SummaryFile, FormatSummaryMarkdown(cfg.Label, cfg.SVNTag, metrics, wall)); mdErr != nil {
		fmt.Fprintf(stderr, "warning: write summary file: %v\n", mdErr)
	}
	if len(failedSuites) > 0 {
		fmt.Fprintf(stderr, "=== Daemon log tail ===\n%s\n", tailLines(daemon.logs(), 60))
		return metrics, fmt.Errorf("%d suite(s) failed: %s", len(failedSuites), strings.Join(failedSuites, ", "))
	}
	return metrics, nil
}

func executeSuiteStep(ctx context.Context, cfg RunConfig, baseURL string, resetAuthz func() error, suite string, stdout, stderr io.Writer) (SuiteRunMetric, error) {
	if cfg.Mode == "svnserve" && IsDAVOnlySuite(suite) {
		return SuiteRunMetric{Suite: filepath.Base(suite), Skipped: true}, nil
	}
	if resetAuthz != nil && IsSerialAuthzSuite(suite) {
		if resetErr := resetAuthz(); resetErr != nil {
			return SuiteRunMetric{}, resetErr
		}
	}
	fmt.Fprintf(stdout, "=== Running %s against %s (%s) ===\n", suite, cfg.Label, baseURL)
	metric, rawOut := runSingleSuite(ctx, cfg, baseURL, suite)
	if resetAuthz != nil && IsSerialAuthzSuite(suite) {
		_ = resetAuthz()
	}
	fmt.Fprintf(stdout, "--> %s: pass=%d xfail=%d skip=%d fail=%d dur=%s (%.2f tests/s)\n",
		metric.Suite, metric.Pass, metric.XFail, metric.Skip, metric.Fail+metric.XPass,
		metric.Duration.Round(time.Millisecond), metric.TestsPerSec)
	if !metric.OK() {
		fmt.Fprintf(stderr, "=== Failure output for %s ===\n%s\n", metric.Suite, strings.TrimRight(rawOut, "\r\n"))
	}
	return metric, nil
}

func normalizeAndValidateRunConfig(cfg *RunConfig) error {
	if cfg.Mode != "httpd" && cfg.Mode != "svnserve" {
		return fmt.Errorf("unsupported mode %q (want httpd or svnserve)", cfg.Mode)
	}
	if strings.TrimSpace(cfg.ServerBin) == "" || strings.TrimSpace(cfg.CmdlineDir) == "" || strings.TrimSpace(cfg.WorkDir) == "" {
		return errors.New("server-bin, cmdline-dir, and work-dir are required")
	}
	if err := normalizeRunConfigPaths(cfg); err != nil {
		return err
	}
	if cfg.HTTPDVersion == "" {
		cfg.HTTPDVersion = DefaultHTTPDVersion
	}
	if cfg.Mode == "httpd" {
		if cfg.ListenAddr == "" {
			cfg.ListenAddr = "127.0.0.1:18080"
		}
		if len(cfg.Suites) == 0 {
			cfg.Suites = DefaultHTTPDSuites()
		}
		if cfg.Label == "" {
			cfg.Label = fmt.Sprintf("gosvn-httpd (disable-v2=%t)", cfg.DisableV2)
		}
		return nil
	}
	if cfg.Compression < -1 || cfg.Compression > 9 {
		return fmt.Errorf("invalid compression %d (want -1 or 0..9)", cfg.Compression)
	}
	if cfg.ListenAddr == "" {
		cfg.ListenAddr = "127.0.0.1:13690"
	}
	if len(cfg.Suites) == 0 {
		cfg.Suites = DefaultSVNServeSuites()
	}
	if cfg.Label == "" {
		cfg.Label = "gosvnserve (svn://)"
	}
	return nil
}

func normalizeRunConfigPaths(cfg *RunConfig) error {
	absCmdline, err := filepath.Abs(cfg.CmdlineDir)
	if err != nil {
		return fmt.Errorf("abs cmdline-dir: %w", err)
	}
	cfg.CmdlineDir = absCmdline
	absWork, err := filepath.Abs(cfg.WorkDir)
	if err != nil {
		return fmt.Errorf("abs work-dir: %w", err)
	}
	cfg.WorkDir = absWork
	if cfg.SVNBinDir != "" {
		absBin, binErr := filepath.Abs(cfg.SVNBinDir)
		if binErr != nil {
			return fmt.Errorf("abs svn-bin: %w", binErr)
		}
		cfg.SVNBinDir = absBin
	}
	if cfg.PythonBin == "" {
		cfg.PythonBin = "python3"
	} else if strings.ContainsAny(cfg.PythonBin, `/\`) {
		absPy, pyErr := filepath.Abs(cfg.PythonBin)
		if pyErr != nil {
			return fmt.Errorf("abs python: %w", pyErr)
		}
		cfg.PythonBin = absPy
	}
	return nil
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n, _ := b.buf.Write(p)
	return n, nil
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type runningDaemon struct {
	cmd     *exec.Cmd
	cancel  context.CancelFunc
	done    chan struct{}
	mu      sync.Mutex
	waitErr error
	logBuf  lockedBuffer
}

func (d *runningDaemon) logs() string {
	if d == nil {
		return ""
	}
	return d.logBuf.String()
}

func (d *runningDaemon) exitErr() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.waitErr
}

func (d *runningDaemon) stop() {
	if d == nil || d.cmd == nil {
		return
	}
	if d.cmd.Process != nil && runtime.GOOS != "windows" {
		_ = d.cmd.Process.Signal(syscall.SIGTERM)
	} else {
		d.cancel()
	}
	select {
	case <-d.done:
	case <-time.After(shutdownWait):
		d.cancel()
		<-d.done
	}
	d.cancel()
}

func startTargetDaemon(ctx context.Context, cfg RunConfig) (*runningDaemon, string, func() error, error) {
	if cfg.Mode == "httpd" {
		fix, err := PrepareHTTPDFixture(cfg.WorkDir, cfg.CmdlineDir)
		if err != nil {
			return nil, "", nil, err
		}
		d, err := spawnDaemon(ctx, cfg.ServerBin, fix.GosvnHTTPDArgs(cfg.ListenAddr, cfg.DisableV2)...)
		if err != nil {
			return nil, "", nil, err
		}
		baseURL := "http://" + cfg.ListenAddr
		if waitErr := waitHTTPReady(ctx, baseURL+"/nodavroot", d); waitErr != nil {
			logs := d.logs()
			d.stop()
			return nil, "", nil, fmt.Errorf("gosvn-httpd readiness failed: %w\n%s", waitErr, logs)
		}
		return d, baseURL, fix.ResetSharedAuthz, nil
	}

	svnFix, err := PrepareSVNServeFixture(cfg.WorkDir, cfg.CmdlineDir)
	if err != nil {
		return nil, "", nil, err
	}
	args, err := svnFix.GosvnserveArgs(cfg.ListenAddr, cfg.Threaded, cfg.Compression)
	if err != nil {
		return nil, "", nil, err
	}
	d, err := spawnDaemon(ctx, cfg.ServerBin, args...)
	if err != nil {
		return nil, "", nil, err
	}
	if waitErr := waitTCPReady(ctx, cfg.ListenAddr, d); waitErr != nil {
		logs := d.logs()
		d.stop()
		return nil, "", nil, fmt.Errorf("gosvnserve readiness failed: %w\n%s", waitErr, logs)
	}
	return d, "svn://" + cfg.ListenAddr, svnFix.ResetSharedAuthz, nil
}

func spawnDaemon(parent context.Context, bin string, args ...string) (*runningDaemon, error) {
	procCtx, cancel := context.WithCancel(parent)
	d := &runningDaemon{cancel: cancel, done: make(chan struct{})}
	cmd := exec.CommandContext(procCtx, bin, args...) //nolint:gosec // launches explicit target server binary
	configureProcessGroupCleanup(cmd)
	cmd.WaitDelay = suiteWaitDelay
	cmd.Stdout = &d.logBuf
	cmd.Stderr = &d.logBuf
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, fmt.Errorf("start %s: %w", bin, err)
	}
	d.cmd = cmd
	go func() {
		err := cmd.Wait()
		d.mu.Lock()
		d.waitErr = err
		d.mu.Unlock()
		close(d.done)
	}()
	return d, nil
}

func waitHTTPReady(parent context.Context, probeURL string, d *runningDaemon) error {
	ctx, cancel := context.WithTimeout(parent, readinessTimeout)
	defer cancel()
	client := &http.Client{Timeout: time.Second}
	ticker := time.NewTicker(readinessPoll)
	defer ticker.Stop()
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodOptions, probeURL, nil)
		if err != nil {
			return fmt.Errorf("build readiness probe: %w", err)
		}
		resp, doErr := client.Do(req)
		if doErr == nil {
			_ = resp.Body.Close()
			return nil
		}
		select {
		case <-d.done:
			return fmt.Errorf("daemon exited early: %w", d.exitErr())
		case <-ctx.Done():
			return fmt.Errorf("probe %s: %w", probeURL, ctx.Err())
		case <-ticker.C:
		}
	}
}

func waitTCPReady(parent context.Context, address string, d *runningDaemon) error {
	ctx, cancel := context.WithTimeout(parent, readinessTimeout)
	defer cancel()
	ticker := time.NewTicker(readinessPoll)
	defer ticker.Stop()
	for {
		conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", address)
		if err == nil {
			_ = conn.Close()
			return nil
		}
		select {
		case <-d.done:
			return fmt.Errorf("daemon exited early: %w", d.exitErr())
		case <-ctx.Done():
			return fmt.Errorf("dial %s: %w", address, ctx.Err())
		case <-ticker.C:
		}
	}
}

func runSingleSuite(ctx context.Context, cfg RunConfig, baseURL, suite string) (SuiteRunMetric, string) {
	args := BuildSuiteArgs(suite, baseURL, cfg.SVNBinDir, cfg.HTTPDVersion)
	cmd := exec.CommandContext(ctx, cfg.PythonBin, args...) //nolint:gosec // invokes python3 on upstream test script
	cmd.Dir = cfg.CmdlineDir
	configureProcessGroupCleanup(cmd)
	cmd.WaitDelay = suiteWaitDelay
	t0 := time.Now()
	out, err := cmd.CombinedOutput()
	dur := time.Since(t0)
	raw := string(out)
	if err == nil {
		return ParseSuiteOutput(suite, raw, 0, dur), raw
	}
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		return ParseSuiteOutput(suite, raw, exitErr.ExitCode(), dur), raw
	}
	if raw != "" && !strings.HasSuffix(raw, "\n") {
		raw += "\n"
	}
	raw += "exec error: " + err.Error() + "\n"
	return ParseSuiteOutput(suite, raw, 1, dur), raw
}

func tailLines(s string, maxLines int) string {
	if maxLines <= 0 || s == "" {
		return ""
	}
	lines := strings.Split(strings.TrimRight(s, "\r\n"), "\n")
	if len(lines) <= maxLines {
		return strings.Join(lines, "\n")
	}
	return strings.Join(lines[len(lines)-maxLines:], "\n")
}
