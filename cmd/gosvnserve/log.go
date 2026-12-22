package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"

	"github.com/otuschhoff/go-svn/internal/errctx"
	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

// serve.c: log_command; logger.c: log_message. Never log raw client arguments.
type logHandler struct {
	mu  sync.Mutex
	out io.Writer
}

func (h *logHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *logHandler) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *logHandler) WithGroup(string) slog.Handler            { return h }
func (h *logHandler) Handle(_ context.Context, r slog.Record) error {
	host, user, repo := "-", "-", "-"
	var code int64
	r.Attrs(func(a slog.Attr) bool {
		if a.Value.String() != "" {
			switch a.Key {
			case "host":
				host = a.Value.String()
			case "user":
				user = svnpath.URIEncode(a.Value.String())
			case "repo":
				repo = svnpath.URIEncode(a.Value.String())
			case "apr_err":
				code = a.Value.Int64()
			}
		}
		return true
	})
	msg := r.Message
	if r.Level != slog.LevelInfo {
		msg = fmt.Sprintf("ERR - 0 %d %s", code, msg)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	_, err := fmt.Fprintf(h.out, "%d %s %s %s %s %s\n", os.Getpid(), svn.FormatDate(r.Time), host, user, repo, msg)
	return errctx.Wrap("write svnserve log", err)
}
