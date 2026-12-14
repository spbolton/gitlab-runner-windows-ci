package process

import (
	"bytes"
	"errors"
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
// containment watcher tests. It spawns a ping descendant, reports the
// descendant PID and spawn time, then exits or sleeps depending on the
// mode. Modes:
//
//   - spawn-and-exit: descendant inherits stdout, main exits
//   - spawn-immediate-and-exit: as above, but no startup delay, to probe
//     the assignment race
//   - spawn-and-sleep: descendant inherits stdout, main sleeps
//   - breakaway: descendant breaks away from the job, inherits stdout
//   - background-and-exit: descendant stdout goes to the null device, so
//     it holds no pipe; main exits
//   - breakaway-background-and-exit: breakaway plus null-device stdout
//   - nested-breakaway-allow / nested-breakaway-deny: main assigns
//     itself to a new inner job with breakaway allowed/denied, then
//     spawns a breakaway descendant inheriting stdout
//
// It is a no-op in a normal test run.
func TestContainmentWatcherHelper(t *testing.T) {
	mode := os.Getenv(containmentHelperEnv)
	if mode == "" {
		return
	}

	if mode != "spawn-immediate-and-exit" {
		// Give the parent time to assign this process to the job object
		// and start the containment watcher before the descendant is
		// spawned. Assignment happens after Start, so a descendant
		// spawned immediately could race it and land outside the job.
		time.Sleep(500 * time.Millisecond)
	}

	if strings.HasPrefix(mode, "nested-") {
		inner, err := CreateJobObjectWithBreakaway(mode == "nested-breakaway-allow")
		if err != nil {
			fmt.Fprintln(os.Stdout, "create inner job:", err)
			os.Exit(2)
		}
		// Intentionally leak the inner job handle: process exit closes
		// it, which is part of the semantics under test.
		if err := AssignProcessToJobObject(windows.CurrentProcess(), inner); err != nil {
			fmt.Fprintln(os.Stdout, "assign self to inner job:", err)
			os.Exit(2)
		}
	}

	ping := exec.Command("ping", "-n", "30", "127.0.0.1")
	if strings.Contains(mode, "background") {
		// Nil Stdout/Stderr connects the descendant to the null device,
		// so it holds no pipe back to the parent.
		ping.Stdout = nil
		ping.Stderr = nil
	} else {
		ping.Stdout = os.Stdout
		ping.Stderr = os.Stdout
	}
	if strings.Contains(mode, "breakaway") {
		ping.SysProcAttr = &syscall.SysProcAttr{
			CreationFlags: windows.CREATE_BREAKAWAY_FROM_JOB,
		}
	}

	spawnedAt := time.Now()
	if err := ping.Start(); err != nil {
		fmt.Fprintln(os.Stdout, "start ping:", err)
		os.Exit(2)
	}

	fmt.Fprintf(os.Stdout, "DESCENDANT_PID=%d\n", ping.Process.Pid)
	fmt.Fprintf(os.Stdout, "SPAWN_UNIX_NANO=%d\n", spawnedAt.UnixNano())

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

	cmd, output, started, _ := startContainmentHelperWithOptions(t, mode, waitDelay, false)
	return cmd, output, started
}

func startContainmentHelperWithOptions(
	t *testing.T,
	mode string,
	waitDelay time.Duration,
	disableBreakaway bool,
) (*osCmd, *bytes.Buffer, time.Time, time.Time) {
	t.Helper()

	cmd := exec.Command(os.Args[0], "-test.run=^TestContainmentWatcherHelper$")
	cmd.Env = append(os.Environ(), containmentHelperEnv+"="+mode)

	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.WaitDelay = waitDelay

	options := CommandOptions{
		Logger:                  containmentTestLogger{},
		UseWindowsJobObject:     true,
		DisableWindowsBreakaway: disableBreakaway,
	}

	commander, ok := newOSCmd(cmd, options).(*osCmd)
	require.True(t, ok)

	started := time.Now()
	require.NoError(t, commander.Start())
	startReturned := time.Now()
	require.NotNil(t, commander.watcherDone, "containment watcher was not started")

	return commander, &output, started, startReturned
}

func descendantPID(t *testing.T, output string) int {
	t.Helper()

	pid, ok := parseDescendantPID(output)
	require.True(t, ok, "descendant PID not found in output: %q", output)
	return pid
}

func parseDescendantPID(output string) (int, bool) {
	for _, line := range strings.Split(output, "\n") {
		if strings.HasPrefix(line, "DESCENDANT_PID=") {
			pid, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "DESCENDANT_PID=")))
			if err == nil {
				return pid, true
			}
		}
	}
	return 0, false
}

func spawnUnixNano(t *testing.T, output string) int64 {
	t.Helper()

	for _, line := range strings.Split(output, "\n") {
		if strings.HasPrefix(line, "SPAWN_UNIX_NANO=") {
			nano, err := strconv.ParseInt(
				strings.TrimSpace(strings.TrimPrefix(line, "SPAWN_UNIX_NANO=")), 10, 64)
			require.NoError(t, err)
			return nano
		}
	}

	t.Fatalf("spawn time not found in output: %q", output)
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

func killDescendant(pid int) {
	if descendant, err := os.FindProcess(pid); err == nil {
		_ = descendant.Kill()
	}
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
	killDescendant(pid)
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

// Assignment race quantification, Go helper: the descendant is spawned
// with no startup delay, so it races AssignPidToJobObject in Start.
// A survivor means the descendant was spawned before assignment and
// landed outside the job. The spawn margin (descendant spawn time
// minus Start return, by which assignment has completed) shows how
// much headroom the Go runtime startup gives in practice.
//
// Note the classification grace period: in the first run of this test
// every descendant was still reported alive immediately after Wait
// returned, even though the spawn margin showed assignment had long
// completed and Wait had returned without ErrWaitDelay. Termination
// via job close is asynchronous, so a descendant only counts as a
// survivor if it is still alive after the grace period.
func TestContainmentAssignmentRaceGoHelper(t *testing.T) {
	const iterations = 20

	survivors := 0
	var minMargin, maxMargin, maxTerminationLatency time.Duration

	for i := 0; i < iterations; i++ {
		cmd, output, _, startReturned := startContainmentHelperWithOptions(
			t, "spawn-immediate-and-exit", 500*time.Millisecond, false)

		err := waitWithTimeout(t, cmd, 5*time.Second)
		waitReturned := time.Now()
		pid := descendantPID(t, output.String())

		margin := time.Duration(spawnUnixNano(t, output.String()) - startReturned.UnixNano())
		if i == 0 || margin < minMargin {
			minMargin = margin
		}
		if i == 0 || margin > maxMargin {
			maxMargin = margin
		}

		deadline := time.Now().Add(2 * time.Second)
		for !processExited(pid) && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if latency := time.Since(waitReturned); latency > maxTerminationLatency {
			maxTerminationLatency = latency
		}

		if !processExited(pid) {
			survivors++
			t.Logf("iteration %d: descendant %d survived, margin %s, wait err %v",
				i, pid, margin, err)
			killDescendant(pid)
		}
	}

	t.Logf("assignment race (Go helper): %d/%d survivors, spawn margin min %s max %s, max termination latency after Wait %s",
		survivors, iterations, minMargin, maxMargin, maxTerminationLatency)
	assert.Zero(t, survivors, "descendant escaped the job via the assignment race")
}

// Assignment race quantification, native helper: cmd.exe spawns the
// descendant with start /b, which is much faster than a Go process
// starting up. Classification is by Wait: ErrWaitDelay means the
// descendant held the pipe from outside the job. Survivors ping for
// 10 seconds and then exit on their own.
func TestContainmentAssignmentRaceCmdHelper(t *testing.T) {
	const iterations = 10

	escaped := 0

	for i := 0; i < iterations; i++ {
		internal := exec.Command("cmd", "/C", "start /b ping -n 10 127.0.0.1 & exit /b 0")
		var output bytes.Buffer
		internal.Stdout = &output
		internal.WaitDelay = 500 * time.Millisecond

		options := CommandOptions{
			Logger:              containmentTestLogger{},
			UseWindowsJobObject: true,
		}
		commander, ok := newOSCmd(internal, options).(*osCmd)
		require.True(t, ok)
		require.NoError(t, commander.Start())

		err := waitWithTimeout(t, commander, 5*time.Second)
		if errors.Is(err, exec.ErrWaitDelay) {
			escaped++
			t.Logf("iteration %d: descendant escaped (ErrWaitDelay), output %q", i, output.String())
		} else {
			require.NoError(t, err)
		}
	}

	t.Logf("assignment race (cmd helper): %d/%d escaped", escaped, iterations)
	assert.Zero(t, escaped, "descendant escaped the job via the assignment race")
}

// With breakaway disabled on the per-command job, a descendant that
// tries CREATE_BREAKAWAY_FROM_JOB fails to start at all, instead of
// escaping and being bounded only by WaitDelay.
func TestContainmentBreakawayDisabledFailsToStart(t *testing.T) {
	cmd, output, started, _ := startContainmentHelperWithOptions(
		t, "breakaway", 10*time.Second, true)

	err := waitWithTimeout(t, cmd, 5*time.Second)
	require.Error(t, err, "helper should exit non-zero when breakaway is denied")
	assert.Less(t, time.Since(started), 5*time.Second)
	assert.Equal(t, int32(1), cmd.jobCloseCount.Load())
	assert.Contains(t, output.String(), "start ping:")
	assert.NotContains(t, output.String(), "DESCENDANT_PID=")
	t.Logf("breakaway disabled output: %q", output.String())
}

// Background descendant semantics: a descendant that holds no pipe is
// still killed when the main process exits, because containment is by
// job membership, not by pipe. A background service started by a
// script and intended to outlive the command would not survive.
func TestContainmentBackgroundDescendantKilledOnMainExit(t *testing.T) {
	cmd, output, started := startContainmentHelper(t, "background-and-exit", 10*time.Second)

	err := waitWithTimeout(t, cmd, 5*time.Second)
	require.NoError(t, err)
	assert.Less(t, time.Since(started), 5*time.Second)
	assert.Equal(t, int32(1), cmd.jobCloseCount.Load())

	pid := descendantPID(t, output.String())
	require.Eventually(t, func() bool {
		return processExited(pid)
	}, 3*time.Second, 10*time.Millisecond,
		"background descendant was not killed on main exit")
}

// The escape hatch for a background descendant is breakaway: with
// breakaway allowed and no pipe held, it survives main exit and Wait
// returns promptly. Nothing bounds its lifetime after that.
func TestContainmentBreakawayBackgroundDescendantSurvives(t *testing.T) {
	cmd, output, started := startContainmentHelper(
		t, "breakaway-background-and-exit", 10*time.Second)

	err := waitWithTimeout(t, cmd, 5*time.Second)
	require.NoError(t, err)
	assert.Less(t, time.Since(started), 5*time.Second)
	assert.Equal(t, int32(1), cmd.jobCloseCount.Load())

	pid := descendantPID(t, output.String())
	assert.False(t, processExited(pid),
		"breakaway background descendant should survive main exit")

	killDescendant(pid)
	require.Eventually(t, func() bool {
		return processExited(pid)
	}, 3*time.Second, 10*time.Millisecond, "breakaway descendant was not cleaned up")
}

// Nested jobs: the runner-wide job is the outer job and the
// per-command job is nested inside it. This probes which job's
// breakaway policy governs a CREATE_BREAKAWAY_FROM_JOB descendant,
// and whether closing the outer job still kills it. Outcomes are
// logged rather than asserted: this is the exploration that decides
// whether runner-wide and per-job policies can differ safely.
func TestContainmentNestedBreakawayPolicies(t *testing.T) {
	combos := []struct {
		outerAllow bool
		innerAllow bool
	}{
		{outerAllow: true, innerAllow: true},
		{outerAllow: true, innerAllow: false},
		{outerAllow: false, innerAllow: true},
		{outerAllow: false, innerAllow: false},
	}

	for _, combo := range combos {
		name := fmt.Sprintf("outerAllow=%v/innerAllow=%v", combo.outerAllow, combo.innerAllow)
		t.Run(name, func(t *testing.T) {
			mode := "nested-breakaway-deny"
			if combo.innerAllow {
				mode = "nested-breakaway-allow"
			}

			internal := exec.Command(os.Args[0], "-test.run=^TestContainmentWatcherHelper$")
			internal.Env = append(os.Environ(), containmentHelperEnv+"="+mode)
			var output bytes.Buffer
			internal.Stdout = &output
			internal.WaitDelay = 500 * time.Millisecond
			require.NoError(t, internal.Start())

			outer, err := createJobObject(combo.outerAllow)
			require.NoError(t, err)
			require.NoError(t, AssignPidToJobObject(internal.Process.Pid, outer))

			waitErr := internal.Wait()

			pid, spawned := parseDescendantPID(output.String())
			aliveBeforeOuterClose := spawned && !processExited(pid)

			require.NoError(t, windows.CloseHandle(outer))

			aliveAfterOuterClose := false
			if spawned {
				deadline := time.Now().Add(2 * time.Second)
				for time.Now().Before(deadline) && !processExited(pid) {
					time.Sleep(10 * time.Millisecond)
				}
				aliveAfterOuterClose = !processExited(pid)
				if aliveAfterOuterClose {
					killDescendant(pid)
				}
			}

			t.Logf("nested %s: spawned=%v aliveBeforeOuterClose=%v aliveAfterOuterClose=%v waitErr=%v output=%q",
				name, spawned, aliveBeforeOuterClose, aliveAfterOuterClose, waitErr, output.String())
		})
	}
}
