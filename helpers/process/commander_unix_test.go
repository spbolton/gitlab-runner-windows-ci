//go:build !integration && (aix || android || darwin || dragonfly || freebsd || hurd || illumos || linux || netbsd || openbsd || solaris)

package process

import (
	"bytes"
	"os/exec"
	"strconv"
	"strings"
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


func runWaitDelayScript(t *testing.T, script string, terminate bool) int {
	t.Helper()

	var stdout bytes.Buffer
	cmd := NewOSCmd(CommandOptions{
		Command:   "sh",
		Args:      []string{"-c", script},
		Stdout:    &stdout,
		WaitDelay: 200 * time.Millisecond,
	})
	require.NoError(t, cmd.Start())

	if terminate {
		// Give the script time to spawn the descendant, then simulate
		// cancellation: SIGTERM to the whole process group, as
		// Terminate does. The descendant ignores SIGTERM.
		time.Sleep(200 * time.Millisecond)
		require.NoError(t, syscall.Kill(-cmd.Process().Pid, syscall.SIGTERM))
	}

	err := cmd.Wait()
	require.ErrorIs(t, err, exec.ErrWaitDelay)

	pid, err := strconv.Atoi(strings.TrimSpace(stdout.String()))
	require.NoError(t, err)

	return pid
}

func assertProcessDead(t *testing.T, pid int) {
	t.Helper()

	require.Eventually(t, func() bool {
		return syscall.Kill(pid, 0) == syscall.ESRCH
	}, 2*time.Second, 10*time.Millisecond, "descendant %d still running", pid)
}

func TestNewOSCmdWaitDelayKillsProcessGroup(t *testing.T) {
	pid := runWaitDelayScript(t, "sleep 30 & echo $!; exit 0", false)
	assertProcessDead(t, pid)
}

func TestNewOSCmdWaitDelayKillsProcessGroupOnTerminate(t *testing.T) {
	script := "sh -c 'trap \"\" TERM; exec sleep 30' & echo $!; sleep 30"
	pid := runWaitDelayScript(t, script, true)
	assertProcessDead(t, pid)
}
