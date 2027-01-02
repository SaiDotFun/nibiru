#!/usr/bin/env bash
# Checks go-test-ran.sh against the output go test prints.
set -euo pipefail
guard="$(dirname "$0")/go-test-ran.sh"

# A test name and a command are required.
status=0
"$guard" >/dev/null 2>&1 || status=$?
[[ $status == 1 ]]

status=0
"$guard" TestExample >/dev/null 2>&1 || status=$?
[[ $status == 1 ]]

# The test reports its pass line, so the step passes and echoes the output.
out=$("$guard" TestExample printf -- '=== RUN   TestExample\n--- PASS: TestExample (0.00s)\nPASS\nok  \tpkg\t0.001s\n')
[[ $out == *'--- PASS: TestExample (0.00s)'* ]]

# -run matched nothing: go test is green, the guard is not.
status=0
"$guard" TestExample printf -- 'testing: warning: no tests to run\nPASS\n' >/dev/null 2>&1 || status=$?
[[ $status == 1 ]]

# A passing subtest does not stand for the test itself.
status=0
"$guard" TestExample printf -- '--- PASS: TestExample/child (0.00s)\n' >/dev/null 2>&1 || status=$?
[[ $status == 1 ]]

# A skipped test did not run.
status=0
"$guard" TestExample printf -- '--- SKIP: TestExample (0.00s)\n' >/dev/null 2>&1 || status=$?
[[ $status == 1 ]]

# A pass line does not hide a failing command: its status is returned as is.
status=0
"$guard" TestExample bash -c 'printf -- "--- PASS: TestExample (0.00s)\n"; exit 9' >/dev/null 2>&1 || status=$?
[[ $status == 9 ]]

# A failing test keeps the status of the command.
status=0
"$guard" TestExample bash -c 'printf -- "--- FAIL: TestExample (0.00s)\n" >&2; exit 2' >/dev/null 2>&1 || status=$?
[[ $status == 2 ]]
