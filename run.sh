#!/usr/bin/env bash
# Push a gitlab-runner branch to the GitHub test repo, run its Go tests on Windows and wait for the result.
# Usage: run.sh <branch> [packages] [tags] [run-pattern] [count]
set -euo pipefail
repo=spbolton/gitlab-runner-windows-ci
clone=${GITLAB_RUNNER_CLONE:-$HOME/git/gitlab-runner}
branch=${1:?branch}; packages=${2:-./helpers/process/...}; tags=${3:-}; pattern=${4:-}; count=${5:-1}

git -C "$clone" remote get-url github >/dev/null 2>&1 || git -C "$clone" remote add github "git@github.com:$repo.git"
git -C "$clone" push -f -q github "refs/heads/$branch:refs/heads/$branch"
before=$(gh run list -R "$repo" -w windows-test.yml -L 1 --json databaseId -q '.[0].databaseId // 0')
gh workflow run windows-test.yml -R "$repo" -f ref="$branch" -f packages="$packages" -f tags="$tags" -f run="$pattern" -f count="$count"
for _ in $(seq 30); do
  id=$(gh run list -R "$repo" -w windows-test.yml -L 1 --json databaseId -q '.[0].databaseId // 0')
  [ "$id" != "$before" ] && break
  sleep 2
done
echo "https://github.com/$repo/actions/runs/$id"
gh run watch -R "$repo" "$id" --exit-status >/dev/null && echo PASSED || { gh run view -R "$repo" "$id" --log-failed | grep -E -- '--- FAIL|^FAIL|panic:|fatal error' | head -40; echo FAILED; exit 1; }
