# gitlab-runner Windows test runs

A personal test harness by Stephen Bolton for community contributions to
[gitlab-runner](https://gitlab.com/gitlab-org/gitlab-runner). It is not part of the gitlab-runner project and is not
maintained or endorsed by GitLab. It is kept as a record of that work and is not actively maintained.

It contains only the scripts and workflows in this repository; gitlab-runner's own source is cloned at run time and is
not included here. MIT licence (see `LICENSE`).

## Investigations

- **gitlab-runner#40234** (Windows shell executor hangs after the script exits):
  `repro/40234-holder.ps1` and `.github/workflows/holder-40234.yml` reproduce the hang with the reporter's setup (runner
  started by a scheduled task, bash shell, `FF_USE_WINDOWS_JOB_OBJECT`), compare unpatched `main` with
  [!8187](https://gitlab.com/gitlab-org/gitlab-runner/-/merge_requests/8187), find which process holds the job's output
  pipe, and record which processes are in a job object. Modes: `full` (installer cases), `jobprobe` (job membership), `generic` (installer-free cases, five runs each, including a build without `JOB_OBJECT_LIMIT_BREAKAWAY_OK`) and `ping` (built-in commands only). Follow-up issue: [gitlab-runner#40895](https://gitlab.com/gitlab-org/gitlab-runner/-/work_items/40895). Run logs expire after
  GitHub's retention period; the results are recorded in the GitLab issues.

## Running tests

Runs selected [gitlab-runner](https://gitlab.com/gitlab-org/gitlab-runner) Go tests, or PowerShell checks, on Windows, to
check Windows changes before they go to a merge request. Fork pipelines on GitLab don't run the Windows jobs. It doesn't
replace the project's own Windows CI.

## GitLab (primary)

https://gitlab.com/spbolton/gitlab-runner-windows-ci runs on the GitLab.com hosted Windows runner (`saas-windows-medium-amd64`,
Windows Server 2022, 2 vCPU). It boots the same image as gitlab-runner's own Windows 21H2 CI VMs
(`shared-runners/images/gcp/windows-containers`, host `PACKER-6AE34F09`). The project's CI/CD configuration path points at
`windows-ci.yml` on this branch (`ci`), so pushed gitlab-runner branches don't run their own `.gitlab-ci.yml`, and pipelines
run only when started through the API or the web UI.

```
./run-gitlab.sh <branch> [packages] [tags] [run-pattern] [count]
MODE=script SCRIPTS="check/a.ps1 check/b.ps1" ./run-gitlab.sh <branch>
```

Cost: the personal namespace's Free quota, 400 compute minutes a month, Windows cost factor 1. Each job takes about
6 minutes, about 5 of them VM provisioning.

## GitHub (fallback)

https://github.com/spbolton/gitlab-runner-windows-ci (`run.sh`, `.github/workflows/`) runs on GitHub's windows-2022 and
windows-2025 images: free for a public repository, 4 vCPU, but a different image from gitlab-runner's CI (for example, its
Update Orchestrator tasks start out disabled). Use it for heavy repeat runs, such as integration tests 20 times.

Unit tests (`//go:build !integration`) and integration tests (`tags=integration`) need separate runs.
