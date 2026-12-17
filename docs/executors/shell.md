---
stage: Verify
group: Runner Core
info: To determine the technical writer assigned to the Stage/Group associated with this page, see <https://handbook.gitlab.com/handbook/marketing/product-and-technical-marketing/technical-writing/#assignments>
title: The Shell executor
---

{{< details >}}

- Tier: Free, Premium, Ultimate
- Offering: GitLab.com, GitLab Self-Managed, GitLab Dedicated

{{< /details >}}

> [!note]
> This executor is in maintenance mode. It receives critical security updates but no new features are planned.
> For new projects, consider using one of the [actively developed executors](_index.md#selecting-the-executor).

The Shell executor is the simplest executor configuration for GitLab Runner. It executes
builds locally on the machine where GitLab Runner is installed, so all dependencies must
be installed on the same machine. It supports all systems on which the Runner can be
installed. That means that it's possible to use scripts generated for Bash, PowerShell
Core, and Windows PowerShell.

While ideal for builds with minimal dependencies, the Shell executor provides limited
isolation between jobs.

> [!note]
> Ensure you meet [common prerequisites](_index.md#git-requirements-for-non-docker-executors)
> on the machine where GitLab Runner uses the shell executor.

## Run scripts as a privileged user

The scripts can be run as unprivileged user if the `--user` is added to the
[`gitlab-runner run` command](../commands/_index.md#gitlab-runner-run). This feature is only supported by Bash.

The source project is checked out to:
`<working-directory>/builds/<short-token>/<concurrent-id>/<namespace>/<project-name>`.

The caches for project are stored in
`<working-directory>/cache/<namespace>/<project-name>`.

Where:

- `<working-directory>` is the value of `--working-directory` as passed to the
  `gitlab-runner run` command or the current directory where the Runner is
  running
- `<short-token>` is a shortened version of the Runner's token (first 8 letters)
- `<concurrent-id>` is the index of the runner from the list of all runners that run a build for the same project concurrently (accessible through the
  `CI_CONCURRENT_PROJECT_ID` [pre-defined variable](https://docs.gitlab.com/ci/variables/predefined_variables/)).
- `<namespace>` is the namespace where the project is stored on GitLab
- `<project-name>` is the name of the project as it is stored on GitLab

To overwrite the `<working-directory>/builds` and `<working-directory/cache`
specify the `builds_dir` and `cache_dir` options under the `[[runners]]` section
in [`config.toml`](../configuration/advanced-configuration.md).

## Run scripts as an unprivileged user

If GitLab Runner is installed on Linux from the
[official `.deb` or `.rpm` packages](https://packages.gitlab.com/runner/gitlab-runner),
the installer tries to use the `gitlab_ci_multi_runner`
user if found. If the installer is unable to find the `gitlab_ci_multi_runner` user, it creates a `gitlab-runner` user and uses it instead.

All shell builds are then executed as either the `gitlab-runner` or
`gitlab_ci_multi_runner` user.

In some testing scenarios, your builds may need to access some privileged
resources, like Docker Engine or VirtualBox. In that case you need to add the
`gitlab-runner` user to the respective group:

```shell
usermod -aG docker gitlab-runner
usermod -aG vboxusers gitlab-runner
```

## Selecting your shell

GitLab Runner [supports certain shells](../shells/_index.md). To select a shell, specify it in your `config.toml` file. For example:

```toml
...
[[runners]]
  name = "shell executor runner"
  executor = "shell"
  shell = "powershell"
...
```

## Security

Generally it's unsafe to run jobs with shell executors. The jobs are run with
the user's permissions (`gitlab-runner`) and can "steal" code from other
projects that are run on this server. Depending on your configuration, the job
could execute arbitrary commands on the server as a highly privileged user.
Use it only for running builds from users you trust on a server you trust and own.

## Terminating and killing processes

The shell executor starts the script for each job in a new process. On
UNIX systems, it sets the main process as a process group.

GitLab Runner terminates processes when:

- A job [times out](https://docs.gitlab.com/ci/pipelines/settings/#set-a-limit-for-how-long-jobs-can-run).
- A job is canceled.

On UNIX system `gitlab-runner` sends `SIGTERM` to the process and its
child processes, and after 10 minutes sends `SIGKILL`. This allows for
graceful termination for the process. Windows doesn't have a `SIGTERM`
equivalent, so the kill signal is sent twice. The second is sent after
10 minutes.

### Background processes that outlive the script

A background process started by the job script inherits the job's output.
If it is still running when the script exits, it keeps the output open.

GitLab Runner waits up to 5 seconds after the script exits for this output
to close. It then stops waiting, logs a warning in the job log, and ends
the processes it can reach. What it can reach depends on the platform:

| Platform | Ended after 5 seconds | Still running after the job |
|----------|-----------------------|-----------------------------|
| Linux, macOS, and other UNIX systems | Every process in the script's process group, including background processes with redirected output. | Processes that left the group, for example with `setsid`. |
| Windows, [`FF_USE_WINDOWS_JOB_OBJECT`](../configuration/feature-flags.md) enabled | Processes in the job object. | Processes outside the job object, such as native programs started from Git Bash. |
| Windows, `FF_USE_WINDOWS_JOB_OBJECT` disabled | None. | Every process that the script started. |

If a process that keeps the output open is still running after this, GitLab
Runner logs a second warning. On Windows, such a process can keep files in
the build directory open, and the next job that uses the directory can fail
to clean or check it out.

Output that a process writes after GitLab Runner stops waiting is not in
the job log. The job result comes from the script's exit status.

To keep a background process from being ended or cut off:

- Wait for it before the script ends.
- Start it so that it does not inherit the job's output:
  - In Bash, including Git Bash on Windows, redirect its output, for example
    `command > command.log 2>&1 &`. On UNIX systems, the process is still
    ended if another process keeps the output open.
  - In PowerShell, use `Start-Process` without `-NoNewWindow`, which passes
    no output handles to the new process.
  - On Windows, redirecting the output of a program started with the `cmd`
    `start` command, for example `start /b command > NUL 2>&1`, does not
    help: the program still inherits the job's output.

On Windows with [`FF_USE_WINDOWS_JOB_OBJECT`](../configuration/feature-flags.md)
enabled, these steps stop GitLab Runner from cutting the process off, but
they do not keep it running. When a step's script exits, GitLab Runner
closes the job object, which ends every process still in it, whatever its
output. Only processes outside the job object keep running.

To wait for every process that keeps the output open, as earlier versions
did, enable the [`FF_USE_LEGACY_SHELL_OUTPUT_WAIT`](../configuration/feature-flags.md)
feature flag. A process that never closes the output then makes the job
run until it times out.

When a job is canceled or times out, this 5-second limit does not apply.
Processes get the full graceful termination period described in this section.
