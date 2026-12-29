package servers

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestCompileDualSvnserveConfigsModesAndSharedConfig(t *testing.T) {
	t.Parallel()

	apRoot := t.TempDir()
	goRoot := t.TempDir()
	for _, root := range []string{apRoot, goRoot} {
		for _, repo := range []string{"basic", "restricted"} {
			if err := os.MkdirAll(filepath.Join(root, repo, "conf"), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, repo, "format"), []byte("5\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}

	compLevel := 0
	opts := SvnserveSuiteOptions{
		Realm:               "Dual Svnserve Realm",
		AnonymousAccess:     AccessNone,
		AuthenticatedAccess: AccessWrite,
		Users:               map[string]string{"bob": "pw2", "alice": "pw1"},
		AuthzContent:        "[groups]\ndevs = alice\n[/]\n@devs = rw\nbob = r\n",
		ReadOnly:            true,
		CompressionLevel:    &compLevel,
		MaxThreads:          8,
		MaxRequestMiB:       4,
		MaxResponseMiB:      16,
		HandshakeTimeout:    3 * time.Second,
		IdleTimeout:         10 * time.Second,
		WriteTimeout:        10 * time.Second,
		MaxAuthAttempts:     3,
		PIDFile:             true,
		LogFile:             true,
	}

	art, err := CompileDualSvnserveConfigs(t.TempDir(), apRoot, t.TempDir(), goRoot, "13691", "13692", opts)
	if err != nil {
		t.Fatal(err)
	}

	// Deterministic sorted [users] rendering.
	wantUsersINI := "[users]\nalice = pw1\nbob = pw2\n"
	if art.PasswdContent != wantUsersINI {
		t.Fatalf("PasswdContent = %q, want %q", art.PasswdContent, wantUsersINI)
	}

	// Per-repo conf/svnserve.conf written to discovered repositories on both sides.
	for _, confPath := range []string{
		filepath.Join(apRoot, "basic", "conf", "svnserve.conf"),
		filepath.Join(apRoot, "restricted", "conf", "svnserve.conf"),
		filepath.Join(goRoot, "basic", "conf", "svnserve.conf"),
		filepath.Join(goRoot, "restricted", "conf", "svnserve.conf"),
	} {
		raw, readErr := os.ReadFile(confPath) //nolint:gosec // test config file
		if readErr != nil {
			t.Fatalf("missing per-repo config %s: %v", confPath, readErr)
		}
		for _, frag := range []string{"anon-access = none", "auth-access = write", "realm = Dual Svnserve Realm", "password-db =", "authz-db ="} {
			if !strings.Contains(string(raw), frag) {
				t.Fatalf("%s missing %q:\n%s", confPath, frag, raw)
			}
		}
	}

	apJoined := strings.Join(art.ApacheArgs, " ")
	goJoined := strings.Join(art.GoArgs, " ")
	for _, wantAp := range []string{"-d", "--listen-port 13691", "-R", "-c 0"} {
		if !strings.Contains(apJoined, wantAp) {
			t.Fatalf("ApacheArgs %q missing %q", apJoined, wantAp)
		}
	}
	for _, wantGo := range []string{
		"-d", "--listen-port 13692", "-R", "-c 0",
		"-T --max-threads 8",
		"--max-request-size 4", "--max-response-size 16",
		"--handshake-timeout 3s", "--idle-timeout 10s", "--write-timeout 10s",
		"--max-auth-attempts 3", "--pid-file", "--log-file",
	} {
		if !strings.Contains(goJoined, wantGo) {
			t.Fatalf("GoArgs %q missing %q", goJoined, wantGo)
		}
	}

	// Shared --config-file mode writes a single config file in workDir instead of repo/conf.
	sharedOpts := SvnserveSuiteOptions{
		UseSharedConfigFile: true,
		SingleThread:        true,
		Users:               map[string]string{"alice": "secret"},
	}
	sharedArt, err := CompileDualSvnserveConfigs(t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir(), "13693", "13694", sharedOpts)
	if err != nil {
		t.Fatal(err)
	}
	if sharedArt.ApacheConfigPath == "" || sharedArt.GoConfigPath == "" {
		t.Fatalf("expected shared config paths, got ap=%q go=%q", sharedArt.ApacheConfigPath, sharedArt.GoConfigPath)
	}
	if !strings.Contains(strings.Join(sharedArt.ApacheArgs, " "), "--config-file "+sharedArt.ApacheConfigPath) {
		t.Fatalf("ApacheArgs missing --config-file: %v", sharedArt.ApacheArgs)
	}
	if !strings.Contains(strings.Join(sharedArt.GoArgs, " "), "--single-thread") {
		t.Fatalf("GoArgs missing --single-thread: %v", sharedArt.GoArgs)
	}
}

func TestSvnserveSuiteOptionsValidationRejectsInvalidSpecs(t *testing.T) {
	t.Parallel()

	badCompLow := -1
	badCompHigh := 10
	cases := []struct {
		name string
		opts SvnserveSuiteOptions
	}{
		{"newline_in_host", SvnserveSuiteOptions{Host: "127.0.0.1\nbad"}},
		{"newline_in_realm", SvnserveSuiteOptions{Realm: "realm\ninject = 1"}},
		{"bad_anon_access", SvnserveSuiteOptions{AnonymousAccess: "admin"}},
		{"bad_auth_access", SvnserveSuiteOptions{AuthenticatedAccess: "super"}},
		{"empty_username", SvnserveSuiteOptions{Users: map[string]string{"": "secret"}}},
		{"ini_section_in_username", SvnserveSuiteOptions{Users: map[string]string{"[general]": "secret"}}},
		{"equals_in_username", SvnserveSuiteOptions{Users: map[string]string{"a=b": "secret"}}},
		{"colon_in_username", SvnserveSuiteOptions{Users: map[string]string{"alice:extra": "secret"}}},
		{"space_in_username", SvnserveSuiteOptions{Users: map[string]string{"alice bob": "secret"}}},
		{"newline_in_password", SvnserveSuiteOptions{Users: map[string]string{"alice": "sec\nret"}}},
		{"compression_below_min", SvnserveSuiteOptions{CompressionLevel: &badCompLow}},
		{"compression_above_max", SvnserveSuiteOptions{CompressionLevel: &badCompHigh}},
		{"single_and_max_threads", SvnserveSuiteOptions{SingleThread: true, MaxThreads: 4}},
		{"negative_timeout", SvnserveSuiteOptions{IdleTimeout: -time.Second}},
		{"traversal_repo_name", SvnserveSuiteOptions{RepoNames: []string{"../escape"}}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := CompileDualSvnserveConfigs(t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir(), "13690", "13691", tc.opts); err == nil {
				t.Fatalf("CompileDualSvnserveConfigs(%s) = nil, want validation error", tc.name)
			}
		})
	}
}

func TestStartGosvnserveSubprocessPIDLogAndTunnelWrapper(t *testing.T) {
	reposRoot := t.TempDir()
	repoDir := filepath.Join(reposRoot, "basic")
	if err := os.MkdirAll(filepath.Join(repoDir, "conf"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "format"), []byte("5\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	binPath := BuildGosvnserveBinary(t)
	srv, _ := StartGosvnserve(t, binPath, reposRoot, SvnserveSuiteOptions{
		Users:   map[string]string{"alice": "secret"},
		PIDFile: true,
		LogFile: true,
	})
	defer srv.Close()

	// Verify --pid-file recorded a valid positive integer PID.
	rawPID, err := os.ReadFile(srv.PIDPath)
	if err != nil {
		t.Fatalf("read PID file %s: %v", srv.PIDPath, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(rawPID)))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid PID %q in %s: %v", rawPID, srv.PIDPath, err)
	}

	// Verify WriteSvnserveTunnelScript emits a forward-slash, quoted SVN_SSH path.
	spaceDir := filepath.Join(t.TempDir(), "dir with space")
	if err := os.MkdirAll(spaceDir, 0o750); err != nil {
		t.Fatal(err)
	}
	sshCmd := WriteSvnserveTunnelScript(t, binPath, spaceDir, "alice", true)
	if strings.Contains(sshCmd, `\`) {
		t.Fatalf("SVN_SSH command contains raw backslashes: %q", sshCmd)
	}

	if err := srv.StopGraceful(); err != nil {
		t.Fatalf("StopGraceful: %v", err)
	}
}

func TestFormatSVNSSHPathQuotesMetacharacters(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in   string
		want string
	}{
		{"/tmp/simple/tunnel.sh", "/tmp/simple/tunnel.sh"},
		{"/tmp/dir with space/tunnel.sh", `"/tmp/dir with space/tunnel.sh"`},
		{"C:/Users/O'Brien/tunnel.exe", `"C:/Users/O'Brien/tunnel.exe"`},
		{`/tmp/dir"quote/tunnel.sh`, `"/tmp/dir\"quote/tunnel.sh"`},
	} {
		if got := formatSVNSSHPath(tc.in); got != tc.want {
			t.Errorf("formatSVNSSHPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
