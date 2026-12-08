#!/usr/bin/env bash
# Wait for the lab poller's commit status (lab/alpha, lab/beta, lab/release).
#
#   wait-lab-status.sh <context> <minutes>
#
# The poller on the lab box (telco-lab docs/ci-lab-runs.md) runs the tier's
# lab checks on exactly this commit and posts the status. Exits 0 on success,
# 1 on failure/error or when no final status arrived in time. Re-running the
# job ("Re-run failed jobs") waits again, e.g. after a slow lab run.
# Needs GH_TOKEN, GITHUB_REPOSITORY and GITHUB_SHA.
set -euo pipefail
context=$1
minutes=$2
deadline=$(( $(date +%s) + minutes * 60 ))
last=""
while :; do
  line=$(gh api "repos/$GITHUB_REPOSITORY/commits/$GITHUB_SHA/status" \
    --jq ".statuses[] | select(.context == \"$context\") | [.state, .target_url // \"\", .description // \"\"] | @tsv" || true)
  state=$(cut -f1 <<<"$line")
  if [[ "$line" != "$last" ]]; then
    echo "$(date -u +%H:%M:%S) $context: ${line:-no status yet}"
    last=$line
  fi
  case "$state" in
    success) exit 0 ;;
    failure|error)
      echo "::error::$context reported $state: $(cut -f2- <<<"$line")"
      exit 1 ;;
  esac
  if (( $(date +%s) >= deadline )); then
    echo "::error::no final $context status for $GITHUB_SHA after $minutes minutes (is the lab poller running?)"
    exit 1
  fi
  sleep 60
done
