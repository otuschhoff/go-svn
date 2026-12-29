package servers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/internal/testutil"
)

// LocationMode selects one of gosvn-httpd's --locations access policies and its
// 1:1 Apache httpd + mod_dav_svn + mod_authz_svn directive translation.
type LocationMode string

const (
	LocationModeAnonymous           LocationMode = "anonymous"
	LocationModeMixed               LocationMode = "mixed"
	LocationModeNoAuthWhenAnonymous LocationMode = "no-auth-when-anonymous"
	LocationModeUser                LocationMode = "user"
	LocationModeAnonymousOff        LocationMode = "anonymous-off"
	LocationModeGroup               LocationMode = "group"
	LocationModeAny                 LocationMode = "any"
	LocationModeAll                 LocationMode = "all"
	LocationModePlain               LocationMode = "plain"

	defaultSubversionRealm = "Subversion Repository"
	gracefulStopTimeout    = 5 * time.Second
)

// ExtraMountKind selects SVNParentPath ("parent") vs SVNPath ("repo") for
// CLI-level --location mounts.
type ExtraMountKind string

const (
	ExtraMountParent ExtraMountKind = "parent"
	ExtraMountRepo   ExtraMountKind = "repo"
)

// ExtraMountSpec describes a repeatable --location /prefix=parent:DIR or
// /prefix=repo:DIR CLI mount and its corresponding Apache <Location> block.
// Relative Dir paths resolve independently against each side's repositories
// root (apacheReposRoot vs goReposRoot); ApacheDir and GoDir may also be
// provided explicitly when side-specific absolute paths are required.
type ExtraMountSpec struct {
	Prefix    string
	Kind      ExtraMountKind
	Dir       string
	ApacheDir string
	GoDir     string
}

func (em ExtraMountSpec) resolveDir(reposRoot, explicit string) string {
	if explicit != "" {
		return explicit
	}
	return filepath.Join(reposRoot, em.Dir)
}

// DaemonLocationSpec describes one multi-location entry in gosvn-httpd's
// --locations JSON file and its equivalent Apache httpd <Location> / Alias block.
type DaemonLocationSpec struct {
	Prefix            string
	ParentSide        string // Optional override; defaults to side's RepositoriesRoot.
	Mode              LocationMode
	AuthzFile         string
	Group             string
	Header            string
	Value             string
	Lowercase         bool
	ListParentPath    bool
	DenyRecursiveRoot bool
}

// DaemonRedirectSpec describes an HTTP redirect rule compiled to both
// gosvn-httpd Redirects JSON and Apache mod_alias RedirectMatch.
type DaemonRedirectSpec struct {
	From   string
	To     string
	Status int
}

// DaemonSuiteOptions configures a paired Apache httpd + mod_dav_svn and
// gosvn-httpd conformance topology from a single declarative specification.
type DaemonSuiteOptions struct {
	HTTPDPath        string
	ModuleDir        string
	GosvnHTTPDBinary string
	Host             string
	Realm            string
	MountPrefix      string
	SingleRepoName   string // When non-empty, mounts SingleRepoName via SVNPath / --root-path instead of SVNParentPath.
	RequireUser      bool
	DisableV2        bool
	TLS              bool
	BulkUpdates      BulkUpdates
	MaxRequestMiB    uint64
	MaxConcurrent    int
	AuthzContent     string
	Users            map[string]string
	Groups           map[string][]string
	ExtraMounts      []ExtraMountSpec
	Locations        []DaemonLocationSpec
	Redirects        []DaemonRedirectSpec
	StartupTimeout   time.Duration
	Perf             *testutil.ParityPerfTracker
}

// CompiledDaemonArtifacts holds the rendered configuration files and CLI
// arguments for one paired daemon topology.
type CompiledDaemonArtifacts struct {
	ApacheConfig     string
	ApachePasswdPath string
	ApacheGroupPath  string
	ApacheAuthzPath  string
	GoPasswdPath     string
	GoGroupPath      string
	GoAuthzPath      string
	GoLocationsPath  string
	GoLocationsJSON  string
	GoArgs           []string
}

// GosvnHTTPD represents a running gosvn-httpd child process in E2E tests.
type GosvnHTTPD struct {
	URL             string
	Address         string
	CertificatePath string
	KeyPath         string
	PasswdPath      string
	GroupPath       string
	AuthzPath       string
	LocationsPath   string
	process         *process
	perf            *testutil.ParityPerfTracker
}

// DualHTTPDDaemons holds a live Apache httpd + mod_dav_svn oracle alongside a
// live gosvn-httpd subprocess configured from the same DaemonSuiteOptions.
type DualHTTPDDaemons struct {
	ApacheRoot string
	GoRoot     string
	Apache     *HTTPD
	Gosvn      *GosvnHTTPD
	Artifacts  CompiledDaemonArtifacts
	Perf       *testutil.ParityPerfTracker
}

// BuildGosvnHTTPDBinary compiles ./cmd/gosvn-httpd with CGO_ENABLED=0 into a
// temporary executable for subprocess E2E conformance tests.
func BuildGosvnHTTPDBinary(t testing.TB) string {
	t.Helper()
	goBin := testutil.RequireTool(t, "go", "GOSVN_GO")
	root := locateModuleRoot(t)
	exe := "gosvn-httpd"
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	outPath := filepath.Join(t.TempDir(), exe)
	cmd := exec.CommandContext(t.Context(), goBin, "build", "-o", outPath, "./cmd/gosvn-httpd") //nolint:gosec // test helper compiles local package
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build gosvn-httpd: %v\n%s", err, out)
	}
	return outPath
}

func locateModuleRoot(t testing.TB) string {
	t.Helper()
	_, src, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("locate httpd_locations.go")
	}
	root := filepath.Clean(filepath.Join(filepath.Dir(src), "..", "..", ".."))
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("locate module root from %s: %v", src, err)
	}
	return root
}

// StartGosvnHTTPD launches a compiled gosvn-httpd binary on a reserved loopback
// address and waits for HTTP/HTTPS readiness.
func StartGosvnHTTPD(t testing.TB, binPath string, tlsEnabled bool, readinessPath string, startupTimeout time.Duration, perf *testutil.ParityPerfTracker, extraArgs ...string) *GosvnHTTPD {
	t.Helper()
	if binPath == "" {
		binPath = BuildGosvnHTTPDBinary(t)
	}
	host := "127.0.0.1"
	address, _, err := reserveAddress(host)
	if err != nil {
		t.Fatalf("reserve gosvn-httpd address: %v", err)
	}
	var certPath, keyPath string
	scheme := "http"
	args := []string{"--listen", address}
	if tlsEnabled {
		scheme = "https"
		certPath, keyPath = writeTestCertificate(t, t.TempDir(), host)
		args = append(args, "--tls-cert", certPath, "--tls-key", keyPath)
	}
	args = append(args, extraArgs...)

	startT0 := time.Now()
	proc := startProcess(t, binPath, args...)
	if err := proc.waitForTCP(address, startupTimeout); err != nil {
		_ = proc.stop()
		t.Fatalf("start gosvn-httpd: %v", err)
	}
	if readinessPath == "" {
		readinessPath = "/"
	}
	readyURL := (&url.URL{Scheme: scheme, Host: address, Path: readinessPath}).String()
	timeout := startupTimeout
	if timeout <= 0 {
		timeout = defaultStartupTimeout
	}
	waitCtx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	if err := waitForHTTP(waitCtx, readyURL); err != nil {
		_ = proc.stop()
		t.Fatalf("wait for gosvn-httpd HTTP readiness (%s): %v\noutput:\n%s", readyURL, err, proc.output.String())
	}
	if perf != nil {
		perf.RecordTarget("Daemon:Startup", time.Since(startT0), 0)
	}

	baseURL := (&url.URL{Scheme: scheme, Host: address}).String()
	return &GosvnHTTPD{
		URL:             baseURL,
		Address:         address,
		CertificatePath: certPath,
		KeyPath:         keyPath,
		process:         proc,
		perf:            perf,
	}
}

// Output returns combined stdout/stderr emitted by gosvn-httpd so far.
func (g *GosvnHTTPD) Output() string {
	if g == nil || g.process == nil {
		return ""
	}
	return g.process.output.String()
}

// StopGraceful sends SIGTERM (or terminates the process tree on Windows) and
// verifies that gosvn-httpd drains cleanly within timeout, always finalizing
// the underlying process tree (reaping child process groups on Unix and
// closing the Job Object handle after process rundown on Windows).
func (g *GosvnHTTPD) StopGraceful(timeout time.Duration) error {
	if g == nil || g.process == nil {
		return nil
	}
	if timeout <= 0 {
		timeout = gracefulStopTimeout
	}
	t0 := time.Now()
	var drainErr error
	g.process.once.Do(func() {
		if runtime.GOOS == "windows" {
			g.process.stopErr = g.process.tree.terminate(g.process.done, g.process.cancel)
			return
		}
		if g.process.cmd != nil && g.process.cmd.Process != nil {
			_ = g.process.cmd.Process.Signal(syscall.SIGTERM)
		} else {
			g.process.cancel()
		}
		select {
		case <-g.process.done:
			g.process.mu.Lock()
			procErr := g.process.err
			g.process.mu.Unlock()
			if procErr != nil {
				drainErr = fmt.Errorf("gosvn-httpd exited with error on SIGTERM: %w (output: %s)", procErr, g.process.output.String())
			}
		case <-time.After(timeout):
			drainErr = fmt.Errorf("gosvn-httpd did not drain within %s", timeout)
		}
		g.process.stopErr = g.process.tree.terminate(g.process.done, g.process.cancel)
	})
	if g.perf != nil {
		g.perf.RecordTarget("Daemon:Shutdown", time.Since(t0), 0)
	}
	return errors.Join(drainErr, g.process.stopErr)
}

// Close stops gosvn-httpd if it is still running.
func (g *GosvnHTTPD) Close() {
	if g != nil && g.process != nil {
		_ = g.process.stop()
	}
}

func (opts *DaemonSuiteOptions) applyDefaults() {
	if opts.Host == "" {
		opts.Host = "127.0.0.1"
	}
	if opts.Realm == "" {
		opts.Realm = defaultSubversionRealm
	}
	if opts.MountPrefix == "" && len(opts.Locations) == 0 && len(opts.ExtraMounts) == 0 {
		opts.MountPrefix = "/svn"
	}
	if opts.BulkUpdates == "" {
		opts.BulkUpdates = BulkUpdatesPrefer
	}
	if opts.StartupTimeout <= 0 {
		opts.StartupTimeout = defaultStartupTimeout
	}
}

func (opts DaemonSuiteOptions) validate() error {
	if strings.ContainsAny(opts.Realm+opts.Host+opts.MountPrefix, "\r\n\"") {
		return errors.New("daemon options must not contain CR, LF, or quotes")
	}
	switch opts.BulkUpdates {
	case BulkUpdatesOn, BulkUpdatesOff, BulkUpdatesPrefer:
	default:
		return fmt.Errorf("unsupported BulkUpdates %q", opts.BulkUpdates)
	}
	if err := validateUsersAndGroups(opts.Users, opts.Groups); err != nil {
		return err
	}
	for _, em := range opts.ExtraMounts {
		validSideDirs := em.ApacheDir != "" && em.GoDir != ""
		validRelDir := em.Dir != "" && !filepath.IsAbs(em.Dir) && em.ApacheDir == "" && em.GoDir == ""
		if !strings.HasPrefix(em.Prefix, "/") ||
			strings.ContainsAny(em.Prefix+em.Dir+em.ApacheDir+em.GoDir, "\r\n\"") ||
			(em.Kind != ExtraMountParent && em.Kind != ExtraMountRepo) ||
			(!validSideDirs && !validRelDir) {
			return fmt.Errorf("invalid extra mount %+v", em)
		}
	}
	for _, loc := range opts.Locations {
		if err := validateDaemonLocationSpec(loc, len(opts.Users) > 0, len(opts.Groups) > 0); err != nil {
			return err
		}
	}
	return validateDaemonRedirects(opts.Redirects)
}

func validateUsersAndGroups(users map[string]string, groups map[string][]string) error {
	for u, p := range users {
		if u == "" || strings.ContainsAny(u+p, "\r\n") {
			return fmt.Errorf("invalid user credentials for %q", u)
		}
	}
	for g, members := range groups {
		if g == "" || strings.ContainsAny(g, " \t\r\n:") {
			return fmt.Errorf("invalid group name %q", g)
		}
		for _, m := range members {
			if m == "" || strings.ContainsAny(m, " \t\r\n") {
				return fmt.Errorf("invalid member %q in group %q", m, g)
			}
		}
	}
	return nil
}

func validateDaemonRedirects(redirects []DaemonRedirectSpec) error {
	for _, redir := range redirects {
		if !strings.HasPrefix(redir.From, "/") || !strings.HasPrefix(redir.To, "/") {
			return fmt.Errorf("invalid redirect %+v", redir)
		}
		switch redir.Status {
		case 301, 302, 307, 308:
		default:
			return fmt.Errorf("unsupported redirect status %d", redir.Status)
		}
	}
	return nil
}

func validateDaemonLocationSpec(loc DaemonLocationSpec, hasUsers, hasGroups bool) error {
	if !strings.HasPrefix(loc.Prefix, "/") || strings.ContainsAny(loc.Prefix+loc.AuthzFile+loc.Header+loc.Value, "\r\n\"") {
		return fmt.Errorf("invalid location %q", loc.Prefix)
	}
	switch loc.Mode {
	case LocationModePlain, LocationModeAnonymous:
		return nil
	case LocationModeMixed, LocationModeNoAuthWhenAnonymous, LocationModeUser, LocationModeAnonymousOff:
		if !hasUsers {
			return fmt.Errorf("location %s (%s) requires Users", loc.Prefix, loc.Mode)
		}
		return nil
	case LocationModeGroup:
		if !hasUsers || !hasGroups || loc.Group == "" {
			return fmt.Errorf("location %s (group) requires Users, Groups, and Group", loc.Prefix)
		}
		return nil
	case LocationModeAny, LocationModeAll:
		if !hasUsers || loc.Header == "" || loc.Value == "" {
			return fmt.Errorf("location %s (%s) requires Users, Header, and Value", loc.Prefix, loc.Mode)
		}
		return nil
	default:
		return fmt.Errorf("unsupported location mode %q", loc.Mode)
	}
}

type gosvnJSONLocation struct {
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

type gosvnJSONRedirect struct {
	From   string `json:"From"`
	To     string `json:"To"`
	Status int    `json:"Status"`
}

type gosvnJSONConfig struct {
	Locations []gosvnJSONLocation `json:"Locations,omitempty"`
	Redirects []gosvnJSONRedirect `json:"Redirects,omitempty"`
}

// CompileDualDaemonConfigs writes side-isolated auth/group/authz/locations
// files under apacheWorkDir and goWorkDir and returns both the rendered Apache
// httpd.conf text and the exact gosvn-httpd CLI arguments.
func CompileDualDaemonConfigs(
	t testing.TB,
	apacheWorkDir, apacheReposRoot string,
	goWorkDir, goReposRoot string,
	apacheAddr, apacheCert, apacheKey string,
	apacheModules []string,
	opts DaemonSuiteOptions,
) (CompiledDaemonArtifacts, error) {
	t.Helper()
	opts.applyDefaults()
	if err := opts.validate(); err != nil {
		return CompiledDaemonArtifacts{}, err
	}

	var out CompiledDaemonArtifacts
	if len(opts.Users) > 0 {
		out.ApachePasswdPath = filepath.Join(apacheWorkDir, "passwd")
		out.GoPasswdPath = filepath.Join(goWorkDir, "passwd")
		writeSuitePasswdFile(t, out.ApachePasswdPath, opts.Users)
		writeSuitePasswdFile(t, out.GoPasswdPath, opts.Users)
	}
	if len(opts.Groups) > 0 {
		out.ApacheGroupPath = filepath.Join(apacheWorkDir, "groups")
		out.GoGroupPath = filepath.Join(goWorkDir, "groups")
		content := formatApacheGroupFile(opts.Groups)
		if err := os.WriteFile(out.ApacheGroupPath, []byte(content), 0o600); err != nil {
			return CompiledDaemonArtifacts{}, fmt.Errorf("write apache group file: %w", err)
		}
		if err := os.WriteFile(out.GoGroupPath, []byte(content), 0o600); err != nil {
			return CompiledDaemonArtifacts{}, fmt.Errorf("write gosvn group file: %w", err)
		}
	}
	if opts.AuthzContent != "" {
		out.ApacheAuthzPath = filepath.Join(apacheWorkDir, "authz")
		out.GoAuthzPath = filepath.Join(goWorkDir, "authz")
		if err := os.WriteFile(out.ApacheAuthzPath, []byte(opts.AuthzContent), 0o600); err != nil {
			return CompiledDaemonArtifacts{}, fmt.Errorf("write apache authz: %w", err)
		}
		if err := os.WriteFile(out.GoAuthzPath, []byte(opts.AuthzContent), 0o600); err != nil {
			return CompiledDaemonArtifacts{}, fmt.Errorf("write gosvn authz: %w", err)
		}
	}

	plainDir := filepath.Join(apacheWorkDir, "nodavroot")
	if err := os.MkdirAll(plainDir, 0o755); err != nil { //nolint:gosec // empty non-DAV directory for httpd Alias
		return CompiledDaemonArtifacts{}, fmt.Errorf("create plain alias dir: %w", err)
	}
	var dontDoThatPath string
	if hasDenyRecursiveLocation(opts.Locations) {
		dontDoThatPath = filepath.Join(apacheWorkDir, "dontdothat.conf")
		if err := os.WriteFile(dontDoThatPath, []byte("[recursive-actions]\n/ = deny\n"), 0o600); err != nil {
			return CompiledDaemonArtifacts{}, fmt.Errorf("write dontdothat config: %w", err)
		}
	}

	out.ApacheConfig = renderDualApacheConfig(
		apacheWorkDir, apacheReposRoot, plainDir, dontDoThatPath,
		apacheAddr, out.ApachePasswdPath, out.ApacheGroupPath, out.ApacheAuthzPath,
		apacheCert, apacheKey, apacheModules, opts,
	)

	goArgs, locJSON, locPath, err := buildGosvnDaemonArgs(goWorkDir, goReposRoot, out.GoPasswdPath, out.GoGroupPath, out.GoAuthzPath, opts)
	if err != nil {
		return CompiledDaemonArtifacts{}, err
	}
	out.GoArgs = goArgs
	out.GoLocationsJSON = locJSON
	out.GoLocationsPath = locPath
	return out, nil
}

func writeSuitePasswdFile(t testing.TB, path string, users map[string]string) {
	t.Helper()
	keys := slices.Sorted(maps.Keys(users))
	first := keys[0]
	extra := make(map[string]string, max(0, len(keys)-1))
	for _, k := range keys[1:] {
		extra[k] = users[k]
	}
	writeHTTPPasswordFile(t, path, HTTPDOptions{
		Auth:       HTTPAuthBasic,
		Username:   first,
		Password:   users[first],
		ExtraUsers: extra,
	})
}

func formatApacheGroupFile(groups map[string][]string) string {
	var b strings.Builder
	for _, g := range slices.Sorted(maps.Keys(groups)) {
		b.WriteString(g)
		b.WriteString(": ")
		b.WriteString(strings.Join(groups[g], " "))
		b.WriteByte('\n')
	}
	return b.String()
}

func hasDenyRecursiveLocation(locs []DaemonLocationSpec) bool {
	for _, loc := range locs {
		if loc.DenyRecursiveRoot {
			return true
		}
	}
	return false
}

func buildGosvnDaemonArgs(goWorkDir, goReposRoot, passwdPath, groupPath, authzPath string, opts DaemonSuiteOptions) ([]string, string, string, error) {
	args := buildGosvnBaseCLIArgs(goReposRoot, passwdPath, authzPath, opts)
	if len(opts.Locations) == 0 && len(opts.Redirects) == 0 {
		return args, "", "", nil
	}
	cfg := marshalGosvnLocationsConfig(goReposRoot, groupPath, opts)
	rawJSON, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, "", "", fmt.Errorf("marshal locations.json: %w", err)
	}
	locPath := filepath.Join(goWorkDir, "locations.json")
	if err := os.WriteFile(locPath, rawJSON, 0o600); err != nil {
		return nil, "", "", fmt.Errorf("write locations.json: %w", err)
	}
	args = append(args, "--locations", locPath)
	return args, string(rawJSON), locPath, nil
}

func buildGosvnBaseCLIArgs(goReposRoot, passwdPath, authzPath string, opts DaemonSuiteOptions) []string {
	var args []string
	if opts.MountPrefix != "" {
		args = append(args, "--mount-path", opts.MountPrefix)
		if opts.SingleRepoName != "" {
			args = append(args, "--root-path", filepath.Join(goReposRoot, opts.SingleRepoName))
		} else {
			args = append(args, "--parent-path", goReposRoot)
		}
	}
	for _, em := range opts.ExtraMounts {
		args = append(args, "--location", fmt.Sprintf("%s=%s:%s", em.Prefix, em.Kind, em.resolveDir(goReposRoot, em.GoDir)))
	}
	if passwdPath != "" {
		args = append(args, "--password-file", passwdPath)
		if opts.RequireUser {
			args = append(args, "--require-user")
		}
	}
	if authzPath != "" {
		args = append(args, "--authz-file", authzPath)
	}
	if opts.DisableV2 {
		args = append(args, "--disable-v2")
	}
	if opts.MaxRequestMiB > 0 {
		args = append(args, "--max-request-size", strconv.FormatUint(opts.MaxRequestMiB, 10))
	}
	if opts.MaxConcurrent > 0 {
		args = append(args, "--max-concurrent-requests", strconv.Itoa(opts.MaxConcurrent))
	}
	return args
}

func marshalGosvnLocationsConfig(goReposRoot, groupPath string, opts DaemonSuiteOptions) gosvnJSONConfig {
	var cfg gosvnJSONConfig
	cfg.Locations = make([]gosvnJSONLocation, 0, len(opts.Locations))
	for _, loc := range opts.Locations {
		jLoc := gosvnJSONLocation{
			Prefix:            loc.Prefix,
			Mode:              string(loc.Mode),
			AuthzFile:         loc.AuthzFile,
			Group:             loc.Group,
			Header:            loc.Header,
			Value:             loc.Value,
			Lowercase:         loc.Lowercase,
			ListParentPath:    loc.ListParentPath,
			DenyRecursiveRoot: loc.DenyRecursiveRoot,
		}
		if loc.Mode != LocationModePlain {
			jLoc.Parent = goReposRoot
			if loc.ParentSide != "" {
				jLoc.Parent = loc.ParentSide
			}
		}
		if loc.Mode == LocationModeGroup {
			jLoc.GroupFile = groupPath
		}
		cfg.Locations = append(cfg.Locations, jLoc)
	}
	cfg.Redirects = make([]gosvnJSONRedirect, 0, len(opts.Redirects))
	for _, redir := range opts.Redirects {
		cfg.Redirects = append(cfg.Redirects, gosvnJSONRedirect(redir))
	}
	return cfg
}

func renderDualApacheConfig(
	serverRoot, reposRoot, plainDir, dontDoThatPath string,
	address, passwdPath, groupPath, authzPath string,
	certPath, keyPath string,
	modules []string,
	opts DaemonSuiteOptions,
) string {
	var b strings.Builder
	fmt.Fprintf(&b, "ServerRoot %s\n", directiveQuote(serverRoot))
	fmt.Fprintf(&b, "ServerName %s\n", opts.Host)
	fmt.Fprintf(&b, "Listen %s\n", address)
	fmt.Fprintf(&b, "PidFile %s\n", directiveQuote(filepath.Join(serverRoot, "httpd.pid")))
	fmt.Fprintf(&b, "ErrorLog %s\n", directiveQuote(filepath.Join(serverRoot, "error.log")))
	b.WriteString("LogLevel warn\n")
	for _, mod := range modules {
		b.WriteString(mod)
		b.WriteByte('\n')
	}
	if opts.TLS {
		b.WriteString("SSLEngine On\nSSLSessionCache none\n")
		fmt.Fprintf(&b, "SSLCertificateFile %s\n", directiveQuote(certPath))
		fmt.Fprintf(&b, "SSLCertificateKeyFile %s\n", directiveQuote(keyPath))
	}

	for _, redir := range opts.Redirects {
		fmt.Fprintf(&b, "RedirectMatch %d ^%s(.*)$ %s$1\n",
			redir.Status, regexp.QuoteMeta(redir.From), redir.To)
	}

	if opts.MountPrefix != "" {
		writeApachePrimaryMount(&b, opts.MountPrefix, reposRoot, passwdPath, authzPath, opts)
	}
	for _, em := range opts.ExtraMounts {
		writeApacheExtraMount(&b, em, reposRoot, passwdPath, authzPath, opts)
	}
	hasPlain := false
	for _, loc := range opts.Locations {
		if loc.Mode == LocationModePlain {
			hasPlain = true
			fmt.Fprintf(&b, "Alias %s %s\n", loc.Prefix, directiveQuote(plainDir))
			continue
		}
		parent := reposRoot
		if loc.ParentSide != "" {
			parent = loc.ParentSide
		}
		writeApacheLocationBlock(&b, loc, parent, dontDoThatPath, passwdPath, groupPath, authzPath, opts)
	}
	if hasPlain {
		fmt.Fprintf(&b, "<Directory %s>\n  AllowOverride none\n  Require all granted\n</Directory>\n", directiveQuote(plainDir))
	}
	return b.String()
}

func writeApachePrimaryMount(b *strings.Builder, prefix, reposRoot, passwdPath, authzPath string, opts DaemonSuiteOptions) {
	fmt.Fprintf(b, "<Location %s>\n  DAV svn\n", prefix)
	b.WriteString(davDirectives(opts.DisableV2, authzPath))
	if opts.SingleRepoName != "" {
		fmt.Fprintf(b, "  SVNPath %s\n", directiveQuote(filepath.Join(reposRoot, opts.SingleRepoName)))
	} else {
		// CLI --parent-path leaves ListParentPath false in gosvn-httpd; keep
		// Apache aligned and use JSON Locations with ListParentPath: true for
		// listing-enabled comparisons.
		fmt.Fprintf(b, "  SVNParentPath %s\n  SVNListParentPath Off\n", directiveQuote(reposRoot))
	}
	fmt.Fprintf(b, "  SVNAllowBulkUpdates %s\n", opts.BulkUpdates)
	writeApacheCLIAuthDirectives(b, passwdPath, opts.Realm, opts.RequireUser)
	b.WriteString("</Location>\n")
}

func writeApacheExtraMount(b *strings.Builder, em ExtraMountSpec, reposRoot, passwdPath, authzPath string, opts DaemonSuiteOptions) {
	fmt.Fprintf(b, "<Location %s>\n  DAV svn\n", em.Prefix)
	b.WriteString(davDirectives(opts.DisableV2, authzPath))
	dir := em.resolveDir(reposRoot, em.ApacheDir)
	if em.Kind == ExtraMountRepo {
		fmt.Fprintf(b, "  SVNPath %s\n", directiveQuote(dir))
	} else {
		fmt.Fprintf(b, "  SVNParentPath %s\n  SVNListParentPath Off\n", directiveQuote(dir))
	}
	fmt.Fprintf(b, "  SVNAllowBulkUpdates %s\n", opts.BulkUpdates)
	writeApacheCLIAuthDirectives(b, passwdPath, opts.Realm, opts.RequireUser)
	b.WriteString("</Location>\n")
}

func writeApacheCLIAuthDirectives(b *strings.Builder, passwdPath, realm string, requireUser bool) {
	if passwdPath == "" {
		b.WriteString("  Require all granted\n")
		return
	}
	fmt.Fprintf(b, "  AuthType Basic\n  AuthName %s\n  AuthUserFile %s\n  Require valid-user\n", directiveQuote(realm), directiveQuote(passwdPath))
	// Without --require-user, gosvn-httpd allows anonymous reads on readable
	// paths and converts anonymous authz 403 denials into 401 Basic challenges
	// while still challenging all anonymous writes unconditionally. Restricting
	// Satisfy Any to GET (which covers HEAD), PROPFIND, OPTIONS, and REPORT
	// matches basicWithVerifier even when authz grants "* = rw".
	if !requireUser {
		b.WriteString("  <Limit GET PROPFIND OPTIONS REPORT>\n    Satisfy Any\n  </Limit>\n")
	}
}

func writeApacheLocationBlock(
	b *strings.Builder,
	loc DaemonLocationSpec,
	parentDir, dontDoThatPath, passwdPath, groupPath, defaultAuthzPath string,
	opts DaemonSuiteOptions,
) {
	fmt.Fprintf(b, "<Location %s>\n  DAV svn\n", loc.Prefix)
	if opts.DisableV2 {
		b.WriteString("  SVNAdvertiseV2Protocol Off\n")
	}
	fmt.Fprintf(b, "  SVNParentPath %s\n", directiveQuote(parentDir))
	if loc.ListParentPath {
		b.WriteString("  SVNListParentPath On\n")
	} else {
		b.WriteString("  SVNListParentPath Off\n")
	}
	fmt.Fprintf(b, "  SVNAllowBulkUpdates %s\n", opts.BulkUpdates)

	authzSpec := defaultAuthzPath
	if loc.AuthzFile != "" {
		authzSpec = loc.AuthzFile
	}
	// Apache mod_authz_svn/INSTALL uses AuthzSVNAccessFile for both filesystem
	// paths and in-repository "^/..." URLs; AuthzSVNReposRelativeAccessFile
	// instead looks up relative filesystem paths under <repo>/conf.
	if authzSpec != "" {
		fmt.Fprintf(b, "  AuthzSVNAccessFile %s\n", directiveQuote(authzSpec))
	}
	if loc.Lowercase {
		b.WriteString("  AuthzForceUsernameCase Lower\n")
	}
	if loc.DenyRecursiveRoot && dontDoThatPath != "" {
		fmt.Fprintf(b, "  DontDoThatConfigFile %s\n", directiveQuote(dontDoThatPath))
	}
	if loc.Mode != LocationModeAnonymous && passwdPath != "" {
		fmt.Fprintf(b, "  AuthType Basic\n  AuthName %s\n  AuthUserFile %s\n", directiveQuote(opts.Realm), directiveQuote(passwdPath))
	}

	writeApacheLocationModeAuth(b, loc, groupPath)
	b.WriteString("</Location>\n")
}

func writeApacheLocationModeAuth(b *strings.Builder, loc DaemonLocationSpec, groupPath string) {
	switch loc.Mode {
	case LocationModeAnonymous:
		b.WriteString("  Require all granted\n")
	case LocationModeMixed:
		b.WriteString("  Require valid-user\n  Satisfy Any\n")
	case LocationModeNoAuthWhenAnonymous:
		b.WriteString("  Require valid-user\n  AuthzSVNNoAuthWhenAnonymousAllowed On\n  SVNPathAuthz On\n")
	case LocationModeUser:
		b.WriteString("  Require valid-user\n")
	case LocationModeAnonymousOff:
		b.WriteString("  Require valid-user\n  AuthzSVNAnonymous Off\n  SVNPathAuthz On\n")
	case LocationModeGroup:
		fmt.Fprintf(b, "  AuthGroupFile %s\n  Require group %s\n  AuthzSVNAuthoritative Off\n  SVNPathAuthz On\n",
			directiveQuote(groupPath), loc.Group)
	case LocationModeAny:
		fmt.Fprintf(b, "  AuthzSendForbiddenOnFailure On\n  Satisfy All\n  <RequireAny>\n    Require valid-user\n    Require expr req('%s') == '%s'\n  </RequireAny>\n",
			escapeSingleQuotes(loc.Header), escapeSingleQuotes(loc.Value))
	case LocationModeAll:
		fmt.Fprintf(b, "  AuthzSendForbiddenOnFailure On\n  Satisfy All\n  <RequireAll>\n    Require valid-user\n    Require expr req('%s') == '%s'\n  </RequireAll>\n",
			escapeSingleQuotes(loc.Header), escapeSingleQuotes(loc.Value))
	case LocationModePlain:
	}
}

func escapeSingleQuotes(s string) string {
	return strings.ReplaceAll(s, `'`, `\'`)
}

func discoverSuiteHTTPDModules(opts DaemonSuiteOptions) ([]string, string) {
	baseOpts := HTTPDOptions{
		Path:      opts.HTTPDPath,
		ModuleDir: opts.ModuleDir,
		TLS:       opts.TLS,
		AuthzFile: "needed",
	}
	if len(opts.Users) > 0 {
		baseOpts.Auth = HTTPAuthBasic
	} else {
		baseOpts.Auth = HTTPAuthNone
	}
	if opts.AuthzContent == "" && !hasLocationAuthz(opts.Locations) {
		baseOpts.AuthzFile = ""
	}
	loadDirectives, reason := discoverHTTPDModules(baseOpts)
	if reason != "" {
		return nil, reason
	}

	staticOut, _ := inspectHTTPD(opts.HTTPDPath, "-l")
	static := string(staticOut)
	versionOut, err := inspectHTTPD(opts.HTTPDPath, "-V")
	if err != nil {
		return nil, fmt.Sprintf("inspect httpd -V: %v", err)
	}
	dirs := apacheModuleDirectories(opts.HTTPDPath, opts.ModuleDir, string(versionOut))

	var extra []apacheModule
	if needsSatisfyCompat(opts) {
		extra = append(extra, apacheModule{identifier: "access_compat_module", filenames: []string{"mod_access_compat.so"}})
	}
	if len(opts.Groups) > 0 {
		extra = append(extra, apacheModule{identifier: "authz_groupfile_module", filenames: []string{"mod_authz_groupfile.so"}})
	}
	if len(opts.Redirects) > 0 || hasPlainLocation(opts.Locations) {
		extra = append(extra, apacheModule{identifier: "alias_module", filenames: []string{"mod_alias.so"}})
	}
	if hasDenyRecursiveLocation(opts.Locations) {
		extra = append(extra, apacheModule{identifier: "dontdothat_module", filenames: []string{"mod_dontdothat.so"}})
	}

	for _, mod := range extra {
		if containsStaticModule(static, strings.TrimSuffix(mod.filenames[0], ".so")) {
			continue
		}
		modPath, found := findFirstModule(dirs, mod.filenames)
		if !found {
			return nil, fmt.Sprintf("httpd module %s was not found; set GOSVN_HTTPD_MODULE_DIR", mod.filenames[0])
		}
		loadDirectives = append(loadDirectives, fmt.Sprintf("LoadModule %s %s", mod.identifier, directiveQuote(modPath)))
	}
	return loadDirectives, ""
}

func hasLocationAuthz(locs []DaemonLocationSpec) bool {
	for _, loc := range locs {
		if loc.AuthzFile != "" {
			return true
		}
	}
	return false
}

func needsSatisfyCompat(opts DaemonSuiteOptions) bool {
	if len(opts.Users) > 0 && !opts.RequireUser && (opts.MountPrefix != "" || len(opts.ExtraMounts) > 0) {
		return true
	}
	for _, loc := range opts.Locations {
		switch loc.Mode {
		case LocationModeMixed, LocationModeAny, LocationModeAll:
			return true
		case LocationModeAnonymous, LocationModeNoAuthWhenAnonymous, LocationModeUser,
			LocationModeAnonymousOff, LocationModeGroup, LocationModePlain:
		}
	}
	return false
}

func hasPlainLocation(locs []DaemonLocationSpec) bool {
	for _, loc := range locs {
		if loc.Mode == LocationModePlain {
			return true
		}
	}
	return false
}

// StartDualHTTPDDaemons compiles identical multi-location/redirect/auth specs
// and starts both Apache httpd + mod_dav_svn and gosvn-httpd side-by-side.
func StartDualHTTPDDaemons(t testing.TB, apacheReposRoot, goReposRoot string, opts DaemonSuiteOptions) *DualHTTPDDaemons {
	t.Helper()
	if opts.HTTPDPath == "" {
		opts.HTTPDPath = testutil.RequireTool(t, "httpd", "GOSVN_HTTPD")
	}
	opts.applyDefaults()
	if err := opts.validate(); err != nil {
		t.Fatal(err)
	}
	apacheReposRoot = absoluteDirectory(t, apacheReposRoot)
	goReposRoot = absoluteDirectory(t, goReposRoot)

	modules, reason := discoverSuiteHTTPDModules(opts)
	if reason != "" {
		t.Skip(reason)
	}

	apacheAddr, _, err := reserveAddress(opts.Host)
	if err != nil {
		t.Fatalf("reserve apache address: %v", err)
	}
	apacheWork := t.TempDir()
	if err = os.MkdirAll(filepath.Join(apacheWork, "logs"), 0o755); err != nil { //nolint:gosec // httpd worker directory
		t.Fatalf("create apache logs dir: %v", err)
	}
	goWork := t.TempDir()

	var apacheCert, apacheKey string
	if opts.TLS {
		apacheCert, apacheKey = writeTestCertificate(t, apacheWork, opts.Host)
	}

	perf := opts.Perf
	if perf == nil {
		perf = testutil.NewParityPerfTracker(t.Name(), "apache-httpd", "gosvn-httpd")
		perf.AttachCleanup(t)
	}

	artifacts, err := CompileDualDaemonConfigs(
		t,
		apacheWork, apacheReposRoot,
		goWork, goReposRoot,
		apacheAddr, apacheCert, apacheKey,
		modules, opts,
	)
	if err != nil {
		t.Fatal(err)
	}

	configPath := filepath.Join(apacheWork, "httpd.conf")
	if err := os.WriteFile(configPath, []byte(artifacts.ApacheConfig), 0o600); err != nil {
		t.Fatalf("write apache httpd.conf: %v", err)
	}

	apT0 := time.Now()
	apacheProc := startProcess(t, opts.HTTPDPath, "-f", configPath, "-DFOREGROUND")
	if err := apacheProc.waitForTCP(apacheAddr, opts.StartupTimeout); err != nil {
		_ = apacheProc.stop()
		t.Fatal(err)
	}
	scheme := "http"
	if opts.TLS {
		scheme = "https"
	}
	readinessPath := opts.MountPrefix
	if readinessPath == "" && len(opts.Locations) > 0 {
		readinessPath = opts.Locations[0].Prefix
	}
	if readinessPath == "" {
		readinessPath = "/"
	}
	apacheReadyURL := (&url.URL{Scheme: scheme, Host: apacheAddr, Path: readinessPath}).String()
	waitCtx, cancel := context.WithTimeout(t.Context(), opts.StartupTimeout)
	defer cancel()
	if err := waitForHTTP(waitCtx, apacheReadyURL); err != nil {
		_ = apacheProc.stop()
		t.Fatalf("wait for apache HTTP readiness (%s): %v\noutput:\n%s", apacheReadyURL, err, apacheProc.output.String())
	}
	perf.RecordOracle("Daemon:Startup", time.Since(apT0), 0)

	apacheSrv := &HTTPD{
		URL:             (&url.URL{Scheme: scheme, Host: apacheAddr}).String(),
		Address:         apacheAddr,
		CertificatePath: apacheCert,
		ConfigPath:      configPath,
		process:         apacheProc,
	}
	t.Cleanup(apacheSrv.Close)

	gosvnSrv := StartGosvnHTTPD(t, opts.GosvnHTTPDBinary, opts.TLS, readinessPath, opts.StartupTimeout, perf, artifacts.GoArgs...)
	gosvnSrv.PasswdPath = artifacts.GoPasswdPath
	gosvnSrv.GroupPath = artifacts.GoGroupPath
	gosvnSrv.AuthzPath = artifacts.GoAuthzPath
	gosvnSrv.LocationsPath = artifacts.GoLocationsPath
	t.Cleanup(gosvnSrv.Close)

	return &DualHTTPDDaemons{
		ApacheRoot: apacheReposRoot,
		GoRoot:     goReposRoot,
		Apache:     apacheSrv,
		Gosvn:      gosvnSrv,
		Artifacts:  artifacts,
		Perf:       perf,
	}
}
