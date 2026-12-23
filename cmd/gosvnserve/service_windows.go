package main

import (
	"context"
	"errors"
	"fmt"
	"net"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"

	"github.com/otuschhoff/go-svn/server/svnproto"
)

type serviceHandler struct {
	ctx    context.Context
	server *svnproto.Server
	open   func() (net.Listener, error)
	err    error
}

func runService(ctx context.Context, server *svnproto.Server, open func() (net.Listener, error)) error {
	h := &serviceHandler{ctx: ctx, server: server, open: open}
	if err := svc.Run("svnserve", h); err != nil {
		if errors.Is(err, windows.ERROR_FAILED_SERVICE_CONTROLLER_CONNECT) {
			return diagnostic("gosvnserve: The --service flag is only valid if the process is started by the Service Control Manager.")
		}
		return fmt.Errorf("run service: %w", err)
	}
	return h.err
}

// winservice.c:214-230,265,429-443. svc reports Stopped on return.
func (h *serviceHandler) Execute(_ []string, requests <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	status <- svc.Status{State: svc.StartPending}
	l, err := h.open()
	if err != nil {
		h.err = err
		return true, 1
	}
	defer func() { _ = l.Close() }()
	ctx, cancel := context.WithCancel(h.ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- serveConnections(ctx, h.server, l, false, "", nil, nil) }()
	current := svc.Status{State: svc.Running, Accepts: svc.AcceptStop}
	status <- current
	for {
		select {
		case req := <-requests:
			switch req.Cmd { //nolint:exhaustive // The other controls are not in Accepts.
			case svc.Interrogate:
				status <- current
			case svc.Stop:
				current = svc.Status{State: svc.StopPending}
				status <- current
				cancel() // Server.Shutdown closes the listener and cancels active sessions.
			}
		case h.err = <-done:
			if h.err != nil {
				return true, 1
			}
			return false, 0
		}
	}
}
