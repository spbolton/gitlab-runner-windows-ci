# gitlab-runner Windows test runs

Runs selected [gitlab-runner](https://gitlab.com/gitlab-org/gitlab-runner) Go tests on GitHub's Windows runners, to check
Windows changes before they go to a merge request. Fork pipelines on GitLab don't run the Windows jobs.

This branch holds only the workflow. The other branches are gitlab-runner branches pushed here for testing; GitLab is
the source of truth for all of them. It doesn't replace the project's own Windows CI, which runs on different VMs with
Docker Windows containers.

Start a run from the Actions tab, or:

```
gh workflow run windows-test.yml -R spbolton/gitlab-runner-windows-ci \
  -f ref=<branch> -f packages=./helpers/process/... -f tags=integration -f run='TestKiller'
```

Unit tests (`//go:build !integration`) and integration tests (`-f tags=integration`) need separate runs.
