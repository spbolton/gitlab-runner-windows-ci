//go:build aix || android || darwin || dragonfly || freebsd || hurd || illumos || linux || netbsd || openbsd || solaris || zos

package process

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"
)

type osCmd struct {
	internal *exec.Cmd
	options  CommandOptions

	// output is set when WaitDelay is used. It owns the stdout and stderr
	// pipes so that Wait can tell when the delay expired, which
	// exec.ErrWaitDelay alone does not report when the process exited
	// with a non-zero status.
	output *outputPipes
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

// drainTimeout bounds the wait for the output pipes to reach EOF after the
// process group has been killed. EOF is immediate unless a process that left
// the group (setsid, double fork) still holds a write end. Same value as
// step-runner's gracefulexitcmd.
const drainTimeout = 2 * time.Second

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
// Descendants that do not hold the pipes, such as a background process with
// redirected output, are left running, as before.
func (c *osCmd) Wait() error {
	err := c.internal.Wait()
	if errors.Is(err, exec.ErrWaitDelay) {
		// exec gave up on its own stdin copy.
		c.killProcessGroup()
	}

	if c.output == nil {
		return err
	}

	timer := time.NewTimer(c.options.WaitDelay)
	defer timer.Stop()

	select {
	case copyErr := <-c.output.done:
		if err == nil {
			err = copyErr
		}
		return err
	case <-timer.C:
	}

	c.killProcessGroup()

	drain := time.NewTimer(drainTimeout)
	defer drain.Stop()

	var copyErr error
	select {
	case copyErr = <-c.output.done:
	case <-drain.C:
		c.output.closeReaders()
		copyErr = <-c.output.done
	}

	if errors.Is(err, exec.ErrWaitDelay) {
		return err
	}
	if err == nil {
		return errors.Join(exec.ErrWaitDelay, copyErr)
	}
	return errors.Join(err, exec.ErrWaitDelay)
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

// outputPipes replaces a command's non-file Stdout and Stderr writers with
// pipes that it copies itself, as exec.Cmd would, so that Wait can see
// whether the copies finished and abandon them if not. It follows the
// pipeOutputs helper in step-runner's gracefulexitcmd, which the
// script_legacy and concrete functions already run scripts with.
type outputPipes struct {
	readers []*os.File
	writers []*os.File
	copies  []func() error
	done    chan error
}

func newOutputPipes(c *exec.Cmd) (*outputPipes, error) {
	p := &outputPipes{done: make(chan error, 1)}

	stdout, err := p.pipe(c.Stdout)
	if err != nil {
		return nil, err
	}

	stderr := stdout
	if !sameWriter(c.Stdout, c.Stderr) {
		stderr, err = p.pipe(c.Stderr)
		if err != nil {
			p.closeWriters()
			p.closeReaders()
			return nil, err
		}
	}

	if stdout != nil {
		c.Stdout = stdout
	}
	if stderr != nil {
		c.Stderr = stderr
	}

	return p, nil
}

// pipe returns the write end to give to the child for w, or nil when w needs
// no pipe: exec.Cmd passes nil and *os.File writers to the child directly.
func (p *outputPipes) pipe(w io.Writer) (*os.File, error) {
	if w == nil {
		return nil, nil
	}
	if _, ok := w.(*os.File); ok {
		return nil, nil
	}

	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, err
	}

	p.readers = append(p.readers, pr)
	p.writers = append(p.writers, pw)
	p.copies = append(p.copies, func() error {
		_, err := io.Copy(w, pr)
		// Close in case the copy stopped on a write error, so the child
		// gets EPIPE rather than blocking on a full pipe.
		_ = pr.Close()
		if errors.Is(err, os.ErrClosed) {
			// closeReaders abandoned the copy after the drain timeout.
			return nil
		}
		return err
	})

	return pw, nil
}

// started closes the parent's copies of the write ends, which belong to the
// child now, and starts copying. If the command failed to start, it releases
// the pipes instead.
func (p *outputPipes) started(ok bool) {
	p.closeWriters()

	if !ok {
		p.closeReaders()
		return
	}

	errs := make(chan error, len(p.copies))
	for _, copyFn := range p.copies {
		go func() { errs <- copyFn() }()
	}

	go func() {
		var firstErr error
		for range p.copies {
			if err := <-errs; err != nil && firstErr == nil {
				firstErr = err
			}
		}
		p.closeReaders()
		p.done <- firstErr
	}()
}

func (p *outputPipes) closeWriters() {
	for _, f := range p.writers {
		_ = f.Close()
	}
}

func (p *outputPipes) closeReaders() {
	for _, f := range p.readers {
		_ = f.Close()
	}
}

// sameWriter reports whether a and b are the same writer, as exec.Cmd does
// when deciding to share one pipe between Stdout and Stderr.
func sameWriter(a, b io.Writer) (same bool) {
	defer func() {
		if recover() != nil {
			same = false
		}
	}()
	return a == b
}
