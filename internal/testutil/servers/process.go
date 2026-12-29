package servers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/otuschhoff/go-svn/internal/testutil"
)

const (
	defaultStartupTimeout = 10 * time.Second
	processWaitDelay      = time.Second
	processStopGrace      = 750 * time.Millisecond
	processKillWait       = 5 * time.Second
	processPollInterval   = 10 * time.Millisecond
	minTCPPollInterval    = time.Millisecond
	maxTCPPollInterval    = 25 * time.Millisecond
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

func nextTCPPollDelay(cur time.Duration) time.Duration {
	if cur <= 0 {
		return minTCPPollInterval
	}
	return min(cur*2, maxTCPPollInterval)
}

func probeTCP(ctx context.Context, address string) bool {
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", address)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func (p *process) waitForTCP(address string, timeout time.Duration) error {
	return p.waitForTCPWith(address, timeout, probeTCP, nil)
}

func (p *process) waitForTCPWith(
	address string,
	timeout time.Duration,
	probe func(context.Context, string) bool,
	sleep func(time.Duration) <-chan time.Time,
) error {
	if timeout <= 0 {
		timeout = defaultStartupTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	delay := minTCPPollInterval
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()

	for {
		if probe(ctx, address) {
			return nil
		}
		var waitCh <-chan time.Time
		if sleep != nil {
			waitCh = sleep(delay)
		} else {
			if timer == nil {
				timer = time.NewTimer(delay)
			} else {
				timer.Reset(delay)
			}
			waitCh = timer.C
		}
		delay = nextTCPPollDelay(delay)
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
		case <-waitCh:
		}
	}
}

// buildDaemonBinary compiles pkgPath with CGO_ENABLED=0 into t.TempDir() and
// runs a one-shot "--version" check so OS code-signing caches (such as macOS
// amfid CDHash validation on newly linked Mach-O binaries) are warm before
// Daemon:Startup latency is measured against pre-installed reference binaries.
func buildDaemonBinary(t testing.TB, pkgPath, exeBase string) string {
	t.Helper()
	goBin := testutil.RequireTool(t, "go", "GOSVN_GO")
	root := locateModuleRoot(t)
	exe := exeBase
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	outPath := filepath.Join(t.TempDir(), exe)
	cmd := exec.CommandContext(t.Context(), goBin, "build", "-o", outPath, pkgPath) //nolint:gosec // test helper compiles local package
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build %s: %v\n%s", exeBase, err, out)
	}
	if out, err := exec.CommandContext(t.Context(), outPath, "--version").CombinedOutput(); err != nil { //nolint:gosec // warms freshly built test binary
		t.Fatalf("verify %s --version: %v\n%s", exeBase, err, out)
	}
	return outPath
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
