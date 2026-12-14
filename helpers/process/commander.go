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

	UseWindowsJobObject bool

	// DisableWindowsBreakaway omits JOB_OBJECT_LIMIT_BREAKAWAY_OK from
	// the per-command Windows job object, so a descendant that tries
	// CREATE_BREAKAWAY_FROM_JOB fails to start instead of escaping the
	// job. The default (false) preserves the current behaviour, where
	// breakaway is allowed and WaitDelay is the only bound on a
	// breakaway descendant holding a pipe. Prototype only: whether this
	// should be a runner-wide setting, a per-job setting, or neither is
	// the open question. Ignored on non-Windows platforms and when
	// UseWindowsJobObject is false.
	DisableWindowsBreakaway bool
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
	return newOSCmd(c, options)
}
