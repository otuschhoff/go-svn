package svnproto

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/internal/testutil"
	"github.com/otuschhoff/go-svn/svn"
)

func TestAuthLimit(t *testing.T) {
	s := newServer(t)
	s.MaxAuthAttempts = 2
	var out bytes.Buffer
	input := hello + strings.Repeat("( BAD ( ) ) ", 3)
	err := s.ServeConn(t.Context(), struct {
		io.Reader
		io.Writer
	}{strings.NewReader(input), &out}, "")
	if !errors.Is(err, svn.ErrAuthnFailed) || strings.Count(out.String(), "Must authenticate") != 2 {
		t.Fatalf("%v: %s", err, &out)
	}
}

func TestConnectionTimeouts(t *testing.T) {
	for _, mode := range []string{"handshake", "idle", "write"} {
		t.Run(mode, func(t *testing.T) {
			s := newServer(t)
			const timeout = 50 * time.Millisecond
			switch mode {
			case "handshake":
				s.HandshakeTimeout = timeout
			case "idle":
				s.IdleTimeout = timeout
			case "write":
				s.WriteTimeout = timeout
			}
			client, peer := net.Pipe()
			defer testutil.Close(t, client)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- s.ServeConn(ctx, peer, "") }()
			if mode != "write" {
				if mode == "idle" {
					go func() { _, _ = io.WriteString(client, hello+"( ANONYMOUS ( ) ) ") }()
				}
				_, _ = io.Copy(io.Discard, client) // The server closes the pipe on timeout.
			}
			if err := <-done; !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatal(err)
			}
		})
	}
}
