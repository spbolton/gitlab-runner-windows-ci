//go:build aix || android || darwin || dragonfly || freebsd || hurd || illumos || linux || netbsd || openbsd || solaris || zos

package process

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

type osCmd struct {
	internal *exec.Cmd
	options  CommandOptions
}

func (c *osCmd) Start() error {
	setProcessGroup(c.internal)
	return c.internal.Start()
}

func (c *osCmd) Wait() error {
	err := c.internal.Wait()
	if errors.Is(err, exec.ErrWaitDelay) && c.internal.Process != nil {
		// A descendant still holds the output pipes after the main
		// process exited. Kill the whole process group so it does
		// not outlive the command, mirroring job-object close on
		// Windows. This also covers cancellation: KillAndWait
		// cannot return before the group is killed, even if the
		// descendant ignored SIGTERM. A descendant that called
		// setsid has left the group and cannot be reached here;
		// Wait is still bounded by WaitDelay in that case.
		_ = syscall.Kill(-c.internal.Process.Pid, syscall.SIGKILL)
	}

	return err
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

func setProcessGroup(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}
}

func EnsureSubprocessTerminationOnExit() error {
	// Currently unsupported on non-Windows
	return nil
}
