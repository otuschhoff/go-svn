package rasvn

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/otuschhoff/go-svn/internal/cmdsplit"
	"github.com/otuschhoff/go-svn/ra"
	"github.com/otuschhoff/go-svn/svn"
)

const (
	maxTunnelStderrBytes = 8 << 10
	minTCPPort           = 1
	maxTCPPort           = 65535
	tunnelCloseTimeout   = time.Second
)

var (
	errEmptyTunnelEnvVar = errors.New("empty tunnel environment variable")
	errTunnelWaitPanic   = errors.New("tunnel wait panic")
)

func tunnelConnection(ctx context.Context, parsed *url.URL, callbacks *ra.Callbacks) (*connection, error) {
	ctx = nonNilContext(ctx)
	tunnelName := strings.TrimPrefix(parsed.Scheme, "svn+")
	username := ""
	if parsed.User != nil {
		username = parsed.User.Username()
	}
	port, err := parseTunnelPort(parsed.Port())
	if err != nil {
		return nil, err
	}
	var stream io.ReadWriteCloser
	if callbacks != nil && callbacks.Tunnel != nil {
		stream, err = callbacks.Tunnel(ctx, tunnelName, username, port, parsed.Hostname())
		if err != nil {
			return nil, fmt.Errorf("open custom %s tunnel: %w", tunnelName, err)
		}
	} else {
		stream, err = openConfiguredTunnel(ctx, tunnelName, parsed, username, port, callbacks)
		if err != nil {
			return nil, err
		}
	}
	if isNilInterface(stream) {
		return nil, svn.NewError(svn.ErrRACannotCreateTunnel, "tunnel returned nil stream")
	}
	return newConnection(stream, callbacks, username, "", true), nil
}

func parseTunnelPort(rawPort string) (int, error) {
	if rawPort == "" {
		return 0, nil
	}
	port, err := strconv.Atoi(rawPort)
	if err != nil || port < minTCPPort || port > maxTCPPort {
		return 0, svn.NewError(svn.ErrRAIllegalURL, fmt.Sprintf("invalid tunnel port %q", rawPort))
	}
	return port, nil
}

func openConfiguredTunnel(ctx context.Context, tunnelName string, parsed *url.URL, username string, port int, callbacks *ra.Callbacks) (io.ReadWriteCloser, error) {
	commandLine := ""
	if callbacks != nil && callbacks.Config != nil {
		commandLine = strings.TrimSpace(callbacks.Config.Get("tunnels", tunnelName, ""))
	}
	if tunnelName == "ssh" {
		if isBuiltinTunnelKeyword(commandLine) {
			return openDefaultSSHTunnel(ctx, true, parsed, username, port, callbacks)
		}
		if override := strings.TrimSpace(os.Getenv("SVN_SSH")); override != "" {
			commandLine = override
		}
		if commandLine == "" {
			return openDefaultSSHTunnel(ctx, false, parsed, username, port, callbacks)
		}
	}
	return openTunnelProcessWithCommand(ctx, tunnelName, commandLine, parsed)
}

func isBuiltinTunnelKeyword(value string) bool {
	return strings.EqualFold(value, "builtin") || strings.EqualFold(value, "internal")
}

func openTunnelProcessWithCommand(ctx context.Context, tunnelName, commandLine string, parsed *url.URL) (io.ReadWriteCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	commandLine, err := resolveTunnelCommand(commandLine)
	if err != nil {
		return nil, svn.Wrap(svn.ErrRACannotCreateTunnel, "", err)
	}
	if commandLine == "" {
		return nil, svn.NewError(svn.ErrBadURL, fmt.Sprintf("Undefined tunnel scheme '%s'", tunnelName))
	}
	arguments, err := cmdsplit.Split(commandLine)
	if err != nil {
		return nil, svn.Wrap(svn.ErrRACannotCreateTunnel, "", fmt.Errorf("split command: %w", err))
	}
	if len(arguments) == 0 {
		return nil, svn.NewError(svn.ErrRACannotCreateTunnel, "empty tunnel command")
	}
	host, err := tunnelHostInfo(parsed)
	if err != nil {
		return nil, svn.Wrap(svn.ErrRAIllegalURL, "", err)
	}
	arguments = append(arguments, host, "svnserve", "-t")
	command := exec.Command(arguments[0], arguments[1:]...) //nolint:gosec // user-configured [tunnels] or SVN_SSH command
	command.WaitDelay = tunnelCloseTimeout
	stdin, err := command.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("open tunnel stdin: %w", err)
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("open tunnel stdout: %w", err)
	}
	stderr := &cappedBuffer{limit: maxTunnelStderrBytes}
	command.Stderr = stderr
	if err := command.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, svn.Wrap(svn.ErrRACannotCreateTunnel, "", err)
	}
	return &processStream{Reader: stdout, Writer: stdin, command: command, stderr: stderr}, nil
}

func tunnelHostInfo(parsed *url.URL) (string, error) {
	hostname := parsed.Hostname()
	if hostname == "" || strings.HasPrefix(hostname, "-") {
		return "", fmt.Errorf("invalid tunnel host %q", parsed.Host)
	}
	host := parsed.Host
	if parsed.User != nil && parsed.User.Username() != "" {
		host = parsed.User.Username() + "@" + host
	}
	if host == "" || host[0] == '-' {
		return "", fmt.Errorf("invalid tunnel host %q", host)
	}
	for _, value := range host {
		if (value < 'a' || value > 'z') && (value < 'A' || value > 'Z') && (value < '0' || value > '9') && !strings.ContainsRune(":.-_[]@", value) {
			return "", fmt.Errorf("invalid tunnel host %q", host)
		}
	}
	return host, nil
}

func resolveTunnelCommand(commandLine string) (string, error) {
	commandLine = strings.TrimSpace(commandLine)
	if !strings.HasPrefix(commandLine, "$") {
		return commandLine, nil
	}
	separator := strings.IndexAny(commandLine, " \t\r\n")
	variable, fallback := commandLine[1:], ""
	if separator >= 0 {
		variable = commandLine[1:separator]
		fallback = strings.TrimSpace(commandLine[separator:])
	}
	if variable == "" {
		return "", errEmptyTunnelEnvVar
	}
	if override := os.Getenv(variable); override != "" {
		return override, nil
	}
	if fallback == "" {
		return "", fmt.Errorf("tunnel environment variable %s is not defined", variable)
	}
	return fallback, nil
}

type cappedBuffer struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	limit int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	remaining := b.limit - b.buf.Len()
	if remaining > 0 {
		_, _ = b.buf.Write(p[:min(len(p), remaining)])
	}
	return len(p), nil
}

type processStream struct {
	io.Reader
	io.Writer
	command *exec.Cmd
	stderr  *cappedBuffer
	once    sync.Once
	err     error
}

func (stream *processStream) Close() error {
	stream.once.Do(func() {
		if closer, ok := stream.Writer.(io.Closer); ok {
			_ = closer.Close()
		}
		if closer, ok := stream.Reader.(io.Closer); ok {
			_ = closer.Close()
		}
		done := make(chan error, 1)
		go func() {
			defer func() {
				if rec := recover(); rec != nil {
					done <- errTunnelWaitPanic
				}
			}()
			done <- stream.command.Wait()
		}()
		timer := time.NewTimer(tunnelCloseTimeout)
		defer timer.Stop()
		select {
		case stream.err = <-done:
		case <-timer.C:
			if stream.command.Process != nil {
				_ = stream.command.Process.Kill()
			}
			<-done //nolint:errcheck // Reap the child; the forced kill is not a close failure.
		}
	})
	return stream.err
}
