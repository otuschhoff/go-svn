//go:build windows

package servers

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// jobBasicAccountingInfo matches Win32 JOBOBJECT_BASIC_ACCOUNTING_INFORMATION.
type jobBasicAccountingInfo struct {
	TotalUserTime             int64
	TotalKernelTime           int64
	ThisPeriodTotalUserTime   int64
	ThisPeriodTotalKernelTime int64
	TotalPageFaultCount       uint32
	TotalProcesses            uint32
	ActiveProcesses           uint32
	TotalTerminatedProcesses  uint32
}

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
		// Create the root process suspended so attachStartedProcess assigns it to
		// the Job Object before its initial thread can execute or spawn children.
		cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_SUSPENDED}
		cmd.Cancel = tree.requestTerminateJob
	}
	return tree, nil
}

func (t *processTree) attachStartedProcess() error {
	if t == nil || t.cmd == nil || t.cmd.Process == nil {
		return nil
	}
	pid := uint32(t.cmd.Process.Pid) //nolint:gosec // OS PID fits uint32 on Windows
	procHandle, err := windows.OpenProcess(
		windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE,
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
		return fmt.Errorf("assign process %d to job object: %w", pid, err)
	}
	return resumeSuspendedProcessThreads(pid)
}

func resumeSuspendedProcessThreads(pid uint32) error {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return fmt.Errorf("snapshot threads for pid %d: %w", pid, err)
	}
	defer func() { _ = windows.CloseHandle(snap) }()

	var entry windows.ThreadEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	resumed := 0
	for stepErr := windows.Thread32First(snap, &entry); stepErr == nil; stepErr = windows.Thread32Next(snap, &entry) {
		if entry.OwnerProcessID != pid {
			continue
		}
		th, openErr := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, entry.ThreadID)
		if openErr != nil {
			return fmt.Errorf("open thread %d of pid %d: %w", entry.ThreadID, pid, openErr)
		}
		_, resumeErr := windows.ResumeThread(th)
		_ = windows.CloseHandle(th)
		if resumeErr != nil {
			return fmt.Errorf("resume thread %d of pid %d: %w", entry.ThreadID, pid, resumeErr)
		}
		resumed++
	}
	if resumed == 0 {
		return fmt.Errorf("no suspended thread found for pid %d", pid)
	}
	return nil
}

func (t *processTree) requestTerminateJob() error {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	job := t.job
	t.mu.Unlock()
	if job == 0 {
		return nil
	}
	if err := windows.TerminateJobObject(job, 1); err != nil {
		return fmt.Errorf("terminate job object: %w", err)
	}
	return nil
}

func (t *processTree) closeJob() error {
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
	if err := windows.CloseHandle(job); err != nil {
		return fmt.Errorf("close job object: %w", err)
	}
	return nil
}

func (t *processTree) release() {
	_ = t.requestTerminateJob()
	_ = t.closeJob()
}

func waitForJobZeroProcesses(job windows.Handle, deadline time.Time) error {
	if job == 0 {
		return nil
	}
	for {
		var acct jobBasicAccountingInfo
		if err := windows.QueryInformationJobObject(
			job,
			windows.JobObjectBasicAccountingInformation,
			uintptr(unsafe.Pointer(&acct)), //nolint:gosec // Win32 QueryInformationJobObject writes into stack jobBasicAccountingInfo
			uint32(unsafe.Sizeof(acct)),
			nil,
		); err != nil {
			return fmt.Errorf("query job accounting: %w", err)
		}
		if acct.ActiveProcesses == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("job still has %d active process(es) after %s", acct.ActiveProcesses, processKillWait)
		}
		time.Sleep(processPollInterval)
	}
}

func (t *processTree) terminate(done <-chan struct{}, cancel context.CancelFunc) error {
	deadline := time.Now().Add(processKillWait)
	var errs []error
	if err := t.requestTerminateJob(); err != nil {
		errs = append(errs, err)
	}
	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(time.Until(deadline)):
			if t != nil && t.cmd != nil && t.cmd.Process != nil {
				_ = t.cmd.Process.Kill()
			}
			<-done
			errs = append(errs, fmt.Errorf("process did not finish waiting within %s", processKillWait))
		}
	}
	if t != nil {
		t.mu.Lock()
		job := t.job
		t.mu.Unlock()
		if err := waitForJobZeroProcesses(job, deadline); err != nil {
			errs = append(errs, err)
		}
	}
	if err := t.closeJob(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}
