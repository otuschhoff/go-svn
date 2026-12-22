package svnproto

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

type stalledPeer struct {
	*strings.Reader
	reading, closed, release chan struct{}
	cancel                   context.CancelFunc
}

func (p *stalledPeer) Read(b []byte) (int, error) {
	if p.Len() > 0 {
		return p.Reader.Read(b)
	}
	close(p.reading)
	<-p.release
	return 0, io.EOF
}

func (p *stalledPeer) Write(b []byte) (int, error) {
	if strings.Contains(string(b), "target-rev") {
		<-p.reading
		if p.cancel == nil {
			return 0, io.ErrClosedPipe
		}
		p.cancel()
	}
	return len(b), nil
}

func (p *stalledPeer) Close() error { close(p.closed); return nil }

func TestJoinStatus(t *testing.T) {
	for _, cancelled := range []bool{true, false} {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		p := &stalledPeer{
			Reader:  strings.NewReader(hello + "( ANONYMOUS ( ) ) ( update ( ( ) 0: true ) ) ( set-path ( 0: 0 true ) ) ( finish-report ( ) ) "),
			reading: make(chan struct{}), closed: make(chan struct{}), release: make(chan struct{}),
		}
		want := io.ErrClosedPipe
		if cancelled {
			want = context.Canceled
			p.cancel = cancel
		}
		s := newServer(t)
		done := make(chan error, 1)
		go func() { done <- s.ServeConn(ctx, p, "") }()
		select {
		case <-p.closed:
		case <-time.After(6 * time.Second):
			t.Fatal("stream not closed")
		}
		select {
		case err := <-done:
			t.Errorf("returned with status read blocked: %v", err)
			close(p.release)
			continue
		case <-time.After(20 * time.Millisecond):
		}
		close(p.release)
		select {
		case err := <-done:
			if !errors.Is(err, want) {
				t.Errorf("ServeConn: got %v, want %v", err, want)
			}
		case <-time.After(time.Second):
			t.Fatal("didn't join")
		}
	}
}
