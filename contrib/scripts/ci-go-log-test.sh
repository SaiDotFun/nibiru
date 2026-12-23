#!/usr/bin/env bash
set -euo pipefail
log="$(dirname "$0")/ci-go-log.sh"
export GITHUB_ACTIONS=true
output=$("$log" Coverage printf 'file.go:2\tTest\t75%%\ntotal: 75%%\n')
[[ $output == $'::group::Coverage\nfile.go:2\tTest\t75%\ntotal: 75%\n::endgroup::\ntotal: 75%' ]]

status=0
output=$("$log" Tests bash -c 'echo "--- FAIL: TestExample" >&2; exit 7') || status=$?
[[ $status == 7 && $output == $'::group::Tests\n--- FAIL: TestExample\n::endgroup::\n--- FAIL: TestExample' ]]
[[ $(GITHUB_ACTIONS=false "$log" Tests echo hello) == hello ]]
