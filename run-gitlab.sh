#!/usr/bin/env bash
# Push a gitlab-runner branch to the GitLab test project, run its Go tests (or PowerShell scripts) on a
# GitLab.com hosted Windows runner, and wait for the result.
# Usage: run-gitlab.sh <branch> [packages] [tags] [run-pattern] [count]
#        MODE=script SCRIPTS="check/a.ps1 check/b.ps1" run-gitlab.sh <branch>
set -euo pipefail
project=spbolton/gitlab-runner-windows-ci
pid=${project//\//%2F}
clone=${GITLAB_RUNNER_CLONE:-$HOME/git/gitlab-runner}
branch=${1:?branch}; packages=${2:-./helpers/process/...}; tags=${3:-}; pattern=${4:-}; count=${5:-1}
mode=${MODE:-test}; scripts=${SCRIPTS:-}

git -C "$clone" remote get-url gitlab-ci >/dev/null 2>&1 || git -C "$clone" remote add gitlab-ci "git@gitlab.com:$project.git"
git -C "$clone" push -f -q -o ci.skip gitlab-ci "refs/heads/$branch:refs/heads/$branch"

body=$(python3 -c 'import json,sys; ref,*kv=sys.argv[1:]; print(json.dumps({"ref":ref,"variables":[{"key":k,"value":v} for k,v in zip(kv[::2],kv[1::2])]}))' \
  "$branch" MODE "$mode" PACKAGES "$packages" TAGS "$tags" RUN "$pattern" COUNT "$count" SCRIPTS "$scripts")
read -r id url < <(glab api -X POST "projects/$pid/pipeline" -H 'Content-Type: application/json' --input - <<<"$body" \
  | python3 -c 'import json,sys; p=json.load(sys.stdin); print(p["id"], p["web_url"])')
echo "$url"

while :; do
  status=$(glab api "projects/$pid/pipelines/$id" | python3 -c 'import json,sys; print(json.load(sys.stdin)["status"])')
  case $status in success|failed|canceled|skipped) break ;; esac
  sleep 30
done
job=$(glab api "projects/$pid/pipelines/$id/jobs" | python3 -c 'import json,sys; print(json.load(sys.stdin)[0]["id"])')
if [ "$status" = success ]; then echo PASSED; else
  glab api "projects/$pid/jobs/$job/trace" | grep -E -- '--- FAIL|^FAIL|panic:|fatal error|exit code' | head -40 || true
  echo "FAILED ($status)"; exit 1
fi
