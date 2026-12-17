package process

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"time"
)

// drainTimeout bounds the wait for the output pipes to reach EOF after the
// delay expired and the processes Wait can reach have been ended. EOF is then
// immediate unless a process that is still running holds a write end, which
// is how Wait detects such a process. Same value as step-runner's
// gracefulexitcmd.
const drainTimeout = 2 * time.Second

// ErrOutputStillHeld is joined to the error Wait returns when the output
// pipes were still held open after the delay expired, the processes Wait can
// reach were ended, and the drain timeout passed. A process that holds them
// is then still running, and may still hold files open.
var ErrOutputStillHeld = errors.New("a process that could not be ended still holds the output open")

// waitDelayResult combines the result of exec.Cmd.Wait with the outcome of
// outputPipes.wait. When the delay expired, the result matches
// exec.ErrWaitDelay whatever the exit status, joined with the
// *exec.ExitError for a non-zero or signal exit, so callers can tell that
// output was cut short. exec.Cmd alone reports ErrWaitDelay only after a
// successful exit. When the output was still held after the drain, the
// result also matches ErrOutputStillHeld.
func waitDelayResult(expired, held bool, err, copyErr error) error {
	result := expiryResult(expired, err, copyErr)
	if expired && held {
		return errors.Join(result, ErrOutputStillHeld)
	}
	return result
}

func expiryResult(expired bool, err, copyErr error) error {
	switch {
	case !expired && err == nil:
		return copyErr
	case !expired:
		return err
	case errors.Is(err, exec.ErrWaitDelay):
		return err
	case err == nil:
		return errors.Join(exec.ErrWaitDelay, copyErr)
	default:
		return errors.Join(err, exec.ErrWaitDelay)
	}
}

// terminationNotifier is implemented by commands whose Wait behaves
// differently once KillAndWait has started to terminate them.
type terminationNotifier interface {
	terminationStarted()
}

// wait waits up to delay for the copies to finish after the process has
// exited. If they have not, it calls stop to end the processes still holding
// the pipes, waits up to drainTimeout for the rest of the output, then
// abandons the copies. It reports whether the delay expired, whether the
// pipes were still held after the drain, and the copy error.
//
// If terminating reports true when the delay expires, the command is being
// cancelled and its descendants are shutting down within the graceful kill
// timeout, so wait does not stop them and waits for the copies as it would
// without a delay: until every process holding the pipes has closed them.
// KillAndWait's force kill ends the processes it can reach, but not one
// outside the command's process group or job object.
func (p *outputPipes) wait(delay time.Duration, terminating func() bool, stop func()) (expired, held bool, copyErr error) {
	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-p.done:
		return false, false, p.copyErr
	case <-timer.C:
	}

	if terminating != nil && terminating() {
		<-p.done
		return false, false, p.copyErr
	}

	if stop != nil {
		stop()
	}

	drainTimer := time.NewTimer(drainTimeout)
	defer drainTimer.Stop()

	select {
	case <-p.done:
		return true, false, p.copyErr
	case <-drainTimer.C:
	}

	p.closeReaders()
	<-p.done
	return true, true, p.copyErr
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

	// done is closed once the copies have finished, or at once if the
	// command failed to start, so that every Wait returns. copyErr is the
	// first copy error, set before done is closed.
	done    chan struct{}
	copyErr error
}

func newOutputPipes(c *exec.Cmd) (*outputPipes, error) {
	p := &outputPipes{done: make(chan struct{})}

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
		// Close in case the copy stopped on a write error, so the child's
		// next write fails (SIGPIPE or EPIPE on Unix) rather than blocking
		// on a full pipe.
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
		close(p.done)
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
		p.copyErr = firstErr
		close(p.done)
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
