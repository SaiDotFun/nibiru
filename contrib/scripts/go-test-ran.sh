#!/usr/bin/env bash
# Run a verbose Go test command and fail when the named test did not pass.
#
# go test exits with 0 when -run matches no test, so a test that was renamed or
# moved leaves the caller green. Pass the test name and a command that prints
# the test report (go test -v, without a cached result): only the test's own
# pass line counts, so a skipped test fails too. The command's exit status is
# returned as is.
set -euo pipefail

name=${1:?expected a test name}
shift
: "${1:?expected a command}"

log=$(mktemp)
trap 'rm -f "$log"' EXIT

status=0
"$@" 2>&1 | tee "$log" || status=$?
if (( status )); then
  exit "$status"
fi

if ! grep -Fq -- "--- PASS: $name (" "$log"; then
  echo "ERROR: $name did not pass" >&2
  exit 1
fi
