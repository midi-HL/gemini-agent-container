//go:build windows

package main

import (
	"fmt"
	"os/exec"
	"syscall"
)

func configureCommand(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}
	// Tools attach a Job Object before resuming the child (below). Other
	// existing callers keep exec.CommandContext's default cancellation.
}

var (
	kernel32           = syscall.NewLazyDLL("kernel32.dll")
	createJobObject    = kernel32.NewProc("CreateJobObjectW")
	assignProcessToJob = kernel32.NewProc("AssignProcessToJobObject")
	terminateJobObject = kernel32.NewProc("TerminateJobObject")
	resumeProcess      = syscall.NewLazyDLL("ntdll.dll").NewProc("NtResumeProcess")
)

func prepareCommandTree(cmd *exec.Cmd) (func() error, func(), error) {
	if err := resumeProcess.Find(); err != nil {
		return nil, nil, fmt.Errorf("locate process resume API: %w", err)
	}
	job, _, err := createJobObject.Call(0, 0)
	if job == 0 {
		return nil, nil, fmt.Errorf("create process job: %w", err)
	}
	cleanup := func() { _ = syscall.CloseHandle(syscall.Handle(job)) }
	// Starting suspended prevents scripts from spawning an untracked child in
	// the interval between CreateProcess and AssignProcessToJobObject.
	cmd.SysProcAttr.CreationFlags |= 0x00000004 // CREATE_SUSPENDED
	cmd.Cancel = func() error {
		ok, _, err := terminateJobObject.Call(job, 1)
		if ok == 0 {
			return fmt.Errorf("terminate process job: %w", err)
		}
		return nil
	}
	afterStart := func() error {
		const access = 0x0100 | 0x0001 | 0x0800 // SET_QUOTA | TERMINATE | SUSPEND_RESUME
		process, err := syscall.OpenProcess(access, false, uint32(cmd.Process.Pid))
		if err != nil {
			return fmt.Errorf("open suspended process: %w", err)
		}
		defer syscall.CloseHandle(process)
		if ok, _, err := assignProcessToJob.Call(job, uintptr(process)); ok == 0 {
			return fmt.Errorf("assign process job: %w", err)
		}
		if status, _, _ := resumeProcess.Call(uintptr(process)); int32(status) < 0 {
			return fmt.Errorf("resume process failed (NTSTATUS %#x)", uint32(status))
		}
		return nil
	}
	return afterStart, cleanup, nil
}
