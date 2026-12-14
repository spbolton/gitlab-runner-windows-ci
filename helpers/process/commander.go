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
	ProcessState() *os.ProcessState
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
	// expires, Wait ends the processes it can reach, waits briefly for the
	// rest of the output, and returns an error matching exec.ErrWaitDelay
	// whatever the exit status. On Unix it kills the process group; on
	// Windows it closes the job object, when enabled. Descendants that left
	// the group or job (setsid, breakaway) keep running; Wait is still
	// bounded, and when one of them still holds the output the error also
	// matches ErrOutputStillHeld.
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
