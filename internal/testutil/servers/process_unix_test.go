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

	switch role {
	case "worker":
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
	case "reaper":
		if err := enableChildSubreaper(); err != nil {
			t.Fatalf("enableChildSubreaper: %v", err)
		}
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		verifyForcedKillEscalation(t, exe, pidFile, true)
	case "reaper-graceful":
		if err := enableChildSubreaper(); err != nil {
			t.Fatalf("enableChildSubreaper: %v", err)
		}
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		verifyGracefulTimeoutReapsProcessGroup(t, exe, pidFile, true)
	case "master":
		var sigTerm chan os.Signal
		if ignoreTerm {
			signal.Ignore(syscall.SIGTERM)
		} else {
			// Install SIGTERM handling before spawning workers so stop() can
			// never hit the default signal disposition right after workers
			// publish their PIDs.
			sigTerm = make(chan os.Signal, 1)
			signal.Notify(sigTerm, syscall.SIGTERM)
		}
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		const workerCount = 3
		workers := make([]*exec.Cmd, 0, workerCount)
		for range workerCount {
			cmd := exec.Command(exe, "-test.run=^TestProcessTreeHelper$") //nolint:gosec // reruns test binary as simulated MPM worker
			cmd.Env = append(os.Environ(), "GO_SVN_PROC_TREE_ROLE=worker")
			cmd.Stdout = os.Stdout
			cmd.Stderr = os.Stderr
			if err = cmd.Start(); err != nil {
				t.Fatal(err)
			}
			workers = append(workers, cmd)
		}
		if ignoreTerm {
			time.Sleep(30 * time.Second)
			return
		}
		<-sigTerm
		// Reap every worker child before exiting (matching Apache httpd's
		// graceful MPM shutdown) so tests do not rely on PID 1 reaping orphans.
		for _, w := range workers {
			_ = w.Wait()
		}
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
	if err = proc.stop(); err != nil {
		t.Fatalf("graceful proc.stop: %v", err)
	}
	if elapsed := time.Since(started); elapsed > processStopGrace+500*time.Millisecond {
		t.Fatalf("graceful process-group stop took %s, want <= %s", elapsed, processStopGrace+500*time.Millisecond)
	}
	if err = syscall.Kill(-pgid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("process group %d still alive after stop: err=%v", pgid, err)
	}
	for _, pid := range workerPIDs {
		if err = syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
			t.Fatalf("worker PID %d survived graceful stop: err=%v", pid, err)
		}
	}
}

func verifyForcedKillEscalation(t *testing.T, exe, pidFile string, reapDescendants bool) {
	t.Helper()
	t.Setenv("GO_SVN_PROC_TREE_ROLE", "master")
	t.Setenv("GO_SVN_PROC_IGNORE_TERM", "1")
	t.Setenv("GO_SVN_PROC_PID_FILE", pidFile)

	proc := startProcess(t, exe, "-test.run=^TestProcessTreeHelper$")
	pgid := proc.cmd.Process.Pid
	workerPIDs := waitForWorkerPIDs(t, pidFile, 3)

	// When running inside a subreaper helper (Linux), intentionally delay
	// reaping reparented workers after the master exits so proc.stop() must
	// actually wait for process-group disappearance; asserting ESRCH before
	// joining reapDone ensures premature return fails the test.
	const reaperDelay = 150 * time.Millisecond
	if reapDescendants {
		reapDone := make(chan struct{})
		defer func() { <-reapDone }()
		go func() {
			defer close(reapDone)
			<-proc.done
			time.Sleep(reaperDelay)
			for _, pid := range workerPIDs {
				reapAdoptedProcess(pid)
			}
		}()
	}

	if err := proc.stop(); err != nil {
		t.Fatalf("forced proc.stop: %v", err)
	}
	if err := syscall.Kill(-pgid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("SIGTERM-ignoring process group %d survived SIGKILL escalation: err=%v", pgid, err)
	}
	for _, pid := range workerPIDs {
		if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
			t.Fatalf("SIGTERM-ignoring worker PID %d survived SIGKILL escalation: err=%v", pid, err)
		}
	}
}

func TestProcessStopEscalatesToSIGKILLForIgnoringWorkers(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(t.TempDir(), "workers-ignore.pids")
	if supportsChildSubreaper() {
		// Run inside a dedicated subreaper subprocess on Linux so orphaned
		// SIGKILLed workers are reaped deterministically even under a
		// non-reaping container PID 1.
		cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestProcessTreeHelper$") //nolint:gosec // reruns test binary as subreaper harness
		cmd.Env = append(os.Environ(),
			"GO_SVN_PROC_TREE_ROLE=reaper",
			"GO_SVN_PROC_IGNORE_TERM=1",
			"GO_SVN_PROC_PID_FILE="+pidFile,
		)
		if out, runErr := cmd.CombinedOutput(); runErr != nil {
			t.Fatalf("subreaper forced-kill test failed: %v\n%s", runErr, out)
		}
		return
	}
	verifyForcedKillEscalation(t, exe, pidFile, false)
}

func TestProcessStopNilSafeConcurrentIdempotentAndTimeout(t *testing.T) {
	var nilProc *process
	if err := nilProc.stop(); err != nil {
		t.Fatalf("nilProc.stop = %v, want nil", err)
	}

	// Verify waitForProcessGroupExit returns false when a live process group
	// does not exit before the deadline (without killing our own process group).
	if waitForProcessGroupExit(syscall.Getpgrp(), nil, 25*time.Millisecond) {
		t.Fatal("waitForProcessGroupExit(self pgrp, 25ms) = true, want false")
	}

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
	errs := make(chan error, 8)
	for range 8 {
		wg.Go(func() {
			errs <- proc.stop()
		})
	}
	wg.Wait()
	close(errs)
	for stopErr := range errs {
		if stopErr != nil {
			t.Fatalf("concurrent proc.stop = %v, want nil", stopErr)
		}
	}
}

func verifyGracefulTimeoutReapsProcessGroup(t *testing.T, exe, pidFile string, reapDescendants bool) {
	t.Helper()
	t.Setenv("GO_SVN_PROC_TREE_ROLE", "master")
	t.Setenv("GO_SVN_PROC_IGNORE_TERM", "1")
	t.Setenv("GO_SVN_PROC_PID_FILE", pidFile)

	proc := startProcess(t, exe, "-test.run=^TestProcessTreeHelper$")
	pgid := proc.cmd.Process.Pid
	workerPIDs := waitForWorkerPIDs(t, pidFile, 3)

	// Delay descendant reaping on Linux so StopGraceful must wait for actual
	// process-group disappearance before returning; checking ESRCH immediately
	// after StopGraceful returns (before joining reapDone) catches any
	// premature return.
	const reaperDelay = 150 * time.Millisecond
	if reapDescendants {
		reapDone := make(chan struct{})
		defer func() { <-reapDone }()
		go func() {
			defer close(reapDone)
			<-proc.done
			time.Sleep(reaperDelay)
			for _, pid := range workerPIDs {
				reapAdoptedProcess(pid)
			}
		}()
	}

	g := &GosvnHTTPD{process: proc}
	if stopErr := g.StopGraceful(100 * time.Millisecond); stopErr == nil || !strings.Contains(stopErr.Error(), "did not drain") {
		t.Fatalf("StopGraceful(timeout) = %v, want drain timeout error", stopErr)
	}
	if err := syscall.Kill(-pgid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("process group %d still alive after StopGraceful timeout: err=%v", pgid, err)
	}
	for _, pid := range workerPIDs {
		if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
			t.Fatalf("worker PID %d survived StopGraceful timeout: err=%v", pid, err)
		}
	}
}

func TestStopGracefulFinalizesProcessGroupOnTimeout(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(t.TempDir(), "workers-graceful.pids")
	if supportsChildSubreaper() {
		cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestProcessTreeHelper$") //nolint:gosec // reruns test binary as subreaper harness
		cmd.Env = append(os.Environ(),
			"GO_SVN_PROC_TREE_ROLE=reaper-graceful",
			"GO_SVN_PROC_IGNORE_TERM=1",
			"GO_SVN_PROC_PID_FILE="+pidFile,
		)
		if out, runErr := cmd.CombinedOutput(); runErr != nil {
			t.Fatalf("subreaper StopGraceful timeout test failed: %v\n%s", runErr, out)
		}
		return
	}
	verifyGracefulTimeoutReapsProcessGroup(t, exe, pidFile, false)
}
