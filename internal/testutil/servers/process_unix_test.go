//go:build unix

package servers

import (
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestProcessTreeHelper(t *testing.T) {
	role := os.Getenv("GO_SVN_PROC_TREE_ROLE")
	if role == "" {
		return
	}
	ignoreTerm := os.Getenv("GO_SVN_PROC_IGNORE_TERM") == "1"
	pidFile := os.Getenv("GO_SVN_PROC_PID_FILE")

	if role == "worker" {
		if ignoreTerm {
			signal.Ignore(syscall.SIGTERM)
		} else {
			ch := make(chan os.Signal, 1)
			signal.Notify(ch, syscall.SIGTERM)
			go func() {
				<-ch
				os.Exit(0)
			}()
		}
		f, err := os.OpenFile(pidFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600) //nolint:gosec // test helper coordination file
		if err != nil {
			os.Exit(2)
		}
		_, _ = f.WriteString(strconv.Itoa(os.Getpid()) + "\n")
		_ = f.Close()
		time.Sleep(30 * time.Second)
		return
	}

	if role == "master" {
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		const workerCount = 3
		for range workerCount {
			cmd := exec.Command(exe, "-test.run=^TestProcessTreeHelper$") //nolint:gosec // reruns test binary as simulated MPM worker
			cmd.Env = append(os.Environ(), "GO_SVN_PROC_TREE_ROLE=worker")
			cmd.Stdout = os.Stdout
			cmd.Stderr = os.Stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
		}
		if ignoreTerm {
			signal.Ignore(syscall.SIGTERM)
			time.Sleep(30 * time.Second)
			return
		}
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, syscall.SIGTERM)
		<-ch
	}
}

func waitForWorkerPIDs(t *testing.T, pidFile string, want int) []int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		raw, err := os.ReadFile(pidFile) //nolint:gosec // test helper coordination file
		if err == nil {
			lines := strings.Fields(string(raw))
			if len(lines) >= want {
				pids := make([]int, 0, len(lines))
				for _, line := range lines {
					pid, convErr := strconv.Atoi(line)
					if convErr != nil {
						t.Fatalf("invalid worker PID %q: %v", line, convErr)
					}
					pids = append(pids, pid)
				}
				return pids
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d worker PIDs in %s", want, pidFile)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestProcessStopReapsGracefulWorkerProcessGroup(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(t.TempDir(), "workers.pids")
	t.Setenv("GO_SVN_PROC_TREE_ROLE", "master")
	t.Setenv("GO_SVN_PROC_IGNORE_TERM", "0")
	t.Setenv("GO_SVN_PROC_PID_FILE", pidFile)

	proc := startProcess(t, exe, "-test.run=^TestProcessTreeHelper$")
	pgid := proc.cmd.Process.Pid
	workerPIDs := waitForWorkerPIDs(t, pidFile, 3)

	started := time.Now()
	proc.stop()
	if elapsed := time.Since(started); elapsed > processStopGrace+500*time.Millisecond {
		t.Fatalf("graceful process-group stop took %s, want <= %s", elapsed, processStopGrace+500*time.Millisecond)
	}
	if err := syscall.Kill(-pgid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("process group %d still alive after stop: err=%v", pgid, err)
	}
	for _, pid := range workerPIDs {
		if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
			t.Fatalf("worker PID %d survived graceful stop: err=%v", pid, err)
		}
	}
}

func TestProcessStopEscalatesToSIGKILLForIgnoringWorkers(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(t.TempDir(), "workers-ignore.pids")
	t.Setenv("GO_SVN_PROC_TREE_ROLE", "master")
	t.Setenv("GO_SVN_PROC_IGNORE_TERM", "1")
	t.Setenv("GO_SVN_PROC_PID_FILE", pidFile)

	proc := startProcess(t, exe, "-test.run=^TestProcessTreeHelper$")
	pgid := proc.cmd.Process.Pid
	workerPIDs := waitForWorkerPIDs(t, pidFile, 3)

	proc.stop()
	if err := syscall.Kill(-pgid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("SIGTERM-ignoring process group %d survived SIGKILL escalation: err=%v", pgid, err)
	}
	for _, pid := range workerPIDs {
		if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
			t.Fatalf("SIGTERM-ignoring worker PID %d survived SIGKILL escalation: err=%v", pid, err)
		}
	}
}

func TestProcessStopNilSafeAndConcurrentIdempotent(t *testing.T) {
	var nilProc *process
	nilProc.stop()

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(t.TempDir(), "workers-concurrent.pids")
	t.Setenv("GO_SVN_PROC_TREE_ROLE", "master")
	t.Setenv("GO_SVN_PROC_IGNORE_TERM", "0")
	t.Setenv("GO_SVN_PROC_PID_FILE", pidFile)

	proc := startProcess(t, exe, "-test.run=^TestProcessTreeHelper$")
	_ = waitForWorkerPIDs(t, pidFile, 3)

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			proc.stop()
		})
	}
	wg.Wait()
}
