#!/usr/bin/env bash
# Build a native static WasmVM library from this checkout, never a release download.
#
# With --download it never compiles. It fetches the library that a run on main
# built from the same inputs, if there is one, and leaves the directory without
# a source-id if there is none. A later normal call then uses the library or
# compiles it. This needs `gh` with a token, as in GitHub Actions.
set -Eeuo pipefail

repo_root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd -P)"
download=false
if [[ "${1:-}" == --download ]]; then
  download=true
  shift
fi
if [[ $# != 3 ]]; then
  echo "usage: $0 [--download] <linux|darwin> <amd64|arm64> <output-directory>" >&2
  exit 2
fi
os_name="$1"
arch_name="$2"
output_dir="$3"
case "$os_name/$arch_name" in
linux/amd64)
  rust_target=x86_64-unknown-linux-musl
  library=libwasmvm_muslc.a
  ;;
linux/arm64)
  rust_target=aarch64-unknown-linux-musl
  library=libwasmvm_muslc.a
  ;;
darwin/amd64)
  rust_target=x86_64-apple-darwin
  library=libwasmvmstatic_darwin.a
  ;;
darwin/arm64)
  rust_target=aarch64-apple-darwin
  library=libwasmvmstatic_darwin.a
  ;;
*)
  echo "unsupported WasmVM target: $os_name/$arch_name" >&2
  exit 2
  ;;
esac
compiler=singlepass
cargo_features=""
case "${NIBIRU_WASMVM_CRANELIFT:-false}" in
true)
  if [[ "$os_name" != linux ]]; then
    echo "Cranelift source builds require Linux amd64 or arm64" >&2
    exit 2
  fi
  compiler=cranelift
  cargo_features=cranelift
  ;;
false) ;;
*)
  echo "NIBIRU_WASMVM_CRANELIFT must be true or false" >&2
  exit 2
  ;;
esac
if [[ "$os_name" == darwin ]]; then
  export MACOSX_DEPLOYMENT_TARGET=14.5
fi
mkdir -p "$output_dir"
output_dir="$(cd "$output_dir" && pwd -P)"

if command -v sha256sum >/dev/null 2>&1; then
  sha256=(sha256sum)
else
  sha256=(shasum -a 256)
fi

source_inputs=(
  Cargo.toml Cargo.lock rust-toolchain.toml lib/wasmer lib/cosmwasm-vm lib/nibiru-std lib/nibiru-std-derive
  lib/wasmvm/libwasmvm lib/wasmvm/builders contrib/scripts/build-wasmvm-source.sh
  contrib/docker/Dockerfile.wasmvm-source
  # These also compile the library, so a change to them must not reuse a copy.
  contrib/docker/Dockerfile.release-musl Dockerfile
)
source_commit="$(git -C "$repo_root" rev-parse HEAD 2>/dev/null || printf unknown)"
# Both ways must list the same files, so an image build without .git can use a
# library that was named in a checkout.
source_files() {
  if [[ "$source_commit" != unknown ]]; then
    git ls-files -z --cached --others --exclude-standard -- "${source_inputs[@]}" \
      ':(exclude,glob)**/artifacts/**'
  else
    find "${source_inputs[@]}" -type d \( -name target -o -name artifacts \) -prune \
      -o \( -type f -o -type l \) -print0
  fi
}
source_hash="$(
  cd "$repo_root"
  source_files |
    LC_ALL=C sort -zu |
    while IFS= read -r -d '' source_file; do
      if [[ -f "$source_file" ]]; then
        "${sha256[@]}" "$source_file"
      fi
    done |
    "${sha256[@]}" | awk '{print $1}'
)"
# The commit is not part of the stamp: the same inputs give the same library.
# provenance.txt records the commit that compiled it.
stamp="$source_hash/$rust_target/rust-1.95.0/$compiler"
if [[ -f "$output_dir/source-id" && -f "$output_dir/checksums.txt" &&
  "$(cat "$output_dir/source-id")" == "$stamp" ]]; then
  if (cd "$output_dir" && "${sha256[@]}" -c checksums.txt); then
    exit 0
  fi
fi

artifact="static-wasmvm-$compiler-$os_name-$arch_name-$source_hash"
if [[ "$download" == true ]]; then
  # Other steps read this name to save a library that they had to compile.
  if [[ -n "${GITHUB_OUTPUT:-}" ]]; then
    echo "artifact=$artifact" >>"$GITHUB_OUTPUT"
  fi
  rm -f -- "$output_dir"/{"$library",source-id,checksums.txt,provenance.txt}
  download_dir="$(mktemp -d)"
  trap 'rm -rf -- "$download_dir"' EXIT
  result="$(python3 "$repo_root/contrib/scripts/wasmvm-reuse-library.py" "$artifact" "$download_dir/library")"
  if [[ "$result" == reused=true && -f "$download_dir/library/provenance.txt" &&
    "$(cat "$download_dir/library/source-id")" == "$stamp" ]]; then
    cp "$download_dir/library"/{"$library",source-id,checksums.txt,provenance.txt} "$output_dir/"
  fi
  exit 0
fi

if [[ "${NIBIRU_WASMVM_NATIVE:-false}" == true || "$os_name" == darwin && "$(uname -s)" == Darwin ]]; then
  export RUSTFLAGS="${RUSTFLAGS:-} -C relocation-model=pic"
  cargo +1.95.0 build --locked --release \
    --manifest-path "$repo_root/lib/wasmvm/libwasmvm/Cargo.toml" \
    --target "$rust_target" --example wasmvmstatic --features "$cargo_features"
  cp "${CARGO_TARGET_DIR:-$repo_root/lib/wasmvm/libwasmvm/target}/$rust_target/release/examples/libwasmvmstatic.a" "$output_dir/$library"
elif [[ "$os_name" == linux ]]; then
  docker buildx build --platform "linux/$arch_name" \
    --file "$repo_root/contrib/docker/Dockerfile.wasmvm-source" \
    --build-arg "WASMVM_CARGO_FEATURES=$cargo_features" \
    --output "type=local,dest=$output_dir" "$repo_root"
else
  echo "Darwin source builds require a native macOS host; use just wasmvm artifact-darwin for cross builds" >&2
  exit 1
fi
(
  cd "$output_dir"
  "${sha256[@]}" "$library" >checksums.txt
  printf '%s\n' "$stamp" >source-id
  printf 'commit=%s\nsource_sha256=%s\ntarget=%s\ncompiler=%s\nrust=1.95.0\nwasmer=7.4.2\nwasmvm=1.5.10-nibiru.1\n' \
    "$source_commit" "$source_hash" "$rust_target" "$compiler" >provenance.txt
)
