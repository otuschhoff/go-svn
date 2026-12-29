//go:build windows

package servers

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const windowsStillActiveExitCode = 259

type processTree struct {
	cmd *exec.Cmd
	mu  sync.Mutex
	job windows.Handle
}

func prepareProcessTree(cmd *exec.Cmd) (*processTree, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("create job object: %w", err)
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
		},
	}
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), //nolint:gosec // Win32 SetInformationJobObject requires address of stack JOBOBJECT_EXTENDED_LIMIT_INFORMATION
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		_ = windows.CloseHandle(job)
		return nil, fmt.Errorf("configure job object: %w", err)
	}
	tree := &processTree{cmd: cmd, job: job}
	if cmd != nil {
		cmd.Cancel = tree.killJob
	}
	return tree, nil
}

func (t *processTree) attachStartedProcess() error {
	if t == nil || t.cmd == nil || t.cmd.Process == nil {
		return nil
	}
	// Resume-free ownership attachment: open the newly started root process and
	// assign it to the Job Object so all descendants inherit job membership and
	// remain terminable even if the root process exits early.
	pid := uint32(t.cmd.Process.Pid) //nolint:gosec // OS PID fits uint32 on Windows
	procHandle, err := windows.OpenProcess(
		windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION,
		false,
		pid,
	)
	if err != nil {
		return fmt.Errorf("open process %d for job assignment: %w", pid, err)
	}
	defer func() { _ = windows.CloseHandle(procHandle) }()

	t.mu.Lock()
	job := t.job
	t.mu.Unlock()
	if err := windows.AssignProcessToJobObject(job, procHandle); err != nil {
		var exitCode uint32
		if codeErr := windows.GetExitCodeProcess(procHandle, &exitCode); codeErr == nil && exitCode != windowsStillActiveExitCode {
			return nil
		}
		return fmt.Errorf("assign process %d to job object: %w", pid, err)
	}
	return nil
}

func (t *processTree) killJob() error {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	job := t.job
	t.job = 0
	t.mu.Unlock()
	if job == 0 {
		return nil
	}
	termErr := windows.TerminateJobObject(job, 1)
	closeErr := windows.CloseHandle(job)
	if termErr != nil {
		return fmt.Errorf("terminate job object: %w", termErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close job object: %w", closeErr)
	}
	return nil
}

func (t *processTree) release() {
	_ = t.killJob()
}

func (t *processTree) terminate(done <-chan struct{}, cancel context.CancelFunc) error {
	var errs []error
	if err := t.killJob(); err != nil {
		errs = append(errs, err)
	}
	if cancel != nil {
		cancel()
	}
	if done == nil {
		return errors.Join(errs...)
	}
	select {
	case <-done:
	case <-time.After(processKillWait):
		if t != nil && t.cmd != nil && t.cmd.Process != nil {
			_ = t.cmd.Process.Kill()
		}
		<-done
		errs = append(errs, fmt.Errorf("process did not finish waiting within %s", processKillWait))
	}
	return errors.Join(errs...)
}
