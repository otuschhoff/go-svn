package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"

	"github.com/otuschhoff/go-svn/svn"
	svnpath "github.com/otuschhoff/go-svn/svn/path"
)

// serve.c: log_command; logger.c: log_message. Never log raw client arguments.
type logHandler struct {
	mu  sync.Mutex
	out io.Writer
	pid int
}

func (h *logHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *logHandler) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *logHandler) WithGroup(string) slog.Handler            { return h }
func (h *logHandler) Handle(_ context.Context, r slog.Record) error {
	if h == nil || h.out == nil {
		return nil
	}
	host, user, repo := "-", "-", "-"
	var code int64
	r.Attrs(func(a slog.Attr) bool {
		if a.Value.String() != "" {
			switch a.Key {
			case "host":
				host = sanitizeLogField(a.Value.String())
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
	msg := sanitizeLogField(r.Message)
	if r.Level != slog.LevelInfo {
		msg = fmt.Sprintf("ERR - 0 %d %s", code, msg)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.pid == 0 {
		h.pid = os.Getpid()
	}
	_, err := fmt.Fprintf(h.out, "%d %s %s %s %s %s\n", h.pid, svn.FormatDate(r.Time), host, user, repo, msg)
	return err
}

func sanitizeLogField(s string) string {
	const asciiSpace = 0x20
	const asciiDEL = 0x7f
	hasCtrl := false
	for i := range len(s) {
		if s[i] < asciiSpace || s[i] == asciiDEL {
			hasCtrl = true
			break
		}
	}
	if !hasCtrl {
		return s
	}
	return strings.Map(func(r rune) rune {
		if r < asciiSpace || r == asciiDEL {
			return ' '
		}
		return r
	}, s)
}
