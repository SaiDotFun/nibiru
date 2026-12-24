#!/usr/bin/env bash
# Check stale-source and corrupt-library cache handling without compiling Rust.
set -Eeuo pipefail
script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)"
fixture_dir="$(mktemp -d)"
trap 'rm -rf -- "$fixture_dir"' EXIT
mkdir -p "$fixture_dir/repo/contrib/scripts" "$fixture_dir/bin" "$fixture_dir/output"
cp "$script_dir/build-wasmvm-source.sh" "$script_dir/wasmvm-reuse-library.py" "$fixture_dir/repo/contrib/scripts/"
printf 'fixture source\n' >"$fixture_dir/repo/Cargo.toml"
mkdir -p "$fixture_dir/repo/lib/nibiru-std/src"
printf 'fixture library\n' >"$fixture_dir/repo/lib/nibiru-std/src/lib.rs"
# Without .git the script lists its inputs with `find`, so each one must exist.
mkdir -p "$fixture_dir/repo/"{contrib/docker,lib/wasmer,lib/cosmwasm-vm,lib/nibiru-std-derive,lib/wasmvm/builders,lib/wasmvm/libwasmvm/artifacts}
touch "$fixture_dir/repo/"{Cargo.lock,rust-toolchain.toml,Dockerfile,contrib/docker/Dockerfile.wasmvm-source,contrib/docker/Dockerfile.release-musl}
touch "$fixture_dir/repo/lib/wasmvm/libwasmvm/artifacts/.gitkeep"
git -C "$fixture_dir/repo" init -q
git -C "$fixture_dir/repo" add .
fixture_tree="$(git -C "$fixture_dir/repo" write-tree)"
fixture_commit="$(printf 'fixture\n' | git -C "$fixture_dir/repo" -c user.name=Fixture -c user.email=fixture@example.invalid commit-tree "$fixture_tree")"
git -C "$fixture_dir/repo" update-ref HEAD "$fixture_commit"
export BUILD_CALLS="$fixture_dir/calls"
cat >"$fixture_dir/bin/docker" <<'STUB'
#!/usr/bin/env bash
set -Eeuo pipefail
printf 'build\n' >> "$BUILD_CALLS"
features=""
for argument in "$@"; do
  if [[ "$argument" == WASMVM_CARGO_FEATURES=* ]]; then
    features="${argument#*=}"
  fi
  if [[ "$argument" == type=local,dest=* ]]; then
    destination="${argument#type=local,dest=}"
    printf 'fixture archive features=%s\n' "$features" > "$destination/libwasmvm_muslc.a"
    exit 0
  fi
done
exit 1
STUB
chmod +x "$fixture_dir/bin/docker"
export PATH="$fixture_dir/bin:$PATH"
unset NIBIRU_WASMVM_NATIVE NIBIRU_WASMVM_CRANELIFT
builder="$fixture_dir/repo/contrib/scripts/build-wasmvm-source.sh"
output="$fixture_dir/output"
# A previously downloaded archive cannot qualify as a source-built cache.
printf 'old downloaded archive\n' >"$output/libwasmvm_muslc.a"
"$builder" linux arm64 "$output"
[[ "$(wc -l <"$BUILD_CALLS")" == 1 ]]
"$builder" linux arm64 "$output"
[[ "$(wc -l <"$BUILD_CALLS")" == 1 ]]
# A new commit with the same inputs keeps the library.
next_commit="$(printf 'next\n' | git -C "$fixture_dir/repo" -c user.name=Fixture -c user.email=fixture@example.invalid commit-tree -p "$fixture_commit" "$fixture_tree")"
git -C "$fixture_dir/repo" update-ref HEAD "$next_commit"
"$builder" linux arm64 "$output"
[[ "$(wc -l <"$BUILD_CALLS")" == 1 ]]
grep -qx "commit=$fixture_commit" "$output/provenance.txt"
# Corruption forces a rebuild even with a matching source stamp.
printf 'damaged archive\n' >"$output/libwasmvm_muslc.a"
"$builder" linux arm64 "$output"
[[ "$(wc -l <"$BUILD_CALLS")" == 2 ]]
# A source edit invalidates the cache without requiring a new commit.
printf 'edited source\n' >>"$fixture_dir/repo/Cargo.toml"
"$builder" linux arm64 "$output"
[[ "$(wc -l <"$BUILD_CALLS")" == 3 ]]
# A valid Singlepass cache cannot satisfy a Cranelift build, even in the same output directory.
NIBIRU_WASMVM_CRANELIFT=true "$builder" linux arm64 "$output"
[[ "$(wc -l <"$BUILD_CALLS")" == 4 ]]
[[ "$(cat "$output/libwasmvm_muslc.a")" == 'fixture archive features=cranelift' ]]
NIBIRU_WASMVM_CRANELIFT=true "$builder" linux arm64 "$output"
[[ "$(wc -l <"$BUILD_CALLS")" == 4 ]]
"$builder" linux arm64 "$output"
[[ "$(wc -l <"$BUILD_CALLS")" == 5 ]]
[[ "$(cat "$output/libwasmvm_muslc.a")" == 'fixture archive features=' ]]
# A consolidated library edit must invalidate the native library cache.
printf 'edited library\n' >>"$fixture_dir/repo/lib/nibiru-std/src/lib.rs"
"$builder" linux arm64 "$output"
[[ "$(wc -l <"$BUILD_CALLS")" == 6 ]]
(cd "$output" && sha256sum -c checksums.txt)
# --download takes the library of a run on main and never compiles.
cat >"$fixture_dir/bin/gh" <<'STUB'
#!/usr/bin/env bash
set -Eeuo pipefail
if [[ "$1" == api ]]; then
  printf '{"artifacts":[{"expired":false,"workflow_run":{"id":7,"head_branch":"%s","head_repository_id":1,"repository_id":1}}]}' "$STUB_BRANCH"
else
  cp -r "$STUB_LIBRARY" "${!#}"
fi
STUB
chmod +x "$fixture_dir/bin/gh"
export GITHUB_REPOSITORY=fixture/fixture STUB_BRANCH=main STUB_LIBRARY="$fixture_dir/saved"
cp -r "$output" "$STUB_LIBRARY"
download="$fixture_dir/download"
"$builder" --download linux arm64 "$download"
"$builder" linux arm64 "$download"
cmp "$STUB_LIBRARY/libwasmvm_muslc.a" "$download/libwasmvm_muslc.a"
[[ "$(wc -l <"$BUILD_CALLS")" == 6 ]]
# A copy from another branch, a damaged one, and one with other inputs do not count.
rejects() {
  rm -rf -- "$download"
  "$builder" --download linux arm64 "$download"
  [[ ! -e "$download/source-id" && ! -e "$download/libwasmvm_muslc.a" ]]
}
STUB_BRANCH=feature rejects
printf 'other inputs\n' >"$STUB_LIBRARY/source-id"
rejects
cp "$output/source-id" "$STUB_LIBRARY/source-id"
rm "$STUB_LIBRARY/provenance.txt"
rejects
cp "$output/provenance.txt" "$STUB_LIBRARY/"
printf 'damaged\n' >>"$STUB_LIBRARY/libwasmvm_muslc.a"
rejects
[[ "$(wc -l <"$BUILD_CALLS")" == 6 ]]
# A tree without .git gives the library the same name.
cp -r "$fixture_dir/repo" "$fixture_dir/export"
rm -rf -- "$fixture_dir/export/.git"
cp -r "$output" "$fixture_dir/exported"
"$fixture_dir/export/contrib/scripts/build-wasmvm-source.sh" linux arm64 "$fixture_dir/exported"
[[ "$(wc -l <"$BUILD_CALLS")" == 6 ]]
# Without a copy, the next normal call compiles.
"$builder" linux arm64 "$download"
[[ "$(wc -l <"$BUILD_CALLS")" == 7 ]]
printf 'source library cache checks passed\n'
