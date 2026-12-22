#!/usr/bin/env bash
# Script to publish coupled packages in the correct order
# Usage: contrib/scripts/publish-coupled.sh [--run] [--help]

set -Eeuo pipefail

repo_root="$(git rev-parse --show-toplevel)"
cd "$repo_root"

# Default values - DRY RUN BY DEFAULT for safety
DRY_RUN=true

# Parse arguments
while [[ $# -gt 0 ]]; do
    case $1 in
        --run)
            DRY_RUN=false
            shift
            ;;
        -h|--help)
            echo "Usage: $0 [--run] [--help]"
            echo "  --run        Actually publish to crates.io (default is dry-run)"
            echo "  --help       Show this help message"
            echo ""
            echo "This script reads the workspace version from Cargo.toml and publishes"
            echo "coupled packages in dependency order. Dry-run is the default for safety."
            exit 0
            ;;
        *)
            echo "Unknown option $1"
            echo "Use --help for usage information"
            exit 1
            ;;
    esac
done

# Read workspace version from Cargo.toml
VERSION=$(grep '^package.version' Cargo.toml | sed 's/.*= *"\([^"]*\)".*/\1/')
echo "📖 Reading workspace version from Cargo.toml: $VERSION"

# Verify both the workspace dependency and the standard library's derive dependency.
for manifest in Cargo.toml lib/nibiru-std/Cargo.toml; do
    dependency_version=$(grep -E '^nibiru-std(-derive)? = .*version = "' "$manifest" | sed 's/.*version = "\([^"]*\)".*/\1/')
    if [ "$dependency_version" != "$VERSION" ]; then
        echo "Dependency version in $manifest ($dependency_version) doesn't match $VERSION"
        exit 1
    fi
done

# Cargo packages both crates against a temporary registry, then publishes
# the derive crate first and waits for its registry entry before the library.
args=(--locked --registry crates-io -p nibiru-std-derive -p nibiru-std)
if [ "$DRY_RUN" = true ]; then
    args+=(--dry-run)
fi
cargo publish "${args[@]}"
