package process

import (
	"fmt"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"

	"github.com/sirupsen/logrus"
	"golang.org/x/sys/windows"
)

type osCmd struct {
	internal *exec.Cmd
	options  CommandOptions

	// A job object to helper ensure processes are killed, plus a Once
	// to ensure the job object is only closed one.
	jobObject windows.Handle
	once      sync.Once

	// watcherDone is closed when the containment watcher goroutine returns.
	// It is nil when no watcher was started. Prototype only: it lets tests
	// observe watcher exit without polling.
	watcherDone chan struct{}

	// jobCloseCount counts executions of the sync.Once body in
	// closeJobObject. Prototype only: it lets tests prove the job object
	// is closed exactly once when the watcher, Wait and ForceKill race.
	jobCloseCount atomic.Int32
}

func (c *osCmd) Start() error {
	setProcessGroup(c.internal)

	if c.options.UseWindowsJobObject {
		jobObj, err := createJobObject(!c.options.DisableWindowsBreakaway)
		if err != nil {
			return fmt.Errorf("starting OS command: %w", err)
		}
		c.jobObject = jobObj
	}

	err := c.internal.Start()
	if err != nil {
		return fmt.Errorf("starting OS command: %w", err)
	}

	if c.options.UseWindowsJobObject {
		// Any failures here are ignored, since we've already started the process running.
		if err := AssignPidToJobObject(c.internal.Process.Pid, c.jobObject); err != nil {
			c.options.Logger.Warn("assigning process to job object:", err)
		} else {
			c.startContainmentWatcher()
		}
	}
	return nil
}

// startContainmentWatcher closes the job object as soon as the main
// process exits, instead of waiting for Wait to return. With
// JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE set, closing the last job handle
// terminates every descendant still in the job, so a descendant that
// inherits the stdout/stderr pipes is killed promptly and Wait can
// return without relying on WaitDelay. WaitDelay remains the bound for
// descendants that break away from the job (JOB_OBJECT_LIMIT_BREAKAWAY_OK)
// or otherwise escape it while holding a pipe.
//
// The watcher opens its own SYNCHRONIZE handle immediately after Start.
// exec.Cmd keeps its own process handle until Wait, so the process object
// still exists even if the main process has already exited: OpenProcess
// succeeds and WaitForSingleObject returns at once. The open handle also
// pins the process object, so PID reuse cannot make the watcher wait on
// an unrelated process.
//
// If OpenProcess fails, no watcher is started and behaviour falls back to
// closing the job object from Wait, as before. closeJobObject is guarded
// by sync.Once and shared with Wait and with the killer (which holds this
// same *osCmd), so the job handle is closed exactly once whichever of
// the three fires first.
func (c *osCmd) startContainmentWatcher() {
	if c.internal.Process == nil {
		return
	}

	handle, err := windows.OpenProcess(
		windows.SYNCHRONIZE,
		false,
		uint32(c.internal.Process.Pid), //nolint:gosec // PID is non-negative.
	)
	if err != nil {
		c.options.Logger.Warn(
			"opening process handle for containment watcher, job object will be closed by Wait:",
			err,
		)
		return
	}

	c.watcherDone = make(chan struct{})

	go func() {
		defer close(c.watcherDone)
		defer func() {
			_ = windows.CloseHandle(handle)
		}()

		event, err := windows.WaitForSingleObject(handle, windows.INFINITE)
		if err != nil {
			c.options.Logger.Warn("containment watcher wait:", err)
			return
		}
		if event != windows.WAIT_OBJECT_0 {
			c.options.Logger.Warn("containment watcher wait returned unexpected event:", event)
			return
		}

		c.closeJobObject()
	}()
}

func (c *osCmd) Wait() error {
	err := c.internal.Wait()
	c.closeJobObject()
	return err
}

func (c *osCmd) Process() *os.Process {
	return c.internal.Process
}

func newOSCmd(c *exec.Cmd, options CommandOptions) Commander {
	return &osCmd{
		internal: c,
		options:  options,
	}
}

func (c *osCmd) closeJobObject() {
	if !c.options.UseWindowsJobObject {
		return
	}
	c.once.Do(func() {
		c.jobCloseCount.Add(1)
		windows.CloseHandle(c.jobObject)
	})
}

func setProcessGroup(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP,
	}
}

// CreateJobObject creates a job object that allows breakaway, preserving
// the historical behaviour for existing callers (the runner-wide job in
// EnsureSubprocessTerminationOnExit and the stub SSH server). Prototype
// exploration: the three job scopes (runner-wide, per-command, stub SSH)
// may want different breakaway policies, so the flag is parameterised
// below rather than baked in.
func CreateJobObject() (windows.Handle, error) {
	return createJobObject(true)
}

// CreateJobObjectWithBreakaway creates a job object with an explicit
// breakaway policy. With allowBreakaway false, a descendant that tries
// CREATE_BREAKAWAY_FROM_JOB fails to start instead of escaping the job.
func CreateJobObjectWithBreakaway(allowBreakaway bool) (windows.Handle, error) {
	return createJobObject(allowBreakaway)
}

func createJobObject(allowBreakaway bool) (windows.Handle, error) {
	jobObj, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, fmt.Errorf("creating job object: %w", err)
	}

	limitFlags := uint32(windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE)
	if allowBreakaway {
		// Allow subprocesses to explicitly avoid termination using CREATE_BREAKAWAY_FROM_JOB
		limitFlags |= windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK
	}

	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: limitFlags,
		},
	}

	if _, err = windows.SetInformationJobObject(
		jobObj,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info))); err != nil {
		return 0, fmt.Errorf("setting job object information: %w", err)
	}

	return jobObj, nil
}

func AssignProcessToJobObject(processHandle windows.Handle, jobObject windows.Handle) error {
	if err := windows.AssignProcessToJobObject(jobObject, processHandle); err != nil {
		return fmt.Errorf("failed to assign process to job: %w", err)
	}

	return nil
}

// Assign the process with specified PID to the specified job object. Processes created as children of that one will
// also be assigned to the job. When the last handle on the job is closed, all associated processes will be terminated.
func AssignPidToJobObject(pid int, jobObject windows.Handle) error {
	procHandle, err := FindProcessHandleFromPID(pid)
	if err != nil {
		return fmt.Errorf("failed to retrieve handle for process: %w", err)
	}
	defer windows.CloseHandle(procHandle)

	return AssignProcessToJobObject(procHandle, jobObject)
}

func FindProcessHandleFromPID(pid int) (windows.Handle, error) {
	const desiredAccess = windows.PROCESS_TERMINATE | windows.PROCESS_SET_QUOTA | windows.SYNCHRONIZE
	handle, err := windows.OpenProcess(desiredAccess, false, uint32(pid))
	if err != nil {
		return 0, fmt.Errorf("calling OpenProcess: %w", err)
	}

	return handle, nil
}

// EnsureSubprocessTerminationOnExit This ensures that all runner subprocesses are terminated if the runner process stops for any reason
// This ensures no stale CI jobs linger and use the same CI job directories
func EnsureSubprocessTerminationOnExit() error {
	return EnsureSubprocessTerminationOnExitWithBreakaway(true)
}

// EnsureSubprocessTerminationOnExitWithBreakaway is
// EnsureSubprocessTerminationOnExit with an explicit breakaway policy
// for the runner-wide job. Prototype exploration: with allowBreakaway
// false, a subprocess cannot break away from the runner-wide job at all,
// which is stronger containment but may break per-command jobs nested
// inside it if their breakaway attempts are governed by the outer job.
// That interaction is what the nested-job tests probe. The default
// wrapper above preserves the current allow-breakaway behaviour.
func EnsureSubprocessTerminationOnExitWithBreakaway(allowBreakaway bool) error {
	const MinWindowsVersionSupportingNestedJobs uint32 = 9200 // Windows 8 / Server 2012

	// To support per-command Windows Job wrapping as well, we wrap the whole runner in a job only if nesting is supported.
	version := windows.RtlGetVersion()
	if version.BuildNumber < MinWindowsVersionSupportingNestedJobs {
		logrus.Warn("Windows version is too old, skipping process encapsulation.\nPlease upgrade to a supported windows version: https://docs.gitlab.com/runner/install/support-policy/#windows-version-support")
		return nil
	}

	jobObject, err := createJobObject(allowBreakaway)
	if err != nil {
		return fmt.Errorf("creating job object: %w", err)
	}

	if err := AssignProcessToJobObject(windows.CurrentProcess(), jobObject); err != nil {
		_ = windows.CloseHandle(jobObject)
		return fmt.Errorf("assigning process to job object: %w", err)
	}

	// Intentionally leak the job handle. It should only be closed on process termination.
	return nil
}
