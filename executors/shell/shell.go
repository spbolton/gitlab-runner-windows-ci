package shell

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"gitlab.com/gitlab-org/gitlab-runner/common"
	"gitlab.com/gitlab-org/gitlab-runner/common/buildlogger"
	"gitlab.com/gitlab-org/gitlab-runner/executors"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/featureflags"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/process"
)

var newProcessKillWaiter = process.NewOSKillWait
var newCommander = process.NewOSCmd

type executor struct {
	executors.AbstractExecutor

	// stepRunner is the provider-owned in-process step-runner shared across
	// every shell build; Connect dials it (see steps.go).
	stepRunner *stepRunnerServer
}

func (s *executor) Prepare(options common.ExecutorPrepareOptions) error {
	if options.User != "" {
		s.Shell().User = options.User
	}

	// expand environment variables to have current directory
	wd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("getwd: %w", err)
	}

	mapping := func(key string) string {
		switch key {
		case "PWD":
			return wd
		default:
			return ""
		}
	}

	s.DefaultBuildsDir = os.Expand(s.DefaultBuildsDir, mapping)
	s.DefaultCacheDir = os.Expand(s.DefaultCacheDir, mapping)

	// Make paths absolute if they are relative
	if !filepath.IsAbs(s.DefaultBuildsDir) {
		s.DefaultBuildsDir = filepath.Join(wd, s.DefaultBuildsDir)
	}
	if !filepath.IsAbs(s.DefaultCacheDir) {
		s.DefaultCacheDir = filepath.Join(wd, s.DefaultCacheDir)
	}

	// Pass control to executor
	err = s.AbstractExecutor.Prepare(options)
	if err != nil {
		return err
	}

	s.BuildLogger.Println("Using Shell (" + s.Shell().Shell + ") executor...")
	return nil
}

// shellWaitDelay bounds how long Run waits for output after the script
// exits, when a background process has inherited the output pipes and holds
// them open. Without a bound the job hangs until it times out. When it
// expires, the script's process group (Unix) or job object (Windows, when
// enabled) is ended, as the timeout would have done. Same value as
// functions/script_legacy gracefulExitDelay.
const shellWaitDelay = 5 * time.Second

// backgroundProcessesDocsURL explains, for each platform and shell, how to
// start a background process that does not hold the job output.
const backgroundProcessesDocsURL = "https://docs.gitlab.com/runner/executors/shell/#background-processes-that-outlive-the-script"

func (s *executor) Run(cmd common.ExecutorCommand) error {
	s.BuildLogger.Debugln("Using new shell command execution")

	stdout := s.BuildLogger.Stream(buildlogger.StreamWorkLevel, buildlogger.Stdout)
	defer stdout.Close()

	stderr := s.BuildLogger.Stream(buildlogger.StreamWorkLevel, buildlogger.Stderr)
	defer stderr.Close()

	cmdOpts := process.CommandOptions{
		Env:                 os.Environ(),
		Stdout:              stdout,
		Stderr:              stderr,
		Logger:              common.NewProcessLoggerAdapter(s.BuildLogger),
		UseWindowsJobObject: s.Build.IsFeatureFlagOn(featureflags.UseWindowsJobObject),
	}
	if !s.Build.IsFeatureFlagOn(featureflags.UseLegacyShellOutputWait) {
		cmdOpts.WaitDelay = shellWaitDelay
	}

	args := s.BuildShell.Arguments
	stdin, args, cleanup, err := s.shellScriptArgs(cmd, args)
	if err != nil {
		return err
	}
	defer cleanup()

	cmdOpts.Stdin = stdin

	// Create execution command
	c := newCommander(s.BuildShell.Command, args, cmdOpts)

	// Start a process
	err = c.Start()
	if err != nil {
		return fmt.Errorf("failed to start process: %w", err)
	}

	// Wait for process to finish
	waitCh := make(chan error, 1)
	go func() {
		waitErr := c.Wait()
		if errors.Is(waitErr, exec.ErrWaitDelay) {
			s.BuildLogger.Warningln(fmt.Sprintf(
				"A background process kept the job output open %s after the script exited; stopped waiting for it. "+
					"Wait for background processes before the script ends, or start them so that they do not "+
					"inherit the job output. See %s",
				shellWaitDelay, backgroundProcessesDocsURL))
			if errors.Is(waitErr, process.ErrOutputStillHeld) {
				s.BuildLogger.Warningln(
					"A process started by the job could not be ended and is still running after the job. " +
						"It may keep files in the build directory open and affect the next job that uses it.")
			}
			waitErr = normalizeWaitDelayError(waitErr, c.ProcessState())
		}
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			// ExitCode is normalized for API and allow_failure matching.
			// Inner is left as-is so the original message (e.g. "signal: killed") is preserved in the job log.
			waitErr = &common.BuildError{
				Inner:         waitErr,
				ExitCode:      common.NormalizeExitCode(exitErr.ExitCode()),
				FailureReason: common.ScriptFailure,
			}
		}
		waitCh <- waitErr
	}()

	// Support process abort
	select {
	case err = <-waitCh:
		return err
	case <-cmd.Context.Done():
		logger := common.NewProcessLoggerAdapter(s.BuildLogger)
		return newProcessKillWaiter(logger, s.Config.GetGracefulKillTimeout(), s.Config.GetForceKillTimeout()).
			KillAndWait(c, waitCh)
	}
}

func (s *executor) shellScriptArgs(cmd common.ExecutorCommand, args []string) (io.Reader, []string, func(), error) {
	if !s.BuildShell.PassFile {
		return strings.NewReader(cmd.Script), args, func() {}, nil
	}

	scriptDir, err := os.MkdirTemp("", "build_script")
	if err != nil {
		return nil, nil, func() {}, fmt.Errorf("creating tmp build script dir: %w", err)
	}

	cleanup := func() {
		err := os.RemoveAll(scriptDir)
		if err != nil {
			s.BuildLogger.Warningln("Failed to remove build script directory", scriptDir, err)
		}
	}

	scriptFile := filepath.Join(scriptDir, "script."+s.BuildShell.Extension)
	err = os.WriteFile(scriptFile, []byte(cmd.Script), 0o700)
	if err != nil {
		return nil, nil, cleanup, fmt.Errorf("writing script file: %w", err)
	}

	return nil, append(args, scriptFile), cleanup, nil
}

func NewProvider(runnerCommandPath string) common.ExecutorProvider {
	options := executors.ExecutorOptions{
		DefaultCustomBuildsDirEnabled: false,
		DefaultSafeDirectoryCheckout:  false,
		DefaultBuildsDir:              "builds",
		DefaultCacheDir:               "cache",
		SharedBuildsDir:               true,
		Shell: common.ShellScriptInfo{
			Shell:         common.GetDefaultShell(),
			Type:          common.LoginShell,
			RunnerCommand: runnerCommandPath,
		},
		ShowHostname: false,
	}

	// Shared by every shell build for the life of the runner; the server
	// itself starts lazily on first use.
	stepRunner := newStepRunnerServer()

	creator := func() common.Executor {
		return &executor{
			AbstractExecutor: executors.AbstractExecutor{
				ExecutorOptions: options,
			},
			stepRunner: stepRunner,
		}
	}

	featuresUpdater := func(features *common.FeaturesInfo) {
		features.Variables = true
		features.Shared = true

		if runtime.GOOS != "windows" {
			features.Session = true
			features.Terminal = true
		}

		// Shell runs native steps only via the concrete whole-job path;
		// run: without FF_CONCRETE is rejected in Build.executeScript.
		features.NativeStepsIntegration = true
		features.NativeStepsViaConcreteOnly = true
	}

	return &provider{
		DefaultExecutorProvider: executors.DefaultExecutorProvider{
			Creator:          creator,
			FeaturesUpdater:  featuresUpdater,
			DefaultShellName: options.Shell.Shell,
		},
		stepRunner: stepRunner,
	}
}

// normalizeWaitDelayError handles a Wait that stopped waiting for output
// pipes still held by a background process after the script exited. The
// script's own exit status decides the result, as in functions/script_legacy
// normalizeExitError: exit 0 is success. For a non-zero or signal exit the
// *exec.ExitError alone is returned, for the handling that follows, so the
// job fails with the same message as it would without the delay; the warning
// logged by Run already explains the delay.
func normalizeWaitDelayError(err error, ps *os.ProcessState) error {
	if ps != nil && ps.ExitCode() == 0 {
		return nil
	}

	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr
	}

	exitCode := 1
	if ps != nil {
		exitCode = common.NormalizeExitCode(ps.ExitCode())
	}
	return &common.BuildError{
		Inner:         err,
		ExitCode:      exitCode,
		FailureReason: common.ScriptFailure,
	}
}
