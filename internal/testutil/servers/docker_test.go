package servers

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDockerComposePath(t *testing.T) {
	path := dockerComposePath(t)
	content, err := os.ReadFile(path) //nolint:gosec // Compose file from this source tree.
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), "svnserve:") || !strings.Contains(string(content), "httpd:") {
		t.Fatalf("compose file does not define both services:\n%s", content)
	}
	// Both published ports must bind strictly to loopback 127.0.0.1 rather than 0.0.0.0.
	for _, want := range []string{
		`"127.0.0.1:${GOSVN_SVNSERVE_PORT:-3690}:3690"`,
		`"127.0.0.1:${GOSVN_HTTPD_PORT:-8080}:8080"`,
	} {
		if !strings.Contains(string(content), want) {
			t.Errorf("compose.yaml missing loopback port mapping %s:\n%s", want, content)
		}
	}
}

func TestParseComposePublishedPort(t *testing.T) {
	t.Parallel()
	valid := []struct {
		name string
		raw  string
		want string
	}{
		{"ipv4_loopback", "127.0.0.1:49152\n", "49152"},
		{"ipv6_first_after_blank", "\n  [::1]:54321 \n127.0.0.1:54321\n", "54321"},
		{"wildcard_addr", "0.0.0.0:3690", "3690"},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseComposePublishedPort(tc.raw)
			if err != nil || got != tc.want {
				t.Fatalf("parseComposePublishedPort(%q) = (%q, %v), want (%q, nil)", tc.raw, got, err, tc.want)
			}
		})
	}

	for _, bad := range []string{
		"",
		"   \n\t\n",
		"not-host-port",
		"127.0.0.1:0",
		"127.0.0.1:-1",
		"127.0.0.1:70000",
		"127.0.0.1:abc",
	} {
		if got, err := parseComposePublishedPort(bad); err == nil {
			t.Errorf("parseComposePublishedPort(%q) = %q, want error", bad, got)
		}
	}
}

func TestStartDockerServersUsesEphemeralZeroPortsAndCleansUp(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX sh mock docker CLI")
	}
	// Stand up real local TCP + HTTP listeners so waitForAddress and waitForHTTP succeed.
	svnLn, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = svnLn.Close() }()
	go func() {
		for {
			c, aErr := svnLn.Accept()
			if aErr != nil {
				return
			}
			_ = c.Close()
		}
	}()
	_, svnPort, _ := net.SplitHostPort(svnLn.Addr().String())

	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer httpSrv.Close()
	_, httpPort, _ := net.SplitHostPort(strings.TrimPrefix(httpSrv.URL, "http://"))

	spaceDir := filepath.Join(t.TempDir(), "dir with space")
	if err = os.MkdirAll(spaceDir, 0o755); err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(spaceDir, "docker-calls.log")
	mockDocker := filepath.Join(spaceDir, "mock-docker.sh")
	script := "#!/bin/sh\n" +
		"echo \"$* | SVN=${GOSVN_SVNSERVE_PORT:-} | HTTP=${GOSVN_HTTPD_PORT:-}\" >> " + shellQuote(logFile) + "\n" +
		"case \"$1\" in\n" +
		"  info) echo '27.0.0'; exit 0 ;;\n" +
		"  compose)\n" +
		"    shift 5\n" +
		"    case \"$1\" in\n" +
		"      up|down|exec|logs) exit 0 ;;\n" +
		"      port)\n" +
		"        echo 'WARNING: Error loading config file' >&2\n" +
		"        if [ \"$2\" = 'svnserve' ]; then echo \"127.0.0.1:" + svnPort + "\"; else echo \"127.0.0.1:" + httpPort + "\"; fi\n" +
		"        exit 0 ;;\n" +
		"    esac ;;\n" +
		"esac\n" +
		"exit 1\n"
	if err = os.WriteFile(mockDocker, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOSVN_DOCKER_BIN", mockDocker)

	ds := StartDockerServers(t, t.TempDir(), DockerOptions{StartupTimeout: 5 * time.Second})
	if ds.SvnURL != "svn://127.0.0.1:"+svnPort+"/" {
		t.Fatalf("SvnURL = %q, want port %s", ds.SvnURL, svnPort)
	}
	if ds.HTTPURL != "http://127.0.0.1:"+httpPort+"/svn/" {
		t.Fatalf("HTTPURL = %q, want port %s", ds.HTTPURL, httpPort)
	}
	ds.Close()

	rawLog, err := os.ReadFile(logFile) //nolint:gosec // test temp log file
	if err != nil {
		t.Fatal(err)
	}
	gotLog := string(rawLog)
	if !strings.Contains(gotLog, "up -d --build | SVN=0 | HTTP=0") {
		t.Fatalf("expected ephemeral port 0 env in compose up, got:\n%s", gotLog)
	}
	if !strings.Contains(gotLog, "down --volumes --remove-orphans") {
		t.Fatalf("expected compose down cleanup, got:\n%s", gotLog)
	}
}

func TestDockerRequested(t *testing.T) {
	for _, value := range []string{"1", "true", "YES"} {
		t.Setenv("GOSVN_DOCKER", value)
		if !dockerRequested() {
			t.Fatalf("dockerRequested() is false for %q", value)
		}
	}
	t.Setenv("GOSVN_DOCKER", "0")
	if dockerRequested() {
		t.Fatal("dockerRequested() is true for 0")
	}
}

func TestWaitForHTTPRetriesClosedConnections(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		if attempts.Add(1) == 1 {
			panic(http.ErrAbortHandler)
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := waitForHTTP(ctx, server.URL); err != nil || attempts.Load() < 2 {
		t.Fatalf("ready after %d attempts: %v", attempts.Load(), err)
	}
}
