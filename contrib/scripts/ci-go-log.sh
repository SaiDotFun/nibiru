#!/usr/bin/env bash
# Keep detailed output searchable in Actions and show the result outside the fold.
set -euo pipefail
title=$1
shift
if [[ ${GITHUB_ACTIONS:-} != true ]]; then
  exec "$@"
fi

log=$(mktemp)
trap 'rm -f "$log"' EXIT
echo "::group::$title"
status=0
"$@" 2>&1 | tee "$log" || status=$?
echo "::endgroup::"
if (( status )); then
  grep -E '(^FAIL|--- FAIL:|^panic:|^fatal error:|\.go:[0-9]+:)' "$log" || tail -n 20 "$log"
  exit "$status"
fi
grep '^total:' "$log" || true
