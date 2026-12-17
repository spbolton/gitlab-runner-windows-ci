//go:build aix || android || darwin || dragonfly || freebsd || hurd || illumos || linux || netbsd || openbsd || solaris || zos

package process

import (
	"errors"
	"os"
	"os/exec"
	"sync/atomic"
	"syscall"
)

type osCmd struct {
	internal *exec.Cmd
	options  CommandOptions

	// output is set when WaitDelay is used. It owns the stdout and stderr
	// pipes so that Wait can tell when the delay expired, which
	// exec.ErrWaitDelay alone does not report when the process exited
	// with a non-zero status.
	output *outputPipes

	// terminating is set by KillAndWait, after which Wait no longer applies
	// WaitDelay, so descendants keep the configured graceful kill timeout.
	terminating atomic.Bool
}

func (c *osCmd) Start() error {
	setProcessGroup(c.internal)

	if c.options.WaitDelay > 0 {
		output, err := newOutputPipes(c.internal)
		if err != nil {
			return err
		}
		c.output = output
	}

	err := c.internal.Start()
	if c.output != nil {
		c.output.started(err == nil)
	}

	return err
}

// Wait waits for the process to exit and for its output to be copied.
//
// When WaitDelay is set and a descendant still holds the output pipes
// WaitDelay after the process exited, Wait kills the process group, drains
// what is left in the pipes, and returns. The returned error then matches
// exec.ErrWaitDelay, joined with the *exec.ExitError when the process exited
// non-zero or by a signal, so callers can tell that the delay expired
// whatever the exit status. Without this, Wait would block until every
// descendant closed the pipes, and on expiry exec.Cmd alone reports
// ErrWaitDelay only for a successful exit and does not kill anything.
//
// A descendant that left the group (setsid) and holds the pipes is not
// killed; the error then also matches ErrOutputStillHeld, and its next write
// to the output fails with EPIPE, or raises SIGPIPE when the process does
// not ignore it. Descendants that do not hold the pipes, such as a
// background process with redirected output, are left running when the
// copies finish within WaitDelay, but the group kill on expiry ends them
// too. Once KillAndWait has started to terminate the command, Wait waits as
// it would without WaitDelay, so descendants keep the configured graceful
// kill timeout.
func (c *osCmd) Wait() error {
	err := c.internal.Wait()
	if errors.Is(err, exec.ErrWaitDelay) && !c.terminating.Load() {
		// exec gave up on its own stdin copy.
		c.killProcessGroup()
	}

	if c.output == nil {
		return err
	}

	expired, held, copyErr := c.output.wait(c.options.WaitDelay, c.terminating.Load, c.killProcessGroup)
	return waitDelayResult(expired, held, err, copyErr)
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

// killProcessGroup sends SIGKILL to the process group created by Start.
// ESRCH (the group is already empty) is expected and ignored.
func (c *osCmd) killProcessGroup() {
	if c.internal.Process == nil {
		return
	}

	err := syscall.Kill(-c.internal.Process.Pid, syscall.SIGKILL)
	if err != nil && !errors.Is(err, syscall.ESRCH) && c.options.Logger != nil {
		c.options.Logger.Warn("Failed to kill process group after wait delay:", err)
	}
}

func newOSCmd(c *exec.Cmd, options CommandOptions) Commander {
	return &osCmd{
		internal: c,
		options:  options,
	}
}

func setProcessGroup(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}
}

func EnsureSubprocessTerminationOnExit() error {
	// Currently unsupported on non-Windows
	return nil
}
