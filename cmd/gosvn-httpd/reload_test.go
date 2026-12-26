package main

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReloadFiles(t *testing.T) {
	var logged strings.Builder
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	const hash = ":{SHA}W6ph5Mm5Pz8GgiULbPgzG37mj9g=\n" // "password"
	passwords, groups := filepath.Join(t.TempDir(), "passwords"), filepath.Join(t.TempDir(), "groups")
	write := func(file, data string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(passwords, "alice"+hash+"bob"+hash)
	write(groups, "devs: alice bob\n")
	_, verify, err := reloadingVerifier(passwords)
	if err != nil {
		t.Fatal(err)
	}
	loader := &groupReloader{filePath: groups}
	check := func(step string, want bool) {
		t.Helper()
		time.Sleep(passwordReloadInterval)
		if !verify("alice", "password") || !loader.member("devs", "alice") {
			t.Errorf("%s: alice rejected", step)
		}
		if verify("bob", "password") != want || loader.member("devs", "bob") != want {
			t.Errorf("%s: bob accepted = %v, want %v", step, !want, want)
		}
	}
	check("start", true)
	for _, file := range []string{passwords, groups} {
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
	}
	check("missing files", true)
	for _, want := range []string{"password file not reloaded", "group file not reloaded"} {
		if !strings.Contains(logged.String(), want) {
			t.Errorf("log %q does not contain %q", &logged, want)
		}
	}
	write(passwords, "alice"+hash)
	write(groups, "devs: alice\n")
	check("bob removed", false)
}

func TestShutdownWaitsForRequests(t *testing.T) {
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started, release := make(chan struct{}), make(chan struct{})
	s := &http.Server{ReadHeaderTimeout: readHeaderTimeout, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		_, _ = io.WriteString(w, "done")
	})}
	served := make(chan error, 1)
	go func() { served <- runServer(ctx, s, func() error { return s.Serve(l) }) }()
	reply := make(chan error, 1)
	go func() {
		r, getErr := http.Get("http://" + l.Addr().String()) //nolint:noctx // The server ends the request.
		if getErr == nil {
			var body []byte
			body, getErr = io.ReadAll(r.Body)
			if getErr = errors.Join(getErr, r.Body.Close()); getErr == nil && string(body) != "done" {
				getErr = errors.New("reply " + string(body))
			}
		}
		reply <- getErr
	}()
	<-started
	cancel()
	select {
	case err = <-served:
		t.Errorf("server returned during a request: %v", err)
		served <- err
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	if err = errors.Join(<-reply, <-served); err != nil {
		t.Fatal(err)
	}
}
