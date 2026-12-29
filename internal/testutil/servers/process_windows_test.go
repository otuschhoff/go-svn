//go:build windows

package servers

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

const windowsStillActiveExitCode = 259

func TestWindowsDetachedTreeHelper(t *testing.T) {
	role := os.Getenv("GO_SVN_WIN_DETACHED_ROLE")
	if role == "" {
		return
	}
	pidFile := os.Getenv("GO_SVN_WIN_PID_FILE")
	lockedPath := os.Getenv("GO_SVN_WIN_LOCKED_FILE")

	switch role {
	case "child":
		// Hold an exclusive handle inside lockedPath without inheriting parent
		// stdio pipes, then announce readiness via pidFile and sleep.
		lockedFile, err := os.OpenFile(lockedPath, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // test coordination file
		if err != nil {
			t.Fatal(err)
		}
		if writeErr := os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600); writeErr != nil { //nolint:gosec // test coordination file
			_ = lockedFile.Close()
			t.Fatal(writeErr)
		}
		time.Sleep(30 * time.Second)
		_ = lockedFile.Close()
	case "master":
		// Immediately spawn a child that does NOT inherit stdout/stderr pipes,
		// then exit immediately so stop() runs after the root PID has exited.
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		child := exec.Command(exe, "-test.run=^TestWindowsDetachedTreeHelper$") //nolint:gosec // reruns test binary as detached child
		child.Env = append(os.Environ(), "GO_SVN_WIN_DETACHED_ROLE=child")
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestWindowsJobObjectReapsImmediateDetachedChildBeforeStopReturns(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	workDir := t.TempDir()
	pidFile := filepath.Join(workDir, "child.pid")
	lockDir := filepath.Join(workDir, "locked-dir")
	if mkdirErr := os.MkdirAll(lockDir, 0o750); mkdirErr != nil {
		t.Fatal(mkdirErr)
	}
	lockedPath := filepath.Join(lockDir, "held.lock")

	t.Setenv("GO_SVN_WIN_DETACHED_ROLE", "master")
	t.Setenv("GO_SVN_WIN_PID_FILE", pidFile)
	t.Setenv("GO_SVN_WIN_LOCKED_FILE", lockedPath)

	proc := startProcess(t, exe, "-test.run=^TestWindowsDetachedTreeHelper$")

	// Wait for the immediately spawned detached child to hold lockedPath and
	// publish its PID, AND for the root process to have already exited.
	deadline := time.Now().Add(5 * time.Second)
	var childPID uint32
	for {
		raw, readErr := os.ReadFile(pidFile) //nolint:gosec // test coordination file
		if readErr == nil {
			parsed, convErr := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 32)
			if convErr == nil && parsed > 0 {
				childPID = uint32(parsed)
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for detached Windows child PID in %s", pidFile)
		}
		time.Sleep(10 * time.Millisecond)
	}
	<-proc.done

	if stopErr := proc.stop(); stopErr != nil {
		t.Fatalf("proc.stop: %v", stopErr)
	}

	// Verify the detached child has completely terminated and released its file
	// lock before stop() returned.
	h, openErr := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, childPID)
	if openErr == nil {
		var code uint32
		codeErr := windows.GetExitCodeProcess(h, &code)
		_ = windows.CloseHandle(h)
		if codeErr == nil && code == windowsStillActiveExitCode {
			t.Fatalf("detached Windows child PID %d is still active after stop()", childPID)
		}
	}
	if rmErr := os.RemoveAll(lockDir); rmErr != nil {
		t.Fatalf("RemoveAll(%s) failed after stop() (child handle leak): %v", lockDir, rmErr)
	}
}

func TestStopGracefulClosesWindowsJobObjectHandle(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	workDir := t.TempDir()
	pidFile := filepath.Join(workDir, "child.pid")
	lockedPath := filepath.Join(workDir, "held.lock")

	t.Setenv("GO_SVN_WIN_DETACHED_ROLE", "master")
	t.Setenv("GO_SVN_WIN_PID_FILE", pidFile)
	t.Setenv("GO_SVN_WIN_LOCKED_FILE", lockedPath)

	proc := startProcess(t, exe, "-test.run=^TestWindowsDetachedTreeHelper$")
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, readErr := os.ReadFile(pidFile); readErr == nil { //nolint:gosec // test coordination file
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for detached child PID in %s", pidFile)
		}
		time.Sleep(10 * time.Millisecond)
	}

	g := &GosvnHTTPD{process: proc}
	if stopErr := g.StopGraceful(2 * time.Second); stopErr != nil {
		t.Fatalf("StopGraceful: %v", stopErr)
	}
	proc.tree.mu.Lock()
	job := proc.tree.job
	proc.tree.mu.Unlock()
	if job != 0 {
		t.Fatalf("Windows Job Object handle leaked after StopGraceful: job=%v", job)
	}
}
