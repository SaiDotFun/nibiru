#!/usr/bin/env python3
"""Import an upstream CometBFT checkout into a directory as Nibiru BFT.

Copies the files git tracks in SRC into DEST with Nibiru's layout:

- The module path github.com/cometbft/cometbft becomes
  github.com/NibiruChain/nibiru/v2/bft in Go, proto, shell, and Makefile
  sources. Web links to the upstream repo and other modules that share the
  prefix, such as github.com/cometbft/cometbft-db, stay.
- cmd/cometbft becomes cmd/nibiru-bft, in file paths and import paths.
- Files that belong to a standalone upstream module (go.mod, go.sum, the
  Makefile, changelog fragments, release scripts) are left out, because bft/
  is part of Nibiru's root module and builds with bft/justfile.
- gofmt re-sorts the rewritten imports, as the original import did.

Nibiru's own patches are not applied. Rebase them onto the result: import the
old upstream tag with this script, diff that against bft/, and replay the
diff onto an import of the new tag.

Usage:
  bft/scripts/import_upstream.py SRC DEST [--run]

Without --run it prints what it would do. DEST is replaced entirely.
"""

from __future__ import annotations

import argparse
import re
import shutil
import subprocess
import sys
from pathlib import Path

UPSTREAM_MODULE = "github.com/cometbft/cometbft"
NIBIRU_MODULE = "github.com/NibiruChain/nibiru/v2/bft"

# Paths (exact files or directory prefixes) left out of the import.
EXCLUDED = (
    ".changelog/",
    ".github/",
    "go.mod",
    "go.sum",
    "Makefile",
    "tests.mk",
    "dredd.yml",
    "buf.work.yaml",
    "scripts/authors.sh",
    "scripts/dist.sh",
    "scripts/get_nodejs.sh",
    "scripts/linkify_changelog.py",
)

RENAMES = (("cmd/cometbft/", "cmd/nibiru-bft/"),)

REWRITTEN_SUFFIXES = (".go", ".proto", ".sh")

# The module path: not inside a URL, and not a longer module name.
MODULE_RE = re.compile(
    rb"(?<!://)" + re.escape(UPSTREAM_MODULE.encode()) + rb"(?![\w.-])"
)


def is_excluded(rel: str) -> bool:
    return any(rel == e or (e.endswith("/") and rel.startswith(e)) for e in EXCLUDED)


def dest_path(rel: str) -> str:
    for old, new in RENAMES:
        if rel.startswith(old):
            return new + rel[len(old) :]
    return rel


def rewrite(data: bytes) -> bytes:
    data = MODULE_RE.sub(NIBIRU_MODULE.encode(), data)
    for old, new in RENAMES:
        data = data.replace(
            f"{NIBIRU_MODULE}/{old}".encode(), f"{NIBIRU_MODULE}/{new}".encode()
        )
        data = data.replace(
            f'"{NIBIRU_MODULE}/{old.rstrip("/")}"'.encode(),
            f'"{NIBIRU_MODULE}/{new.rstrip("/")}"'.encode(),
        )
    return data


def plan(src: Path) -> list[tuple[str, str]]:
    """Return (source path, destination path) pairs for the tracked files."""
    out = subprocess.run(
        ["git", "-C", str(src), "ls-files", "-z"],
        check=True,
        capture_output=True,
    ).stdout
    files = [f for f in out.decode().split("\0") if f]
    return [(f, dest_path(f)) for f in sorted(files) if not is_excluded(f)]


def import_tree(src: Path, dest: Path) -> list[Path]:
    """Replace DEST with the rewritten import. Return the Go files written."""
    if dest.exists():
        shutil.rmtree(dest)
    go_files: list[Path] = []
    for rel, out_rel in plan(src):
        source = src / rel
        target = dest / out_rel
        target.parent.mkdir(parents=True, exist_ok=True)
        if source.is_symlink():
            target.symlink_to(source.readlink())
            continue
        data = source.read_bytes()
        if target.suffix in REWRITTEN_SUFFIXES or target.name == "Makefile":
            data = rewrite(data)
        target.write_bytes(data)
        target.chmod(source.stat().st_mode & 0o777)
        if target.suffix == ".go":
            go_files.append(target)
    return go_files


def gofmt(files: list[Path]) -> None:
    for start in range(0, len(files), 200):
        batch = [str(f) for f in files[start : start + 200]]
        subprocess.run(["gofmt", "-w", *batch], check=True)


def main(argv: list[str]) -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("src", type=Path, help="upstream CometBFT git checkout")
    parser.add_argument("dest", type=Path, help="directory to replace, e.g. bft")
    parser.add_argument("--run", action="store_true", help="write DEST")
    args = parser.parse_args(argv)

    pairs = plan(args.src)
    renamed = sum(1 for a, b in pairs if a != b)
    print(f"{len(pairs)} files from {args.src} -> {args.dest} ({renamed} renamed)")
    if not args.run:
        print("Dry run. Pass --run to replace DEST.")
        return 0
    gofmt(import_tree(args.src, args.dest))
    print(f"Imported into {args.dest}")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
