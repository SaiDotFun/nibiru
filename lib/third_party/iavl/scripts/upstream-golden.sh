#!/usr/bin/env bash
# Regenerate testdata/upstream.json and testdata/upstream.db by running
# upstream_test.go against github.com/cosmos/iavl v0.20.0 from the module
# cache, built with the Nibiru root module's dependency versions.
set -euo pipefail
here=$(cd "$(dirname "$0")/.." && pwd)
root=$(cd "$here/../../.." && pwd)
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
cd "$root"
# Work on copies so the root go.mod and go.sum never change.
cp go.mod "$work/check.mod"
cp go.sum "$work/check.sum"
src=$(go mod download -modfile="$work/check.mod" -json \
  github.com/cosmos/iavl@v0.20.0 | sed -n 's/.*"Dir": "\(.*\)".*/\1/p')
mkdir "$work/iavl"
(cd "$src" && tar --exclude='*_test.go' -cf - .) | tar -xf - -C "$work/iavl"
chmod -R u+w "$work/iavl"
cp "$here/upstream_test.go" "$work/iavl/"
go mod edit -modfile="$work/check.mod" \
  -replace="github.com/cosmos/iavl=$work/iavl"
rm -rf "$here/testdata/upstream.db"
mkdir -p "$here/testdata"
IAVL_GOLDEN_OUT="$here" go test -modfile="$work/check.mod" -mod=mod \
  -count=1 -run '^TestUpstreamGolden$' github.com/cosmos/iavl
