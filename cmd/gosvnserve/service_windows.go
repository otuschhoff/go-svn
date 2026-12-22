package main

import (
	"context"
	"errors"
	"net"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"

	"github.com/otuschhoff/go-svn/internal/errctx"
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
		return errctx.Wrap("run svnserve service", err)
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
	ctx, cancel := context.WithCancel(h.ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- serveConnections(ctx, h.server, l, false, "", nil, nil) }()
	current := svc.Status{State: svc.Running, Accepts: svc.AcceptStop}
	status <- current
	for {
		select {
		case req := <-requests:
			if req.Cmd == svc.Interrogate {
				status <- current
				continue
			}
			if req.Cmd == svc.Stop {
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
