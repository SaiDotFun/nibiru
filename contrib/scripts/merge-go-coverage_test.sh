#!/usr/bin/env bash
set -euo pipefail
merge="$(cd "$(dirname "$0")" && pwd)/merge-go-coverage.sh"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
cd "$tmp"

for group in live app rest evm x-n-to-z; do
  dir="artifacts/coverage-$group"
  mkdir -p "$dir"
  echo "example.org/$group" >"$dir/packages.txt"
  printf 'mode: set\nexample.org/%s/code.go:1.1,2.2 1 1\n' "$group" >"$dir/coverage.out"
done
echo "example.org/no-statements" >>artifacts/coverage-rest/packages.txt
cat artifacts/*/packages.txt >artifacts/coverage-rest/all-packages.txt
bash "$merge" artifacts
[[ $(grep -cx 'mode: set' coverage.out) == 1 ]]
grep -h '^example.org/' artifacts/*/coverage.out | sort >expected
tail -n +2 coverage.out | sort | diff -u expected -

reject() {
  rm -f coverage.out
  if bash "$merge" artifacts >log 2>&1 || [[ -e coverage.out ]]; then
    echo "Expected failure for $1" >&2
    exit 1
  fi
}
list=artifacts/coverage-rest/packages.txt
cp "$list" original
head -n1 original >"$list"
reject omitted
cp original "$list"
echo example.org/live >>"$list"
reject overlap
mv original "$list"
profile=artifacts/coverage-app/coverage.out
printf 'mode: count\nexample.org/app/code.go:1.1,2.2 1 1\n' >"$profile"
reject mode
printf 'mode: set\nexample.org/live/code.go:1.1,2.2 1 1\n' >"$profile"
reject misplaced
echo 'mode: set' >"$profile"
reject header-only
: >"$profile"
reject empty
rm "$profile"
reject missing
