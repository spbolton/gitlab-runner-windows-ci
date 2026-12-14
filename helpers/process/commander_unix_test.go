//go:build !integration && (aix || android || darwin || dragonfly || freebsd || hurd || illumos || linux || netbsd || openbsd || solaris)

package process

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_cmd_Start(t *testing.T) {
	c := osCmd{
		internal: &exec.Cmd{
			SysProcAttr: &syscall.SysProcAttr{
				Setpgid: false,
			},
		},
	}
	require.False(t, c.internal.SysProcAttr.Setpgid)
	_ = c.Start()
	assert.True(t, c.internal.SysProcAttr.Setpgid)
}

// TestNewOSCmdWaitDelayKillsProcessGroup verifies that when Wait gives up on
// output pipes held open by a descendant, the descendant is killed rather
// than left running after the job, whatever the exit status. The descendant
// ignores SIGTERM, so only SIGKILL stops it before it writes the marker.
func TestNewOSCmdWaitDelayKillsProcessGroup(t *testing.T) {
	tests := map[string]struct {
		mode         string
		cancel       bool
		assertWaitFn func(t *testing.T, err error)
	}{
		"exit 0": {
			mode: "parent",
			assertWaitFn: func(t *testing.T, err error) {
				assert.ErrorIs(t, err, exec.ErrWaitDelay)
				assert.NotErrorIs(t, err, ErrOutputStillHeld, "the group kill must release the output")
			},
		},
		"exit 3": {
			mode: "parent-fail",
			assertWaitFn: func(t *testing.T, err error) {
				var exitErr *exec.ExitError
				require.ErrorAs(t, err, &exitErr)
				assert.Equal(t, 3, exitErr.ExitCode())
				assert.ErrorIs(t, err, exec.ErrWaitDelay, "expiry should be reported whatever the exit status")
			},
		},
		"SIGTERM to the process group": {
			mode:   "parent-wait",
			cancel: true,
			assertWaitFn: func(t *testing.T, err error) {
				var exitErr *exec.ExitError
				require.ErrorAs(t, err, &exitErr)
				assert.Equal(t, -1, exitErr.ExitCode(), "parent should be terminated by signal")
				assert.ErrorIs(t, err, exec.ErrWaitDelay, "expiry should be reported whatever the exit status")
			},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			ready := filepath.Join(dir, "ready")
			marker := filepath.Join(dir, "still-running")

			var stdout bytes.Buffer
			cmd := NewOSCmd(os.Args[0], []string{"-test.run=^TestHelperProcessWaitDelayUnix$", "--", tt.mode}, CommandOptions{
				Env: append(os.Environ(),
					"GO_WANT_HELPER_PROCESS=1",
					"GO_HELPER_READY="+ready,
					"GO_HELPER_MARKER="+marker,
				),
				Stdout:    &stdout,
				Stderr:    &stdout,
				WaitDelay: 200 * time.Millisecond,
			})
			require.NoError(t, cmd.Start())

			if tt.cancel {
				require.Eventually(t, func() bool {
					_, err := os.Stat(ready)
					return err == nil
				}, 5*time.Second, 10*time.Millisecond)
				require.NoError(t, syscall.Kill(-cmd.Process().Pid, syscall.SIGTERM))
			}

			start := time.Now()
			err := cmd.Wait()
			assert.Less(t, time.Since(start), 5*time.Second, "Wait should be bounded by WaitDelay")
			tt.assertWaitFn(t, err)
			assert.NotErrorIs(t, err, ErrOutputStillHeld, "the group kill must release the output")

			// The descendant writes the marker 1.5s after it is ready unless
			// it has been killed. Wait past that point before checking.
			time.Sleep(2500 * time.Millisecond)
			assert.NoFileExists(t, marker, "descendant outlived Wait")
		})
	}
}

// TestNewOSCmdWaitDelayKeepsDetachedBackgroundProcess verifies that a
// background process that does not hold the output pipes is left alone and
// that the parent's output is copied in full. Jobs that start a service with
// its output redirected rely on this.
func TestNewOSCmdWaitDelayKeepsDetachedBackgroundProcess(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "still-running")

	var stdout bytes.Buffer
	cmd := NewOSCmd(os.Args[0], []string{"-test.run=^TestHelperProcessWaitDelayUnix$", "--", "parent-detached"}, CommandOptions{
		Env: append(os.Environ(),
			"GO_WANT_HELPER_PROCESS=1",
			"GO_HELPER_READY="+filepath.Join(dir, "ready"),
			"GO_HELPER_MARKER="+marker,
		),
		Stdout:    &stdout,
		Stderr:    &stdout,
		WaitDelay: 200 * time.Millisecond,
	})
	require.NoError(t, cmd.Start())
	require.NoError(t, cmd.Wait())
	assert.Contains(t, stdout.String(), "parent output")

	assert.Eventually(t, func() bool {
		_, err := os.Stat(marker)
		return err == nil
	}, 5*time.Second, 50*time.Millisecond, "detached background process was killed")
}

// TestNewOSCmdWaitDelayReportsDescendantOutsideGroup checks that a
// descendant that left the process group and holds the output is not
// killed, and that Wait reports it with ErrOutputStillHeld.
func TestNewOSCmdWaitDelayReportsDescendantOutsideGroup(t *testing.T) {
	pidFile := helperPIDFile(t)

	var stdout bytes.Buffer
	cmd := NewOSCmd(os.Args[0], []string{"-test.run=^TestHelperProcessWaitDelayUnix$", "--", "parent-setsid"}, CommandOptions{
		Env: append(os.Environ(),
			"GO_WANT_HELPER_PROCESS=1",
			"GO_HELPER_PID_FILE="+pidFile,
		),
		Stdout:    &stdout,
		Stderr:    &stdout,
		WaitDelay: 200 * time.Millisecond,
	})
	require.NoError(t, cmd.Start())

	start := time.Now()
	err := cmd.Wait()
	assert.Less(t, time.Since(start), 5*time.Second, "Wait should be bounded by WaitDelay")
	assert.ErrorIs(t, err, exec.ErrWaitDelay)
	assert.ErrorIs(t, err, ErrOutputStillHeld)

	p, err := findHelperDescendant(pidFile)
	require.NoError(t, err)
	assert.NoError(t, p.Signal(syscall.Signal(0)), "the descendant outside the group should still be running")
}

func TestHelperProcessWaitDelayUnix(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") != "1" {
		return
	}

	mode := os.Args[len(os.Args)-1]
	switch mode {
	case "parent-setsid":
		child := exec.Command(os.Args[0], "-test.run=^TestHelperProcessWaitDelayUnix$", "--", "descendant-setsid")
		child.Stdout = os.Stdout
		child.Stderr = os.Stderr
		child.Env = os.Environ()
		child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := child.Start(); err != nil {
			os.Exit(2)
		}
		// Exit once the descendant has recorded its PID.
		for range 100 {
			if _, err := os.Stat(os.Getenv("GO_HELPER_PID_FILE")); err == nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		os.Exit(0)
	case "descendant-setsid":
		writeHelperPID()
		time.Sleep(30 * time.Second)
		os.Exit(0)
	case "parent", "parent-fail", "parent-wait", "parent-detached":
		child := exec.Command(os.Args[0], "-test.run=^TestHelperProcessWaitDelayUnix$", "--", "descendant")
		if mode != "parent-detached" {
			child.Stdout = os.Stdout
			child.Stderr = os.Stderr
		}
		child.Env = os.Environ()
		if err := child.Start(); err != nil {
			os.Exit(2)
		}
		fmt.Println("parent output")
		switch mode {
		case "parent-fail":
			os.Exit(3)
		case "parent-wait":
			// Wait to be terminated by SIGTERM (default action).
			time.Sleep(10 * time.Second)
		}
		os.Exit(0)
	case "descendant":
		signal.Ignore(syscall.SIGTERM)
		_ = os.WriteFile(os.Getenv("GO_HELPER_READY"), nil, 0o600)
		time.Sleep(1500 * time.Millisecond)
		_ = os.WriteFile(os.Getenv("GO_HELPER_MARKER"), nil, 0o600)
		os.Exit(0)
	}
}
