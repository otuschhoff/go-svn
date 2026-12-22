package main

import (
	"net"
	"testing"
	"time"

	"golang.org/x/sys/windows/svc"

	"github.com/otuschhoff/go-svn/server/svnproto"
)

func TestServiceHandler(t *testing.T) {
	var l net.Listener
	h := &serviceHandler{ctx: t.Context(), server: &svnproto.Server{}, open: func() (net.Listener, error) {
		var err error
		l, err = net.Listen("tcp4", "127.0.0.1:0")
		return l, err
	}}
	requests := make(chan svc.ChangeRequest, 2)
	statuses := make(chan svc.Status, 4)
	done := make(chan uint32, 1)
	go func() { _, code := h.Execute(nil, requests, statuses); done <- code }()
	requests <- svc.ChangeRequest{Cmd: svc.Interrogate}
	requests <- svc.ChangeRequest{Cmd: svc.Stop}
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("exit %d: %v", code, h.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("service did not stop")
	}
	if l != nil {
		_ = l.Close()
	}
	close(statuses)
	for _, want := range []svc.State{svc.StartPending, svc.Running, svc.Running, svc.StopPending} {
		if got := <-statuses; got.State != want || want == svc.Running && got.Accepts&svc.AcceptStop == 0 {
			t.Fatalf("got %+v, want %v", got, want)
		}
	}
	var rebound net.Listener
	var err error
	for range 20 {
		rebound, err = net.Listen("tcp4", l.Addr().String())
		if err == nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	if closeErr := rebound.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
}
