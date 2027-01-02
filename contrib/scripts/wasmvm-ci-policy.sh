#!/usr/bin/env bash
# Select Wasm VM tests, platform builds, and release publication.
set -euo pipefail

usage() {
  echo "Usage: $0 EVENT REF HAS_VM_CHANGES DRAFT HAS_DRAFT_VM_CHANGES (last three: true|false)" >&2
  exit 2
}
[[ $# -eq 5 ]] || usage
for flag in "$3" "$4" "$5"; do
  [[ "$flag" == true || "$flag" == false ]] || usage
done

event="$1"
ref="$2"
has_changes="$3"
# A draft pull request counts only changes in the VM's own folders.
if [[ "$event" == pull_request && "$4" == true ]]; then
  has_changes="$5"
fi
do_run=false
do_package=false
do_release=false
reason="No Wasm VM FFI changes detected."

case "$event" in
  schedule|workflow_dispatch)
    do_run=true
    do_package=true
    reason="Scheduled or manual full Wasm VM validation."
    ;;
  push)
    if [[ "$ref" =~ ^refs/tags/lib/wasmvm/v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
      do_run=true
      do_package=true
      do_release=true
      reason="Wasm VM version tag runs full validation and release publication."
    elif [[ "$ref" == refs/heads/main && "$has_changes" == true ]]; then
      do_run=true
      reason="Wasm VM FFI changes detected on main."
    fi
    ;;
  pull_request)
    if [[ "$has_changes" == true ]]; then
      do_run=true
      reason="Wasm VM FFI changes detected in pull request."
    fi
    ;;
esac

printf 'do-run=%s\ndo-package=%s\ndo-release=%s\nreason=%s\n' \
  "$do_run" "$do_package" "$do_release" "$reason"
