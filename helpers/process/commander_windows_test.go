//go:build windows && !integration

package process

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestNewOSCmdWaitDelayClosesJobObject checks that, when the delay expires,
// Wait closes the job object, which ends a descendant that is in the job and
// holds the output pipe. Without the job object the descendant keeps
// running, and Wait is still bounded.
func TestNewOSCmdWaitDelayClosesJobObject(t *testing.T) {
	tests := map[string]struct {
		useJobObject bool
		wantEnded    bool
	}{
		"job object ends the descendant":             {useJobObject: true, wantEnded: true},
		"without job object the descendant survives": {useJobObject: false, wantEnded: false},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			pidFile := helperPIDFile(t)

			var stdout bytes.Buffer
			cmd := NewOSCmd(os.Args[0], []string{"-test.run=^TestHelperProcessWaitDelayWindows$", "--", "parent"}, CommandOptions{
				Env:                 append(os.Environ(), "GO_WANT_HELPER_PROCESS=1", "GO_HELPER_PID_FILE="+pidFile),
				Stdout:              &stdout,
				Stderr:              &stdout,
				WaitDelay:           500 * time.Millisecond,
				UseWindowsJobObject: tt.useJobObject,
			})
			require.NoError(t, cmd.Start())

			start := time.Now()
			err := cmd.Wait()
			assert.ErrorIs(t, err, exec.ErrWaitDelay)
			assert.Less(t, time.Since(start), 5*time.Second)
			// A descendant that was not ended still holds the output.
			assert.Equal(t, !tt.wantEnded, errors.Is(err, ErrOutputStillHeld))

			// The descendant writes its PID before the parent exits.
			require.FileExists(t, pidFile)
			assert.Equal(t, tt.wantEnded, descendantEnded(pidFile, time.Second))
		})
	}
}

// descendantEnded reports whether the descendant whose PID is in pidFile
// has exited, or exits within timeout.
func descendantEnded(pidFile string, timeout time.Duration) bool {
	p, err := findHelperDescendant(pidFile)
	if err != nil {
		// Windows cannot open a process that has exited and been released.
		return true
	}
	defer func() { _ = p.Release() }()

	exited := make(chan struct{})
	go func() {
		_, _ = p.Wait()
		close(exited)
	}()

	select {
	case <-exited:
		return true
	case <-time.After(timeout):
		return false
	}
}

func TestHelperProcessWaitDelayWindows(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") != "1" {
		return
	}

	switch os.Args[len(os.Args)-1] {
	case "parent":
		child := exec.Command(os.Args[0], "-test.run=^TestHelperProcessWaitDelayWindows$", "--", "descendant")
		child.Stdout = os.Stdout
		child.Stderr = os.Stderr
		child.Env = os.Environ()
		if err := child.Start(); err != nil {
			os.Exit(2)
		}
		// Wait for the descendant to record its PID, then exit, leaving
		// it holding the stdout pipe.
		pidFile := os.Getenv("GO_HELPER_PID_FILE")
		for range 100 {
			if _, err := os.Stat(pidFile); err == nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		os.Exit(0)
	case "descendant":
		writeHelperPID()
		time.Sleep(30 * time.Second)
	}
}
