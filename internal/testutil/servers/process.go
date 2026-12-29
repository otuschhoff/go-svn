package servers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"sync"
	"testing"
	"time"
)

const (
	defaultStartupTimeout = 10 * time.Second
	processWaitDelay      = time.Second
	processStopGrace      = 750 * time.Millisecond
	processKillWait       = 5 * time.Second
	processPollInterval   = 10 * time.Millisecond
	tcpPollInterval       = 25 * time.Millisecond
)

type process struct {
	cancel  context.CancelFunc
	cmd     *exec.Cmd
	tree    *processTree
	done    chan struct{}
	output  *lockedBuffer
	once    sync.Once
	stopErr error
	mu      sync.Mutex
	err     error
}

func startProcess(t testing.TB, executable string, args ...string) *process {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	output := &lockedBuffer{}
	command := exec.CommandContext(ctx, executable, args...) //nolint:gosec // Runs a server selected by the calling test.
	command.Stdout = output
	command.Stderr = output
	command.WaitDelay = processWaitDelay
	tree, err := prepareProcessTree(command)
	if err != nil {
		cancel()
		t.Fatalf("prepare process tree for %s: %v", executable, err)
	}
	if err := command.Start(); err != nil {
		tree.release()
		cancel()
		t.Fatalf("start %s: %v", executable, err)
	}
	if err := tree.attachStartedProcess(); err != nil {
		_ = command.Process.Kill()
		_ = command.Wait()
		tree.release()
		cancel()
		t.Fatalf("attach process tree for %s: %v", executable, err)
	}
	serverProcess := &process{
		cancel: cancel,
		cmd:    command,
		tree:   tree,
		done:   make(chan struct{}),
		output: output,
	}
	go func() {
		serverProcess.mu.Lock()
		serverProcess.err = command.Wait()
		serverProcess.mu.Unlock()
		close(serverProcess.done)
	}()
	t.Cleanup(func() {
		if err := serverProcess.stop(); err != nil {
			t.Errorf("stop %s: %v", executable, err)
		}
	})
	return serverProcess
}

func (p *process) stop() error {
	if p == nil {
		return nil
	}
	p.once.Do(func() {
		p.stopErr = p.tree.terminate(p.done, p.cancel)
	})
	return p.stopErr
}

func (p *process) waitForTCP(address string, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = defaultStartupTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	ticker := time.NewTicker(tcpPollInterval)
	defer ticker.Stop()

	for {
		connection, err := (&net.Dialer{}).DialContext(ctx, "tcp", address)
		if err == nil {
			_ = connection.Close()
			return nil
		}
		select {
		case <-p.done:
			p.mu.Lock()
			processErr := p.err
			p.mu.Unlock()
			if processErr == nil {
				processErr = errors.New("process exited without an error")
			}
			return fmt.Errorf("process exited before listening: %w; output: %s", processErr, p.output.String())
		case <-ctx.Done():
			return fmt.Errorf("wait for %s: %w; output: %s", address, ctx.Err(), p.output.String())
		case <-ticker.C:
		}
	}
}

func reserveAddress(host string) (string, string, error) {
	listener, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
	if err != nil {
		return "", "", fmt.Errorf("listen: %w", err)
	}
	address := listener.Addr().String()
	if err = listener.Close(); err != nil {
		return "", "", fmt.Errorf("close listener: %w", err)
	}
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		return "", "", fmt.Errorf("split listener address: %w", err)
	}
	return address, port, nil
}

type lockedBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *lockedBuffer) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buffer.Write(data)
	return len(data), nil
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}
