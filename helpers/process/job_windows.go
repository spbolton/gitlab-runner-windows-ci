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

	// output is set when WaitDelay is used. It owns the stdout and stderr
	// pipes so that Wait can tell when the delay expired, which
	// exec.ErrWaitDelay alone does not report when the process exited
	// with a non-zero status.
	output *outputPipes

	// terminating is set by KillAndWait, after which the graceful and force
	// kill timeouts bound Wait instead of WaitDelay.
	terminating atomic.Bool
}

func (c *osCmd) Start() error {
	setProcessGroup(c.internal)

	if c.options.UseWindowsJobObject {
		jobObj, err := createJobObject(windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE)
		if err != nil {
			return fmt.Errorf("starting OS command: %w", err)
		}
		c.jobObject = jobObj
	}

	if c.options.WaitDelay > 0 {
		output, err := newOutputPipes(c.internal)
		if err != nil {
			c.closeJobObject()
			return fmt.Errorf("starting OS command: %w", err)
		}
		c.output = output
	}

	err := c.internal.Start()
	if c.output != nil {
		c.output.started(err == nil)
	}
	if err != nil {
		c.closeJobObject()
		return fmt.Errorf("starting OS command: %w", err)
	}

	if c.options.UseWindowsJobObject {
		// Any failures here are ignored, since we've already started the process running.
		if err := AssignPidToJobObject(c.internal.Process.Pid, c.jobObject); err != nil {
			c.options.Logger.Warn("assigning process to job object:", err)
		}
	}
	return nil
}

// Wait waits for the process to exit and for its output to be copied.
//
// When WaitDelay is set and the output pipes are still held WaitDelay after
// the process exited, Wait closes the job object, which ends the processes
// still in it, waits briefly for the rest of the output, then stops copying
// and returns. The returned error then matches exec.ErrWaitDelay, joined
// with the *exec.ExitError for a non-zero exit. Processes outside the job,
// or every process when the job object is not used, keep running and can
// no longer write to the job's output; if one still held the output after
// the drain, the error also matches ErrOutputStillHeld. Once
// KillAndWait has started to terminate the command, Wait waits as it would
// without WaitDelay, so descendants keep the configured graceful kill
// timeout.
func (c *osCmd) Wait() error {
	err := c.internal.Wait()

	if c.output != nil {
		expired, held, copyErr := c.output.wait(c.options.WaitDelay, c.terminating.Load, c.closeJobObject)
		err = waitDelayResult(expired, held, err, copyErr)
	}

	c.closeJobObject()
	return err
}

func (c *osCmd) terminationStarted() {
	c.terminating.Store(true)
}

func (c *osCmd) Process() *os.Process {
	return c.internal.Process
}

func (c *osCmd) ProcessState() *os.ProcessState {
	return c.internal.ProcessState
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
		windows.CloseHandle(c.jobObject)
	})
}

func setProcessGroup(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP,
	}
}

// CreateJobObject creates the runner-wide job. It allows breakaway, so a
// program that deliberately leaves the job with CREATE_BREAKAWAY_FROM_JOB
// can outlive the runner.
func CreateJobObject() (windows.Handle, error) {
	return createJobObject(windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE |
		windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK) // Allow subprocesses to explicitly avoid termination using CREATE_BREAKAWAY_FROM_JOB
}

// createJobObject creates a job that kills its processes when closed, with
// the given limits. The per-command job does not allow breakaway, so that
// closing it ends every process the job started, including those started
// from Git Bash, whose runtime breaks away whenever the job allows it.
func createJobObject(limits uint32) (windows.Handle, error) {
	jobObj, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, fmt.Errorf("creating job object: %w", err)
	}

	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: limits,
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
	const MinWindowsVersionSupportingNestedJobs uint32 = 9200 // Windows 8 / Server 2012

	// To support per-command Windows Job wrapping as well, we wrap the whole runner in a job only if nesting is supported.
	version := windows.RtlGetVersion()
	if version.BuildNumber < MinWindowsVersionSupportingNestedJobs {
		logrus.Warn("Windows version is too old, skipping process encapsulation.\nPlease upgrade to a supported windows version: https://docs.gitlab.com/runner/install/support-policy/#windows-version-support")
		return nil
	}

	jobObject, err := CreateJobObject()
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
