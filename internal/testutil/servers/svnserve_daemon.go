package servers

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/internal/testutil"
)

const (
	defaultSvnserveOracleName = "apache-svnserve"
	defaultSvnserveTargetName = "gosvnserve"
	minSvnserveCompression    = 0
	maxSvnserveCompression    = 9
)

// SvnserveSuiteOptions configures a paired Apache svnserve and gosvnserve
// conformance topology from a single declarative specification.
type SvnserveSuiteOptions struct {
	ApacheSvnservePath  string
	GosvnserveBinary    string
	Host                string
	Realm               string
	AnonymousAccess     Access
	AuthenticatedAccess Access
	Users               map[string]string
	AuthzContent        string
	RepoNames           []string
	UseSharedConfigFile bool
	ReadOnly            bool
	CompressionLevel    *int
	SingleThread        bool
	MaxThreads          int
	MaxRequestMiB       uint64
	MaxResponseMiB      uint64
	HandshakeTimeout    time.Duration
	IdleTimeout         time.Duration
	WriteTimeout        time.Duration
	MaxAuthAttempts     int
	PIDFile             bool
	LogFile             bool
	StartupTimeout      time.Duration
	Perf                *testutil.ParityPerfTracker
}

// CompiledSvnserveArtifacts holds the rendered configuration files and CLI
// arguments for one paired {Apache svnserve, gosvnserve} topology.
type CompiledSvnserveArtifacts struct {
	SvnserveConf     string
	PasswdContent    string
	ApacheConfigPath string
	ApachePasswdPath string
	ApacheAuthzPath  string
	GoConfigPath     string
	GoPasswdPath     string
	GoAuthzPath      string
	GoPIDPath        string
	GoLogPath        string
	ApacheArgs       []string
	GoArgs           []string
}

// Gosvnserve represents a running gosvnserve child process in E2E tests.
type Gosvnserve struct {
	URL     string
	Address string
	PIDPath string
	LogPath string
	process *process
	perf    *testutil.ParityPerfTracker
}

// DualSvnserveDaemons holds a live Apache svnserve oracle alongside a live
// gosvnserve subprocess configured from the same SvnserveSuiteOptions.
type DualSvnserveDaemons struct {
	ApacheRoot string
	GoRoot     string
	Apache     *Svnserve
	Gosvn      *Gosvnserve
	Artifacts  CompiledSvnserveArtifacts
	Perf       *testutil.ParityPerfTracker
}

// BuildGosvnserveBinary compiles ./cmd/gosvnserve with CGO_ENABLED=0 into a
// temporary executable for subprocess E2E conformance tests.
func BuildGosvnserveBinary(t testing.TB) string {
	t.Helper()
	goBin := testutil.RequireTool(t, "go", "GOSVN_GO")
	root := locateModuleRoot(t)
	exe := "gosvnserve"
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	outPath := filepath.Join(t.TempDir(), exe)
	cmd := exec.CommandContext(t.Context(), goBin, "build", "-o", outPath, "./cmd/gosvnserve") //nolint:gosec // test helper compiles local package
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build gosvnserve: %v\n%s", err, out)
	}
	return outPath
}

// WriteSvnserveTunnelScript writes an executable SVN_SSH tunnel helper that
// runs binaryPath in -t tunnel mode rooted at repositoryRoot, returning an
// SVN_SSH-formatted command string (forward-slash normalized for cmdsplit and
// APR argv tokenization). On Windows it compiles a small native .exe wrapper
// so Go's exec.Command (which does not invoke cmd.exe for .cmd files) and APR
// both launch the tunnel directly.
func WriteSvnserveTunnelScript(t testing.TB, binaryPath, repositoryRoot, tunnelUser string, readOnly bool) string {
	t.Helper()
	repositoryRoot = absoluteDirectory(t, repositoryRoot)
	var extraFlags []string
	if tunnelUser != "" {
		extraFlags = append(extraFlags, "--tunnel-user", tunnelUser)
	}
	if readOnly {
		extraFlags = append(extraFlags, "-R")
	}

	if runtime.GOOS == "windows" {
		return buildWindowsTunnelLauncher(t, binaryPath, repositoryRoot, extraFlags)
	}

	scriptPath := filepath.Join(t.TempDir(), "svnserve-tunnel.sh")
	var line strings.Builder
	fmt.Fprintf(&line, "#!/bin/sh\nexec %s -t", shellQuote(binaryPath))
	for _, f := range extraFlags {
		fmt.Fprintf(&line, " %s", shellQuote(f))
	}
	fmt.Fprintf(&line, " -r %s\n", shellQuote(repositoryRoot))
	if err := os.WriteFile(scriptPath, []byte(line.String()), 0o700); err != nil { //nolint:gosec // executable tunnel wrapper
		t.Fatalf("write Unix tunnel script: %v", err)
	}
	return formatSVNSSHPath(scriptPath)
}

func buildWindowsTunnelLauncher(t testing.TB, binaryPath, repositoryRoot string, extraFlags []string) string {
	t.Helper()
	goBin := testutil.RequireTool(t, "go", "GOSVN_GO")
	fixedArgs := append([]string{"-t"}, extraFlags...)
	fixedArgs = append(fixedArgs, "-r", repositoryRoot)

	var src strings.Builder
	src.WriteString("package main\nimport (\n\t\"errors\"\n\t\"os\"\n\t\"os/exec\"\n)\nfunc main() {\n")
	fmt.Fprintf(&src, "\tcmd := exec.Command(%q", binaryPath)
	for _, a := range fixedArgs {
		fmt.Fprintf(&src, ", %q", a)
	}
	src.WriteString(")\n\tcmd.Stdin = os.Stdin\n\tcmd.Stdout = os.Stdout\n\tcmd.Stderr = os.Stderr\n")
	src.WriteString("\tif err := cmd.Run(); err != nil {\n\t\tvar exitErr *exec.ExitError\n\t\tif errors.As(err, &exitErr) {\n\t\t\tos.Exit(exitErr.ExitCode())\n\t\t}\n\t\tos.Exit(1)\n\t}\n}\n")

	workDir := t.TempDir()
	srcPath := filepath.Join(workDir, "main.go")
	if err := os.WriteFile(srcPath, []byte(src.String()), 0o600); err != nil {
		t.Fatalf("write Windows tunnel launcher source: %v", err)
	}
	exePath := filepath.Join(workDir, "svnserve-tunnel.exe")
	cmd := exec.CommandContext(t.Context(), goBin, "build", "-o", exePath, srcPath) //nolint:gosec // compiles local test tunnel wrapper
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build Windows tunnel launcher: %v\n%s", err, out)
	}
	return formatSVNSSHPath(exePath)
}

func formatSVNSSHPath(path string) string {
	slash := filepath.ToSlash(path)
	if !strings.ContainsAny(slash, " \t'\"") {
		return slash
	}
	return `"` + strings.ReplaceAll(slash, `"`, `\"`) + `"`
}

func waitForNonEmptyFile(path string, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = defaultStartupTimeout
	}
	deadline := time.Now().Add(timeout)
	for {
		raw, err := os.ReadFile(path) //nolint:gosec // test harness PID file path
		if err == nil && len(strings.TrimSpace(string(raw))) > 0 {
			return nil
		}
		if time.Now().After(deadline) {
			if err != nil {
				return fmt.Errorf("read %s: %w", path, err)
			}
			return fmt.Errorf("%s remained empty after %s", path, timeout)
		}
		time.Sleep(processPollInterval)
	}
}

func (opts *SvnserveSuiteOptions) applyDefaults() {
	if opts.Host == "" {
		opts.Host = "127.0.0.1"
	}
	if opts.Realm == "" {
		opts.Realm = defaultSubversionRealm
	}
	if opts.AnonymousAccess == "" {
		opts.AnonymousAccess = AccessRead
	}
	if opts.AuthenticatedAccess == "" {
		opts.AuthenticatedAccess = AccessWrite
	}
}

func validateSvnserveSuiteOptions(opts SvnserveSuiteOptions) error {
	if strings.ContainsAny(opts.Host, "\x00\r\n\t ") {
		return fmt.Errorf("invalid svnserve host %q", opts.Host)
	}
	if strings.ContainsAny(opts.Realm, "\x00\r\n") {
		return fmt.Errorf("invalid svnserve realm %q", opts.Realm)
	}
	if err := validateAccess(opts.AnonymousAccess); err != nil {
		return err
	}
	if err := validateAccess(opts.AuthenticatedAccess); err != nil {
		return err
	}
	if err := validateSvnserveUsers(opts.Users); err != nil {
		return err
	}
	if err := validateSvnserveLimits(opts); err != nil {
		return err
	}
	for _, repoName := range opts.RepoNames {
		if repoName == "" || strings.ContainsAny(repoName, "\x00\r\n/\\") || repoName == "." || repoName == ".." {
			return fmt.Errorf("invalid repository name %q", repoName)
		}
	}
	return nil
}

func validateSvnserveUsers(users map[string]string) error {
	for u, pw := range users {
		if u == "" || strings.TrimSpace(u) != u || strings.ContainsAny(u, "\x00\r\n \t:=[]#;") {
			return fmt.Errorf("invalid svnserve username %q", u)
		}
		if strings.ContainsAny(pw, "\x00\r\n") {
			return fmt.Errorf("invalid password for user %q", u)
		}
	}
	return nil
}

func validateSvnserveLimits(opts SvnserveSuiteOptions) error {
	if opts.CompressionLevel != nil && (*opts.CompressionLevel < minSvnserveCompression || *opts.CompressionLevel > maxSvnserveCompression) {
		return fmt.Errorf("compression level %d out of range [0, 9]", *opts.CompressionLevel)
	}
	if opts.SingleThread && opts.MaxThreads > 0 {
		return errors.New("SingleThread and MaxThreads are mutually exclusive")
	}
	if opts.MaxThreads < 0 || opts.MaxAuthAttempts < 0 || opts.HandshakeTimeout < 0 || opts.IdleTimeout < 0 || opts.WriteTimeout < 0 {
		return errors.New("svnserve thread/auth/timeout limits must not be negative")
	}
	return nil
}

// CompileDualSvnserveConfigs validates opts, writes side-specific passwd, authz,
// and svnserve.conf files (either shared --config-file or per-repository conf/),
// and builds matching Apache svnserve and gosvnserve CLI argument vectors.
func CompileDualSvnserveConfigs(
	apacheWorkDir, apacheReposRoot, goWorkDir, goReposRoot string,
	apachePort, goPort string,
	opts SvnserveSuiteOptions,
) (CompiledSvnserveArtifacts, error) {
	opts.applyDefaults()
	if err := validateSvnserveSuiteOptions(opts); err != nil {
		return CompiledSvnserveArtifacts{}, err
	}

	passwdContent := renderSvnservePasswd(opts.Users)
	apFiles, err := writeSideSvnserveFiles(apacheWorkDir, apacheReposRoot, passwdContent, opts)
	if err != nil {
		return CompiledSvnserveArtifacts{}, fmt.Errorf("apache svnserve config: %w", err)
	}
	goFiles, err := writeSideSvnserveFiles(goWorkDir, goReposRoot, passwdContent, opts)
	if err != nil {
		return CompiledSvnserveArtifacts{}, fmt.Errorf("gosvnserve config: %w", err)
	}

	var goPIDPath, goLogPath string
	if opts.PIDFile {
		goPIDPath = filepath.Join(goWorkDir, "gosvnserve.pid")
	}
	if opts.LogFile {
		goLogPath = filepath.Join(goWorkDir, "gosvnserve.log")
	}

	return CompiledSvnserveArtifacts{
		SvnserveConf:     goFiles.confContent,
		PasswdContent:    passwdContent,
		ApacheConfigPath: apFiles.configPath,
		ApachePasswdPath: apFiles.passwdPath,
		ApacheAuthzPath:  apFiles.authzPath,
		GoConfigPath:     goFiles.configPath,
		GoPasswdPath:     goFiles.passwdPath,
		GoAuthzPath:      goFiles.authzPath,
		GoPIDPath:        goPIDPath,
		GoLogPath:        goLogPath,
		ApacheArgs:       buildCommonSvnserveArgs(opts, apacheReposRoot, apachePort, apFiles.configPath),
		GoArgs:           buildGosvnserveArgs(opts, goReposRoot, goPort, goFiles.configPath, goPIDPath, goLogPath),
	}, nil
}

type sideSvnserveFiles struct {
	confContent string
	configPath  string
	passwdPath  string
	authzPath   string
}

func renderSvnservePasswd(users map[string]string) string {
	var b strings.Builder
	b.WriteString("[users]\n")
	for _, u := range slices.Sorted(maps.Keys(users)) {
		fmt.Fprintf(&b, "%s = %s\n", u, users[u])
	}
	return b.String()
}

func renderSvnserveConf(opts SvnserveSuiteOptions, passwdRef, authzRef string) string {
	var b strings.Builder
	b.WriteString("[general]\n")
	fmt.Fprintf(&b, "anon-access = %s\n", opts.AnonymousAccess)
	fmt.Fprintf(&b, "auth-access = %s\n", opts.AuthenticatedAccess)
	fmt.Fprintf(&b, "realm = %s\n", opts.Realm)
	if passwdRef != "" {
		fmt.Fprintf(&b, "password-db = %s\n", passwdRef)
	}
	if authzRef != "" {
		fmt.Fprintf(&b, "authz-db = %s\n", authzRef)
	}
	return b.String()
}

func writeSideSvnserveFiles(workDir, reposRoot, passwdContent string, opts SvnserveSuiteOptions) (sideSvnserveFiles, error) {
	if err := os.MkdirAll(workDir, 0o750); err != nil {
		return sideSvnserveFiles{}, fmt.Errorf("mkdir %s: %w", workDir, err)
	}
	var out sideSvnserveFiles
	if len(opts.Users) > 0 {
		out.passwdPath = filepath.Join(workDir, "passwd")
		if err := os.WriteFile(out.passwdPath, []byte(passwdContent), 0o600); err != nil {
			return sideSvnserveFiles{}, fmt.Errorf("write passwd: %w", err)
		}
	}
	if opts.AuthzContent != "" {
		out.authzPath = filepath.Join(workDir, "authz")
		if err := os.WriteFile(out.authzPath, []byte(opts.AuthzContent), 0o600); err != nil {
			return sideSvnserveFiles{}, fmt.Errorf("write authz: %w", err)
		}
	}
	out.confContent = renderSvnserveConf(opts, out.passwdPath, out.authzPath)
	if opts.UseSharedConfigFile {
		out.configPath = filepath.Join(workDir, "svnserve.conf")
		if err := os.WriteFile(out.configPath, []byte(out.confContent), 0o600); err != nil {
			return sideSvnserveFiles{}, fmt.Errorf("write shared svnserve.conf: %w", err)
		}
		return out, nil
	}
	targets, err := resolveSvnserveRepoTargets(reposRoot, opts.RepoNames)
	if err != nil {
		return sideSvnserveFiles{}, err
	}
	for _, repoDir := range targets {
		confDir := filepath.Join(repoDir, "conf")
		if err := os.MkdirAll(confDir, 0o750); err != nil {
			return sideSvnserveFiles{}, fmt.Errorf("mkdir %s: %w", confDir, err)
		}
		if err := os.WriteFile(filepath.Join(confDir, "svnserve.conf"), []byte(out.confContent), 0o600); err != nil {
			return sideSvnserveFiles{}, fmt.Errorf("write repo svnserve.conf: %w", err)
		}
	}
	return out, nil
}

func resolveSvnserveRepoTargets(reposRoot string, explicit []string) ([]string, error) {
	if len(explicit) > 0 {
		out := make([]string, 0, len(explicit))
		for _, name := range explicit {
			out = append(out, filepath.Join(reposRoot, name))
		}
		return out, nil
	}
	if _, err := os.Stat(filepath.Join(reposRoot, "format")); err == nil {
		return []string{reposRoot}, nil
	}
	entries, err := os.ReadDir(reposRoot)
	if err != nil {
		return nil, fmt.Errorf("read repos root %s: %w", reposRoot, err)
	}
	var out []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		candidate := filepath.Join(reposRoot, entry.Name())
		if _, statErr := os.Stat(filepath.Join(candidate, "format")); statErr == nil {
			out = append(out, candidate)
		}
	}
	return out, nil
}

func buildCommonSvnserveArgs(opts SvnserveSuiteOptions, reposRoot, port, sharedCfgPath string) []string {
	args := []string{
		"--foreground", "-d",
		"--listen-host", opts.Host,
		"--listen-port", port,
		"-r", reposRoot,
	}
	if opts.ReadOnly {
		args = append(args, "-R")
	}
	if sharedCfgPath != "" {
		args = append(args, "--config-file", sharedCfgPath)
	}
	if opts.CompressionLevel != nil {
		args = append(args, "-c", strconv.Itoa(*opts.CompressionLevel))
	}
	return args
}

func buildGosvnserveArgs(opts SvnserveSuiteOptions, reposRoot, port, sharedCfgPath, pidPath, logPath string) []string {
	args := buildCommonSvnserveArgs(opts, reposRoot, port, sharedCfgPath)
	if opts.SingleThread {
		args = append(args, "--single-thread")
	} else if opts.MaxThreads > 0 {
		args = append(args, "-T", "--max-threads", strconv.Itoa(opts.MaxThreads))
	}
	if opts.MaxRequestMiB > 0 {
		args = append(args, "--max-request-size", strconv.FormatUint(opts.MaxRequestMiB, 10))
	}
	if opts.MaxResponseMiB > 0 {
		args = append(args, "--max-response-size", strconv.FormatUint(opts.MaxResponseMiB, 10))
	}
	if opts.HandshakeTimeout > 0 {
		args = append(args, "--handshake-timeout", opts.HandshakeTimeout.String())
	}
	if opts.IdleTimeout > 0 {
		args = append(args, "--idle-timeout", opts.IdleTimeout.String())
	}
	if opts.WriteTimeout > 0 {
		args = append(args, "--write-timeout", opts.WriteTimeout.String())
	}
	if opts.MaxAuthAttempts > 0 {
		args = append(args, "--max-auth-attempts", strconv.Itoa(opts.MaxAuthAttempts))
	}
	if pidPath != "" {
		args = append(args, "--pid-file", pidPath)
	}
	if logPath != "" {
		args = append(args, "--log-file", logPath)
	}
	return args
}

// StartGosvnserve launches a compiled gosvnserve binary on a reserved loopback
// port and waits for TCP readiness.
func StartGosvnserve(t testing.TB, binPath, reposRoot string, opts SvnserveSuiteOptions) (*Gosvnserve, CompiledSvnserveArtifacts) {
	t.Helper()
	if binPath == "" {
		binPath = BuildGosvnserveBinary(t)
	}
	opts.applyDefaults()
	reposRoot = absoluteDirectory(t, reposRoot)
	address, port, err := reserveAddress(opts.Host)
	if err != nil {
		t.Fatalf("reserve gosvnserve address: %v", err)
	}
	workDir := t.TempDir()
	artifacts, err := CompileDualSvnserveConfigs(t.TempDir(), reposRoot, workDir, reposRoot, port, port, opts)
	if err != nil {
		t.Fatalf("compile gosvnserve config: %v", err)
	}
	t0 := time.Now()
	proc := startProcess(t, binPath, artifacts.GoArgs...)
	if err := proc.waitForTCP(address, opts.StartupTimeout); err != nil {
		_ = proc.stop()
		t.Fatalf("start gosvnserve: %v", err)
	}
	if artifacts.GoPIDPath != "" {
		if err := waitForNonEmptyFile(artifacts.GoPIDPath, opts.StartupTimeout); err != nil {
			_ = proc.stop()
			t.Fatalf("wait for gosvnserve PID file %s: %v", artifacts.GoPIDPath, err)
		}
	}
	if opts.Perf != nil {
		opts.Perf.RecordTarget("Daemon:Startup", time.Since(t0), 0)
	}
	return &Gosvnserve{
		URL:     "svn://" + address,
		Address: address,
		PIDPath: artifacts.GoPIDPath,
		LogPath: artifacts.GoLogPath,
		process: proc,
		perf:    opts.Perf,
	}, artifacts
}

// Output returns combined stdout/stderr emitted by gosvnserve so far.
func (g *Gosvnserve) Output() string {
	if g == nil || g.process == nil {
		return ""
	}
	return g.process.output.String()
}

// StopGraceful stops gosvnserve via its process-tree reaper and verifies a
// clean zero exit on Unix.
func (g *Gosvnserve) StopGraceful() error {
	if g == nil || g.process == nil {
		return nil
	}
	t0 := time.Now()
	stopErr := g.process.stop()
	if g.perf != nil {
		g.perf.RecordTarget("Daemon:Shutdown", time.Since(t0), 0)
	}
	if stopErr != nil {
		return stopErr
	}
	g.process.mu.Lock()
	procErr := g.process.err
	g.process.mu.Unlock()
	if procErr != nil && runtime.GOOS != "windows" {
		return fmt.Errorf("gosvnserve exited with error on SIGTERM: %w (output: %s)", procErr, g.Output())
	}
	return nil
}

// Close stops gosvnserve if it is still running.
func (g *Gosvnserve) Close() {
	if g != nil && g.process != nil {
		_ = g.process.stop()
	}
}

// StartDualSvnserveDaemons launches paired Apache svnserve and gosvnserve
// subprocesses from a single declarative SvnserveSuiteOptions specification.
func StartDualSvnserveDaemons(t testing.TB, apacheReposRoot, goReposRoot string, opts SvnserveSuiteOptions) *DualSvnserveDaemons {
	t.Helper()
	if opts.ApacheSvnservePath == "" {
		opts.ApacheSvnservePath = testutil.RequireTool(t, "svnserve", "GOSVN_SVNSERVE")
	}
	if opts.GosvnserveBinary == "" {
		opts.GosvnserveBinary = BuildGosvnserveBinary(t)
	}
	opts.applyDefaults()
	apacheReposRoot = absoluteDirectory(t, apacheReposRoot)
	goReposRoot = absoluteDirectory(t, goReposRoot)

	perf := opts.Perf
	if perf == nil {
		perf = testutil.NewParityPerfTracker(t.Name(), defaultSvnserveOracleName, defaultSvnserveTargetName)
		perf.AttachCleanup(t)
	}

	apAddr, apPort, err := reserveAddress(opts.Host)
	if err != nil {
		t.Fatalf("reserve Apache svnserve address: %v", err)
	}
	goAddr, goPort, err := reserveAddress(opts.Host)
	if err != nil {
		t.Fatalf("reserve gosvnserve address: %v", err)
	}

	artifacts, err := CompileDualSvnserveConfigs(t.TempDir(), apacheReposRoot, t.TempDir(), goReposRoot, apPort, goPort, opts)
	if err != nil {
		t.Fatalf("compile dual svnserve configs: %v", err)
	}

	apT0 := time.Now()
	apProc := startProcess(t, opts.ApacheSvnservePath, artifacts.ApacheArgs...)
	if err := apProc.waitForTCP(apAddr, opts.StartupTimeout); err != nil {
		_ = apProc.stop()
		t.Fatalf("start Apache svnserve: %v", err)
	}
	apStartup := time.Since(apT0)

	goT0 := time.Now()
	goProc := startProcess(t, opts.GosvnserveBinary, artifacts.GoArgs...)
	if err := goProc.waitForTCP(goAddr, opts.StartupTimeout); err != nil {
		_ = goProc.stop()
		t.Fatalf("start gosvnserve: %v", err)
	}
	goStartup := time.Since(goT0)
	perf.RecordPair("Daemon:Startup", apStartup, goStartup, 0)

	return &DualSvnserveDaemons{
		ApacheRoot: apacheReposRoot,
		GoRoot:     goReposRoot,
		Apache: &Svnserve{
			URL:     "svn://" + apAddr,
			Address: apAddr,
			process: apProc,
		},
		Gosvn: &Gosvnserve{
			URL:     "svn://" + goAddr,
			Address: goAddr,
			PIDPath: artifacts.GoPIDPath,
			LogPath: artifacts.GoLogPath,
			process: goProc,
			perf:    perf,
		},
		Artifacts: artifacts,
		Perf:      perf,
	}
}
