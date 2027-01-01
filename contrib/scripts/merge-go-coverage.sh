#!/usr/bin/env bash
# Merge profiles from disjoint package groups without a Go toolchain.
set -euo pipefail
export LC_ALL=C

root=${1:?expected a directory of downloaded coverage artifacts}
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

sort -u "$root/coverage-rest/all-packages.txt" >"$tmp/expected"
echo 'mode: set' >"$tmp/coverage.out"
for group in app evm x-n-to-z rest live; do
  dir="$root/coverage-$group"
  if [[ ! -s "$dir/packages.txt" || ! -s "$dir/coverage.out" ]]; then
    echo "$dir: missing or empty package list or coverage profile" >&2
    exit 1
  fi
  cat "$dir/packages.txt" >>"$tmp/actual"
  # A package with no statements can be absent from the profile.
  awk '
    NR == FNR { packages[$0] = 1; next }
    FNR == 1 {
      if ($0 != "mode: set") { print FILENAME ": expected mode: set" > "/dev/stderr"; exit 1 }
      next
    }
    {
      pkg = $1
      sub(/\/[^/]+$/, "", pkg)
      if (NF != 3 || $1 !~ /[.]go:[0-9]+[.][0-9]+,[0-9]+[.][0-9]+$/ || !(pkg in packages) || $2 !~ /^[0-9]+$/ || $3 !~ /^[01]$/) {
        print FILENAME ":" FNR ": invalid or misplaced coverage record: " $0 > "/dev/stderr"
        exit 1
      }
      print
    }
    END { if (FNR == 1 && $0 == "mode: set") { print FILENAME ": empty profile" > "/dev/stderr"; exit 1 } }
  ' "$dir/packages.txt" "$dir/coverage.out" >>"$tmp/coverage.out"
done

# Preserve duplicates on the actual side so overlapping groups fail the diff.
sort "$tmp/actual" | diff -u "$tmp/expected" -
mv "$tmp/coverage.out" coverage.out
echo "Merged coverage for $(wc -l <"$tmp/expected") selected Go packages across five groups."
