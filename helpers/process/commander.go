package process

import (
	"io"
	"os"
	"os/exec"
	"time"
)

type Commander interface {
	Start() error
	Wait() error
	Process() *os.Process
}

type CommandOptions struct {
	Dir string
	Env []string

	Stdout io.Writer
	Stderr io.Writer
	Stdin  io.Reader

	Logger Logger

	GracefulKillTimeout time.Duration
	ForceKillTimeout    time.Duration
	// WaitDelay bounds how long Wait may block after the process has exited
	// while copying output from pipes still held open by descendant processes.
	// Zero disables the bound. See exec.Cmd.WaitDelay. When the bound
	// expires, Wait stops copying the output and returns an error matching
	// exec.ErrWaitDelay whatever the exit status. The descendants holding
	// the output keep running until they next write to it. On Unix that
	// write raises SIGPIPE, which ends a process that does not ignore it;
	// on Windows the write fails. On Windows, closing the job object after
	// Wait, when one is used, still ends the processes in it.
	WaitDelay time.Duration

	UseWindowsJobObject bool
}

// NewOSCmd creates a new implementation of Commander using the os.Cmd from
// os/exec.
func NewOSCmd(executable string, args []string, options CommandOptions) Commander {
	c := exec.Command(executable, args...)
	c.Dir = options.Dir
	c.Env = options.Env
	c.Stdin = options.Stdin
	c.Stdout = options.Stdout
	c.Stderr = options.Stderr
	c.WaitDelay = options.WaitDelay

	return newOSCmd(c, options)
}
