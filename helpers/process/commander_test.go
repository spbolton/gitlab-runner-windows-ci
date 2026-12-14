//go:build !integration

package process

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestNewOSCmdWaitDelay verifies that Wait returns in bounded time when
// the process exits but a grandchild inherits and holds open its stdout
// pipe. Without WaitDelay, Wait would block until the grandchild exits.
func TestNewOSCmdWaitDelay(t *testing.T) {
	var stdout bytes.Buffer

	cmd := NewOSCmd(os.Args[0], []string{"-test.run=^TestHelperProcessWaitDelay$", "--", "parent"}, CommandOptions{
		Env:       append(os.Environ(), "GO_WANT_HELPER_PROCESS=1", "GO_HELPER_PID_FILE="+helperPIDFile(t)),
		Stdout:    &stdout,
		Stderr:    &stdout,
		WaitDelay: 500 * time.Millisecond,
	})
	require.NoError(t, cmd.Start())

	start := time.Now()
	err := cmd.Wait()

	assert.ErrorIs(t, err, exec.ErrWaitDelay)
	assert.Less(t, time.Since(start), 5*time.Second)
}

func TestNewOSCmdWaitDelayNonZeroParent(t *testing.T) {
	var stdout bytes.Buffer
	cmd := NewOSCmd(os.Args[0], []string{"-test.run=^TestHelperProcessWaitDelay$", "--", "parent-fail"}, CommandOptions{
		Env:       append(os.Environ(), "GO_WANT_HELPER_PROCESS=1", "GO_HELPER_PID_FILE="+helperPIDFile(t)),
		Stdout:    &stdout,
		Stderr:    &stdout,
		WaitDelay: 500 * time.Millisecond,
	})

	require.NoError(t, cmd.Start())
	start := time.Now()
	err := cmd.Wait()

	// The delay expired, which Wait reports after a non-zero exit too.
	assert.ErrorIs(t, err, exec.ErrWaitDelay)
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	assert.Equal(t, 3, exitErr.ExitCode())
	require.NotNil(t, cmd.ProcessState())
	assert.Equal(t, 3, cmd.ProcessState().ExitCode())
	assert.Less(t, time.Since(start), 5*time.Second)
}

func TestHelperProcessWaitDelay(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") != "1" {
		return
	}

	switch os.Args[len(os.Args)-1] {
	case "parent", "parent-fail":
		child := exec.Command(os.Args[0], "-test.run=^TestHelperProcessWaitDelay$", "--", "grandchild")
		child.Stdout = os.Stdout
		child.Stderr = os.Stderr
		child.Env = os.Environ()
		if err := child.Start(); err != nil {
			os.Exit(2)
		}
		// Exit immediately, leaving the grandchild holding the stdout pipe.
		if os.Args[len(os.Args)-1] == "parent-fail" {
			os.Exit(3)
		}
		os.Exit(0)
	case "grandchild":
		writeHelperPID()
		time.Sleep(10 * time.Second)
	}
}

// helperPIDFile returns a file for a helper's descendant to write its PID
// to, and stops the descendant when the test ends, so that it does not
// outlive the test where no process group or job object ends it (Windows
// without a job object). A running test binary cannot be removed on
// Windows.
func helperPIDFile(t *testing.T) string {
	t.Helper()

	pidFile := filepath.Join(t.TempDir(), "pid")
	t.Cleanup(func() {
		if p, err := findHelperDescendant(pidFile); err == nil {
			_ = p.Kill()
			_, _ = p.Wait()
		}
	})

	return pidFile
}

// writeHelperPID is called by a helper's descendant to record its PID. The
// rename makes the file appear only once it is complete.
func writeHelperPID() {
	pidFile := os.Getenv("GO_HELPER_PID_FILE")
	if pidFile == "" {
		return
	}

	tmp := pidFile + ".tmp"
	if os.WriteFile(tmp, []byte(strconv.Itoa(os.Getpid())), 0o600) == nil {
		_ = os.Rename(tmp, pidFile)
	}
}

// findHelperDescendant returns the descendant whose PID is in pidFile.
func findHelperDescendant(pidFile string) (*os.Process, error) {
	data, err := os.ReadFile(pidFile)
	if err != nil {
		return nil, err
	}

	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return nil, err
	}

	return os.FindProcess(pid)
}
