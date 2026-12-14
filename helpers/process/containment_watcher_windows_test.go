package process

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

type containmentTestLogger struct{}

func (containmentTestLogger) WithFields(logrus.Fields) Logger {
	return containmentTestLogger{}
}

func (containmentTestLogger) Warn(...interface{}) {}

const containmentHelperEnv = "GO_CONTAINMENT_WATCHER_HELPER"

// TestContainmentWatcherHelper is re-executed as the main process by the
// containment watcher tests. It spawns a ping descendant that inherits
// stdout, reports the descendant PID, then exits or sleeps depending on
// the mode. It is a no-op in a normal test run.
func TestContainmentWatcherHelper(t *testing.T) {
	mode := os.Getenv(containmentHelperEnv)
	if mode == "" {
		return
	}

	// Give the parent time to assign this process to the job object and
	// start the containment watcher before the descendant is spawned.
	// Assignment happens after Start, so a descendant spawned immediately
	// could race it and land outside the job.
	time.Sleep(500 * time.Millisecond)

	ping := exec.Command("ping", "-n", "30", "127.0.0.1")
	ping.Stdout = os.Stdout
	ping.Stderr = os.Stdout
	if mode == "breakaway" {
		ping.SysProcAttr = &syscall.SysProcAttr{
			CreationFlags: windows.CREATE_BREAKAWAY_FROM_JOB,
		}
	}

	if err := ping.Start(); err != nil {
		fmt.Fprintln(os.Stdout, "start ping:", err)
		os.Exit(2)
	}

	fmt.Fprintf(os.Stdout, "DESCENDANT_PID=%d\n", ping.Process.Pid)

	if mode == "spawn-and-sleep" {
		time.Sleep(30 * time.Second)
	}

	os.Exit(0)
}

func startContainmentHelper(
	t *testing.T,
	mode string,
	waitDelay time.Duration,
) (*osCmd, *bytes.Buffer, time.Time) {
	t.Helper()

	cmd := exec.Command(os.Args[0], "-test.run=^TestContainmentWatcherHelper$")
	cmd.Env = append(os.Environ(), containmentHelperEnv+"="+mode)

	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.WaitDelay = waitDelay

	options := CommandOptions{
		Logger:              containmentTestLogger{},
		UseWindowsJobObject: true,
	}

	commander, ok := newOSCmd(cmd, options).(*osCmd)
	require.True(t, ok)

	started := time.Now()
	require.NoError(t, commander.Start())
	require.NotNil(t, commander.watcherDone, "containment watcher was not started")

	return commander, &output, started
}

func descendantPID(t *testing.T, output string) int {
	t.Helper()

	for _, line := range strings.Split(output, "\n") {
		if strings.HasPrefix(line, "DESCENDANT_PID=") {
			pid, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "DESCENDANT_PID=")))
			require.NoError(t, err)
			return pid
		}
	}

	t.Fatalf("descendant PID not found in output: %q", output)
	return 0
}

func processExited(pid int) bool {
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return true
	}
	defer func() {
		_ = windows.CloseHandle(handle)
	}()

	event, err := windows.WaitForSingleObject(handle, 0)
	return err == nil && event == windows.WAIT_OBJECT_0
}

func waitWithTimeout(t *testing.T, cmd *osCmd, timeout time.Duration) error {
	t.Helper()

	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()

	select {
	case err := <-done:
		return err
	case <-time.After(timeout):
		t.Fatalf("Wait did not return within %s", timeout)
		return nil
	}
}

// The watcher must close the job object when the main process exits,
// before Wait is even called, killing the descendant that holds the
// stdout pipe. Wait then returns promptly instead of waiting for
// WaitDelay or for the descendant to finish.
func TestContainmentWatcherKillsDescendantOnMainExit(t *testing.T) {
	cmd, output, started := startContainmentHelper(t, "spawn-and-exit", 10*time.Second)

	require.Eventually(t, func() bool {
		return cmd.jobCloseCount.Load() == 1
	}, 3*time.Second, 10*time.Millisecond,
		"watcher did not close the job object promptly on main exit")

	select {
	case <-cmd.watcherDone:
	case <-time.After(3 * time.Second):
		t.Fatal("containment watcher goroutine did not return")
	}

	err := waitWithTimeout(t, cmd, 5*time.Second)
	require.NoError(t, err)
	assert.Less(t, time.Since(started), 5*time.Second)
	assert.Equal(t, int32(1), cmd.jobCloseCount.Load())

	pid := descendantPID(t, output.String())
	require.Eventually(t, func() bool {
		return processExited(pid)
	}, 3*time.Second, 10*time.Millisecond, "descendant was not killed")
}

// A descendant that breaks away from the job is not killed by the
// watcher closing it, so WaitDelay is what bounds Wait.
func TestContainmentWatcherBreakawayBoundedByWaitDelay(t *testing.T) {
	cmd, output, started := startContainmentHelper(t, "breakaway", 500*time.Millisecond)

	err := waitWithTimeout(t, cmd, 5*time.Second)
	require.ErrorIs(t, err, exec.ErrWaitDelay)
	assert.Less(t, time.Since(started), 5*time.Second)
	assert.Equal(t, int32(1), cmd.jobCloseCount.Load())

	select {
	case <-cmd.watcherDone:
	case <-time.After(3 * time.Second):
		t.Fatal("containment watcher goroutine did not return")
	}

	pid := descendantPID(t, output.String())
	assert.False(t, processExited(pid), "breakaway descendant should survive the job close")

	// Clean up the breakaway descendant, which is outside the job and
	// would otherwise ping for 30 seconds.
	descendant, err := os.FindProcess(pid)
	require.NoError(t, err)
	require.NoError(t, descendant.Kill())
	require.Eventually(t, func() bool {
		return processExited(pid)
	}, 3*time.Second, 10*time.Millisecond, "breakaway descendant was not cleaned up")
}

// ForceKill, the watcher and Wait all race to close the job object.
// The shared *osCmd and its sync.Once must make that exactly once.
func TestContainmentWatcherForceKillRaceClosesJobOnce(t *testing.T) {
	cmd, output, started := startContainmentHelper(t, "spawn-and-sleep", 10*time.Second)

	// Let the helper spawn its descendant.
	time.Sleep(1500 * time.Millisecond)

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- cmd.Wait()
	}()

	killDone := make(chan struct{}, 1)
	go func() {
		newKiller(containmentTestLogger{}, cmd).ForceKill()
		killDone <- struct{}{}
	}()

	select {
	case <-waitDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Wait did not return after ForceKill")
	}

	select {
	case <-killDone:
	case <-time.After(5 * time.Second):
		t.Fatal("ForceKill did not return")
	}

	select {
	case <-cmd.watcherDone:
	case <-time.After(3 * time.Second):
		t.Fatal("containment watcher goroutine did not return")
	}

	assert.Less(t, time.Since(started), 5*time.Second)
	assert.Equal(t, int32(1), cmd.jobCloseCount.Load(),
		"job object must be closed exactly once")

	pid := descendantPID(t, output.String())
	require.Eventually(t, func() bool {
		return processExited(pid)
	}, 3*time.Second, 10*time.Millisecond, "descendant was not killed")
}
