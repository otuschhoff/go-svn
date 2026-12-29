// Package servers starts reference Subversion servers for integration tests.
package servers

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/internal/testutil"
)

// DockerOptions configures the containers. Empty credentials and a zero timeout select defaults.
type DockerOptions struct {
	TLS            bool
	DisableV2      bool
	AuthzFile      string
	Username       string
	Password       string
	StartupTimeout time.Duration
}

func (options *DockerOptions) applyDefaults() {
	if options.Username == "" {
		options.Username = "fixture"
	}
	if options.Password == "" {
		options.Password = "fixture"
	}
	if options.StartupTimeout <= 0 {
		options.StartupTimeout = 2 * time.Minute
	}
}

// DockerServers is a running pair of svnserve and httpd containers serving the same repositories.
type DockerServers struct {
	SvnURL   string
	HTTPURL  string
	Username string
	Password string
	close    func()
	output   func() string
	once     sync.Once
}

// StartDockerServers serves the repositories below repositoriesRoot until the test ends. It skips
// the test when Docker is unavailable.
func StartDockerServers(t testing.TB, repositoriesRoot string, options DockerOptions) *DockerServers {
	t.Helper()
	return startDockerServers(t, repositoriesRoot, options, "")
}

func chmodDockerWritable(root string) error {
	if err := os.Chmod(root, 0o777); err != nil { //nolint:gosec // Docker bind-mount fixture dir must be writable by container www-data
		return fmt.Errorf("chmod Docker root %s: %w", root, err)
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return fmt.Errorf("open Docker root %s: %w", root, err)
	}
	defer func() { _ = r.Close() }()
	err = fs.WalkDir(r.FS(), ".", func(rel string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if rel == "." {
			return nil
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			return fmt.Errorf("stat %s: %w", rel, infoErr)
		}
		mode := info.Mode().Perm()
		if entry.IsDir() {
			mode |= 0o777
		} else {
			mode |= 0o666
		}
		if chmodErr := r.Chmod(rel, mode); chmodErr != nil {
			return fmt.Errorf("chmod %s: %w", rel, chmodErr)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("walk Docker root %s: %w", root, err)
	}
	return nil
}

// StartAnonymousDockerServers is StartDockerServers with "Satisfy Any", so that mod_authz_svn can
// allow requests without credentials.
func StartAnonymousDockerServers(t testing.TB, repositoriesRoot string, options DockerOptions) *DockerServers {
	t.Helper()
	return startDockerServers(t, repositoriesRoot, options, "  Satisfy Any\n")
}

func startDockerServers(t testing.TB, repositoriesRoot string, options DockerOptions, access string) *DockerServers {
	t.Helper()
	docker := testutil.RequireTool(t, "docker", "GOSVN_DOCKER_BIN")
	options.applyDefaults()
	repositoriesRoot = absoluteDirectory(t, repositoriesRoot)
	// Docker httpd runs as www-data (UID 33), which needs write access to
	// bind-mounted repository temp dirs created by the host runner UID.
	if err := chmodDockerWritable(repositoriesRoot); err != nil {
		t.Fatalf("chmod Docker repositories root: %v", err)
	}
	composePath := dockerComposePath(t)

	if output, err := exec.Command(docker, "info", "--format", "{{.ServerVersion}}").CombinedOutput(); err != nil { //nolint:gosec // Runs the docker client selected for the tests.
		t.Skipf("Docker daemon is unavailable: %v: %s", err, output)
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil { //nolint:gosec // Docker bind-mount fixture directory must be world-traversable
		t.Fatal(err)
	}
	write := func(name string, data []byte) {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil { //nolint:gosec // Docker httpd fixture config must be readable by container user
			t.Fatal(err)
		}
	}
	scheme := "http"
	if options.TLS {
		scheme = "https"
		writeTestCertificate(t, dir, "127.0.0.1")
		write("tls.conf", []byte("SSLEngine On\nSSLCertificateFile /run/go-svn/options/server-cert.pem\nSSLCertificateKeyFile /run/go-svn/options/server-key.pem\n"))
	}
	var authzFile string
	if options.AuthzFile != "" {
		data, err := os.ReadFile(options.AuthzFile)
		if err != nil {
			t.Fatal(err)
		}
		write("authz", data)
		authzFile = "/run/go-svn/options/authz"
	}
	write("dav.conf", []byte(davDirectives(options.DisableV2, authzFile)+access))
	// Bind host port 0 ("127.0.0.1:0:<containerPort>") so Docker allocates
	// ephemeral loopback ports atomically at container start rather than
	// racing a closed reserveAddress socket across a multi-second image build.
	project := fmt.Sprintf("gosvn-%d-%s", os.Getpid(), strings.ToLower(rand.Text()))
	environment := append(os.Environ(),
		"GOSVN_REPOS_ROOT="+repositoriesRoot,
		"GOSVN_SVNSERVE_PORT=0",
		"GOSVN_HTTPD_PORT=0",
		"GOSVN_HTTPD_OPTIONS="+dir,
		"GOSVN_USERNAME="+options.Username,
		"GOSVN_PASSWORD="+options.Password,
	)
	composeArgs := []string{"compose", "-f", composePath, "-p", project}

	closeServers := func() {
		// Make any subdirectories created by container www-data (such as
		// dav/activities.d) removable by the host runner's t.TempDir() cleanup.
		fixPerms := exec.Command(docker, append(composeArgs, "exec", "-T", "httpd", "chmod", "-R", "a+rwX", "/var/svn")...) //nolint:gosec // Runs the docker client selected for the tests.
		fixPerms.Env = environment
		_, _ = fixPerms.CombinedOutput()
		down := exec.Command(docker, append(composeArgs, "down", "--volumes", "--remove-orphans")...) //nolint:gosec // Runs the docker client selected for the tests.
		down.Env = environment
		_, _ = down.CombinedOutput()
	}
	serverOutput := func() string {
		logs := exec.Command(docker, append(composeArgs, "logs", "--no-color")...) //nolint:gosec // Runs the docker client selected for the tests.
		logs.Env = environment
		composeOutput, _ := logs.CombinedOutput()
		errorLog := exec.Command(docker, append(composeArgs, "exec", "-T", "httpd", "cat", "/var/log/apache2/error.log")...) //nolint:gosec // Runs the docker client selected for the tests.
		errorLog.Env = environment
		apacheOutput, _ := errorLog.CombinedOutput()
		return string(composeOutput) + string(apacheOutput)
	}
	servers := &DockerServers{
		Username: options.Username,
		Password: options.Password,
		close:    closeServers,
		output:   serverOutput,
	}
	t.Cleanup(servers.Close)

	up := exec.Command(docker, append(composeArgs, "up", "-d", "--build")...) //nolint:gosec // Runs the docker client selected for the tests.
	up.Env = environment
	if output, err := up.CombinedOutput(); err != nil {
		servers.Close()
		t.Fatalf("start Docker integration servers: %v:\n%s", err, output)
	}

	svnPort, err := queryComposePublishedPort(docker, composeArgs, environment, "svnserve", "3690")
	if err != nil {
		servers.Close()
		t.Fatalf("discover Docker svnserve port: %v", err)
	}
	httpPort, err := queryComposePublishedPort(docker, composeArgs, environment, "httpd", "8080")
	if err != nil {
		servers.Close()
		t.Fatalf("discover Docker httpd port: %v", err)
	}
	servers.SvnURL = "svn://127.0.0.1:" + svnPort + "/"
	servers.HTTPURL = scheme + "://127.0.0.1:" + httpPort + "/svn/"

	ctx, cancel := context.WithTimeout(context.Background(), options.StartupTimeout)
	defer cancel()
	if err := waitForAddress(ctx, net.JoinHostPort("127.0.0.1", svnPort)); err != nil {
		servers.Close()
		t.Fatalf("wait for Docker svnserve: %v", err)
	}
	if err := waitForHTTP(ctx, servers.HTTPURL); err != nil {
		servers.Close()
		t.Fatalf("wait for Docker httpd: %v", err)
	}
	return servers
}

func queryComposePublishedPort(docker string, composeArgs, env []string, service, containerPort string) (string, error) {
	cmd := exec.Command(docker, append(composeArgs, "port", service, containerPort)...) //nolint:gosec // Runs the docker client selected for the tests.
	cmd.Env = env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("docker compose port %s %s: %w (%s)", service, containerPort, err, strings.TrimSpace(stderr.String()))
	}
	port, err := parseComposePublishedPort(string(out))
	if err != nil && stderr.Len() > 0 {
		return "", fmt.Errorf("%w (stderr: %s)", err, strings.TrimSpace(stderr.String()))
	}
	return port, err
}

func parseComposePublishedPort(raw string) (string, error) {
	for line := range strings.SplitSeq(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		_, portStr, err := net.SplitHostPort(line)
		if err != nil {
			return "", fmt.Errorf("parse published endpoint %q: %w", line, err)
		}
		n, err := strconv.Atoi(portStr)
		if err != nil || n <= 0 || n > 65535 {
			return "", fmt.Errorf("invalid published port %q in %q", portStr, line)
		}
		return portStr, nil
	}
	return "", errors.New("empty docker compose port output")
}

// Output returns the container logs collected so far.
func (s *DockerServers) Output() string {
	if s == nil || s.output == nil {
		return ""
	}
	return s.output()
}

// Close removes the containers. Only the first call has an effect.
func (s *DockerServers) Close() {
	if s != nil && s.close != nil {
		s.once.Do(s.close)
	}
}

func dockerComposePath(t testing.TB) string {
	t.Helper()
	_, source, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("locate docker.go")
	}
	path := filepath.Clean(filepath.Join(filepath.Dir(source), "..", "..", "..", "testdata", "docker", "compose.yaml"))
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("locate Docker Compose file: %v", err)
	}
	return path
}

func waitForAddress(ctx context.Context, address string) error {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		connection, err := (&net.Dialer{}).DialContext(ctx, "tcp", address)
		if err == nil {
			_ = connection.Close()
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s: %w", address, ctx.Err())
		case <-ticker.C:
		}
	}
}

// waitForHTTP waits for any response. Docker accepts connections to a published port before httpd
// listens, and then closes them.
func waitForHTTP(ctx context.Context, address string) error {
	client := &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true,
		TLSClientConfig:   &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // The fixture certificate is self-signed.
	}}
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
		if err != nil {
			return fmt.Errorf("create readiness request: %w", err)
		}
		response, err := client.Do(request)
		if err == nil {
			_ = response.Body.Close()
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s: %w", address, ctx.Err())
		case <-ticker.C:
		}
	}
}

func dockerRequested() bool {
	value := strings.TrimSpace(strings.ToLower(os.Getenv("GOSVN_DOCKER")))
	return value == "1" || value == "true" || value == "yes"
}
