#!/usr/bin/env bash
# Script to publish coupled packages in the correct order
# Usage: ./scripts/publish-coupled.sh [--run] [--help]

set -Eeuo pipefail

repo_root="$(git rev-parse --show-toplevel)"
cd "$repo_root"

# Default values - DRY RUN BY DEFAULT for safety
DRY_RUN=true
PACKAGES=("nibiru-std-derive" "nibiru-std")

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

if [ "$DRY_RUN" = true ]; then
    echo "📦 DRY RUN: Publishing coupled packages version $VERSION"
    echo "========================================================"
else
    echo "📦 Publishing coupled packages version $VERSION"
    echo "================================================"
fi

wait_for_registry_package() {
    local package="$1"
    local attempts=30

    for ((attempt = 1; attempt <= attempts; attempt++)); do
        if cargo info "${package}@${VERSION}" >/dev/null 2>&1; then
            return 0
        fi
        echo "Waiting for ${package}@${VERSION} to reach crates.io (${attempt}/${attempts})..."
        sleep 5
    done

    echo "${package}@${VERSION} is not visible on crates.io after $((attempts * 5)) seconds." >&2
    return 1
}

publish_package() {
    local package=$1
    local package_dir="lib/$package"

    echo "📦 Publishing $package..."

    if [ ! -d "$package_dir" ]; then
        echo "❌ Package directory $package_dir not found"
        exit 1
    fi

    cd "$package_dir"

    if [ "$DRY_RUN" = false ]; then
        echo "🚀 Publishing $package@$VERSION to crates.io..."
        cargo publish --allow-dirty
    fi

    cd - > /dev/null
    echo "✅ $package published successfully"
    echo ""
}

if [ "$DRY_RUN" = true ]; then
    # The standard library depends on the derive crate at this unpublished version.
    # Package the derive crate first and inspect the standard library's file list.
    cargo publish -p nibiru-std-derive --dry-run --allow-dirty
    cargo package -p nibiru-std --list --allow-dirty
    echo "nibiru-std publish validation runs after its derive dependency is public."
else
    publish_package nibiru-std-derive
    wait_for_registry_package nibiru-std-derive
    publish_package nibiru-std
fi

if [ "$DRY_RUN" = true ]; then
    echo "✅ Coupled release dry run passed."
    echo ""
    echo "Dry-run package set:"
else
    echo "✅ All coupled packages published successfully!"
    echo ""
    echo "Published packages:"
fi
for package in "${PACKAGES[@]}"; do
    echo "  - $package@$VERSION"
done
