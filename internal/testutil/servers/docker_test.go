package servers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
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
