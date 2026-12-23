#!/usr/bin/env python3
"""Fold in-tree Go modules into the root module and rewrite their import paths.

Every `replace OLD => ./lib/...` line in the root go.mod names an in-tree copy
of an upstream module. This script makes each copy a plain package directory of
the root module:

  1. Rewrites Go string literals that name the old path (import specs, and
     names such as "cosmossdk.io/errors.Wrap" that code matches at run time)
     to ROOT_MODULE/<dir>. Comments and raw strings (struct tags) stay.
  2. Rewrites //go:linkname targets the same way.
  3. Deletes the copies' go.mod and go.sum.
  4. Drops their replace and require lines from the root go.mod and rewrites
     their `tool` lines.
  5. With --run: gofmt -w on changed files, then `go mod tidy`, then fails if
     `go list -m all` still lists a folded module (a second copy in the build).

A module stays as it is (replace line and go.mod kept) while a package from a
module outside the repo imports it: folding it would make that importer pull
the upstream copy next to the in-tree one. `go list -deps -test ./...` finds
those importers.

Dry run (default) prints the plan and writes nothing. --run applies it.
"""

from __future__ import annotations

import argparse
from dataclasses import dataclass, field
from pathlib import Path
import re
import subprocess
import sys


ROOT = Path(__file__).resolve().parents[2]
# testdata stays in: Go code may import a package under testdata by its path.
SKIP_DIRS = {".git", "node_modules", "target", "vendor"}
LOOPVAR_GO = (1, 22)  # per-iteration loop variables start here


@dataclass
class Module:
    old: str  # upstream module path, e.g. cosmossdk.io/math
    rel: str  # directory relative to the root, e.g. lib/third_party/cosmossdk/math
    new: str  # path inside the root module
    go: str = ""  # go directive of the nested go.mod


@dataclass
class Plan:
    root_module: str
    modules: list[Module]
    edits: dict[Path, str] = field(default_factory=dict)  # file -> new text
    counts: dict[str, int] = field(default_factory=dict)  # old path -> literals
    left: list[str] = field(default_factory=list)  # literals not rewritten
    gomod: str = ""  # new root go.mod text
    delete: list[Path] = field(default_factory=list)
    protos: list[str] = field(default_factory=list)  # .proto files naming old paths
    kept: dict[str, list[str]] = field(default_factory=dict)  # old path -> outside importers


def parse_go_mod(text: str) -> tuple[str, list[tuple[str, str]]]:
    """Return the module path and the local (./ or ../) replace targets."""
    module = ""
    local: list[tuple[str, str]] = []
    in_replace = False
    for raw in text.splitlines():
        line = raw.split("//", 1)[0].strip()
        if line.startswith("module "):
            module = line.split()[1]
        if line == "replace (":
            in_replace = True
            continue
        if in_replace and line == ")":
            in_replace = False
            continue
        body = line[len("replace "):] if line.startswith("replace ") else line if in_replace else ""
        if "=>" not in body:
            continue
        old, new = (part.split() for part in body.split("=>", 1))
        if new and new[0].startswith(("./", "../")):
            local.append((old[0], new[0]))
    return module, local


def edit_go_mod(text: str, mods: list["Module"]) -> str:
    """Drop replace and require lines of folded modules; rewrite tool lines."""
    olds = {m.old for m in mods}
    out = []
    block = ""
    for raw in text.splitlines(keepends=True):
        words = raw.split("//", 1)[0].split()
        if len(words) == 2 and words[1] == "(":
            block = words[0]
        elif words == [")"]:
            block = ""
        kind = block
        if words and words[0] in ("replace", "require", "tool"):
            kind, words = words[0], words[1:]
        if kind in ("replace", "require") and words and words[0] in olds \
                and ("=>" in words or len(words) == 2):
            continue
        if kind == "tool" and len(words) == 1:
            for m in mods:  # longest path first
                if words[0] == m.old or words[0].startswith(m.old + "/"):
                    raw = raw.replace(words[0], m.new + words[0][len(m.old):], 1)
                    break
        out.append(raw)
    return "".join(out)


def outside_importers(listing: str, olds: set[str], root_module: str) -> dict[str, list[str]]:
    """Map each old module path to packages outside the repo that import it.

    listing has one line per package: import path, module path, imports,
    separated by tabs (see go_list). Packages of the root module and of
    modules in olds are inside the repo. Modules found are removed from the
    fold and the search repeats, since a kept module may import another one.
    """
    rows = []
    for line in listing.splitlines():
        parts = line.split("\t")
        if len(parts) == 3:
            rows.append((parts[0], parts[1], parts[2].split()))
    folded = set(olds)
    found: dict[str, list[str]] = {}
    while True:
        new: dict[str, list[str]] = {}
        for pkg, module, imports in rows:
            if not module or module == root_module or module in folded:
                continue
            for imp in imports:
                for old in folded:
                    if imp == old or imp.startswith(old + "/"):
                        new.setdefault(old, []).append(f"{pkg} ({module})")
        if not new:
            return found
        for old, importers in new.items():
            found[old] = sorted(set(importers))
            folded.discard(old)


def still_required(listing: str, olds: list[str]) -> list[str]:
    """Folded module paths that `go list -m all` output still names."""
    present = {line.split()[0] for line in listing.splitlines() if line.strip()}
    return sorted(old for old in olds if old in present)


def go_list(root: Path) -> str:
    fmt = "{{.ImportPath}}\t{{with .Module}}{{.Path}}{{end}}\t{{join .Imports \" \"}}"
    result = subprocess.run(["go", "list", "-deps", "-test", "-f", fmt, "./..."],
                            cwd=root, capture_output=True, text=True)
    if result.returncode != 0:
        raise SystemExit(f"error: go list failed:\n{result.stderr}")
    return result.stdout


def go_version(text: str) -> str:
    match = re.search(r"^go\s+(\S+)", text, re.M)
    return match.group(1) if match else ""


def older_than(version: str, limit: tuple[int, int]) -> bool:
    parts = [int(p) for p in re.findall(r"\d+", version)[:2]] or [0]
    return tuple(parts + [0] * (2 - len(parts))) < limit


def literal_spans(src: str) -> list[tuple[int, int, str]]:
    """Yield (start, end, kind) of interpreted strings and line comments.

    kind is "str" for "..." literals outside comments and "line" for // lines.
    Raw strings, runes and block comments are skipped.
    """
    spans = []
    i, n = 0, len(src)
    while i < n:
        c = src[i]
        if src.startswith("//", i):
            j = src.find("\n", i)
            j = n if j < 0 else j
            spans.append((i, j, "line"))
            i = j
        elif src.startswith("/*", i):
            j = src.find("*/", i + 2)
            i = n if j < 0 else j + 2
        elif c == "`":
            j = src.find("`", i + 1)
            i = n if j < 0 else j + 1
        elif c in "\"'":
            j = i + 1
            while j < n and src[j] != c and src[j] != "\n":
                j += 2 if src[j] == "\\" else 1
            if c == '"':
                spans.append((i, j + 1, "str"))
            i = j + 1
        else:
            i += 1
    return spans


def target_dir(mod: Module, rest: str) -> str:
    """Directory (relative to mod.rel) of the package a literal names."""
    if rest.startswith("."):
        return ""
    last = rest.rsplit("/", 1)
    head, tail = (last[0], last[1]) if len(last) == 2 else ("", last[0])
    return (head + "/" + tail.split(".", 1)[0]).strip("/")


def rewrite_value(value: str, mods: list[Module], root: Path) -> tuple[str, Module | None, bool]:
    """Rewrite one literal value. Returns (new, module, rewritten)."""
    for mod in mods:
        if value == mod.old or value.startswith((mod.old + "/", mod.old + ".")):
            rest = value[len(mod.old):]
            sub = target_dir(mod, rest)
            if not (root / mod.rel / sub).is_dir():
                return value, mod, False
            return mod.new + rest, mod, True
    return value, None, False


def rewrite_source(src: str, mods: list[Module], root: Path, plan: Plan, name: str) -> str:
    out, last = [], 0
    for start, end, kind in literal_spans(src):
        text = src[start:end]
        if kind == "str":
            new, mod, done = rewrite_value(text[1:-1], mods, root)
            if mod is None:
                continue
            if not done:
                plan.left.append(f"{name}: {text} (no such directory in-tree)")
                continue
            plan.counts[mod.old] = plan.counts.get(mod.old, 0) + 1
            out += [src[last:start], '"', new, '"']
            last = end
        elif text.startswith("//go:linkname "):
            parts = text.split()
            if len(parts) == 3:
                pkg, _, sym = parts[2].rpartition(".")
                new, mod, done = rewrite_value(pkg, mods, root)
                if done and mod is not None:
                    plan.counts[mod.old] = plan.counts.get(mod.old, 0) + 1
                    out += [src[last:start], f"//go:linkname {parts[1]} {new}.{sym}"]
                    last = end
    if last == 0:
        return src
    out.append(src[last:])
    return "".join(out)


def go_files(root: Path, skip: list[Path]):
    for path in sorted(root.rglob("*.go")):
        rel = path.relative_to(root)
        if any(part in SKIP_DIRS for part in rel.parts[:-1]):
            continue
        if any(path.is_relative_to(s) for s in skip):
            continue
        yield path


def make_plan(root: Path, listing: str | None = None) -> Plan:
    gomod_path = root / "go.mod"
    gomod = gomod_path.read_text()
    root_module, local = parse_go_mod(gomod)
    if not root_module:
        raise SystemExit(f"error: no module line in {gomod_path}")
    mods = []
    for old, target in local:
        rel = (root / target).resolve().relative_to(root.resolve()).as_posix()
        nested = root / rel / "go.mod"
        if not nested.is_file():
            raise SystemExit(f"error: replace target {target} for {old} has no go.mod")
        mods.append(Module(old, rel, f"{root_module}/{rel}", go_version(nested.read_text())))
    mods.sort(key=lambda m: len(m.old), reverse=True)  # longest path wins
    kept = outside_importers(listing, {m.old for m in mods}, root_module) if listing else {}
    plan = Plan(root_module, [m for m in mods if m.old not in kept], kept=kept)
    mods = plan.modules

    # Other nested modules (not folded) keep their own imports.
    folded = {root / m.rel for m in mods}
    skip = [p.parent for p in root.rglob("go.mod")
            if p.parent != root and p.parent not in folded
            and not any(part in SKIP_DIRS for part in p.relative_to(root).parts)]
    for path in go_files(root, skip):
        src = path.read_text()
        new = rewrite_source(src, mods, root, plan, path.relative_to(root).as_posix())
        if new != src:
            plan.edits[path] = new

    pattern = re.compile("|".join(re.escape(m.old) + r"(?=[/.\"]|$)" for m in mods))
    for path in sorted(root.rglob("*.proto")):
        rel = path.relative_to(root)
        if not any(part in SKIP_DIRS for part in rel.parts) and pattern.search(path.read_text()):
            plan.protos.append(rel.as_posix())

    plan.gomod = edit_go_mod(gomod, mods)
    for m in mods:
        for name in ("go.mod", "go.sum"):
            if (root / m.rel / name).is_file():
                plan.delete.append(root / m.rel / name)
    return plan


def describe(plan: Plan) -> str:
    lines = [f"root module: {plan.root_module}", "", "path map:"]
    for m in sorted(plan.modules, key=lambda m: m.old):
        warn = "  (go %s: loop variables become per-iteration)" % m.go if older_than(m.go, LOOPVAR_GO) else ""
        lines.append(f"  {m.old} -> {m.new}  [{plan.counts.get(m.old, 0)} literals]{warn}")
    for old, importers in sorted(plan.kept.items()):
        lines.append(f"  KEPT {old}: imported from outside the repo by {len(importers)} packages, e.g.")
        lines += [f"    {x}" for x in importers[:3]]
    lines += ["", f"files to rewrite: {len(plan.edits)}",
              f"files to delete: {len(plan.delete)}"]
    lines += [f"  {p}" for p in plan.delete]
    if plan.protos:
        lines += ["", f".proto files that still name old paths (regeneration only): {len(plan.protos)}"]
    if plan.left:
        lines += ["", f"literals left as is: {len(plan.left)}"]
        lines += [f"  {x}" for x in plan.left[:20]]
        if len(plan.left) > 20:
            lines.append(f"  ... {len(plan.left) - 20} more")
    return "\n".join(lines)


def run(command: list[str], root: Path) -> None:
    result = subprocess.run(command, cwd=root)
    if result.returncode != 0:
        raise SystemExit(f"error: {' '.join(command)} exited {result.returncode}")


def apply(plan: Plan, root: Path, tidy: bool) -> None:
    for path, text in plan.edits.items():
        path.write_text(text)
    (root / "go.mod").write_text(plan.gomod)
    for path in plan.delete:
        path.unlink()
    changed = [str(p) for p in plan.edits]
    for i in range(0, len(changed), 500):
        run(["gofmt", "-w", *changed[i:i + 500]], root)
    if tidy:
        run(["go", "mod", "tidy"], root)
        listing = subprocess.run(["go", "list", "-m", "all"], cwd=root,
                                 capture_output=True, text=True, check=True).stdout
        left = still_required(listing, [m.old for m in plan.modules])
        if left:
            raise SystemExit("error: folded modules still in the build: " + ", ".join(left))


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    parser.add_argument("--run", action="store_true", help="apply the plan (default: dry run)")
    parser.add_argument("--no-tidy", action="store_true", help="skip go mod tidy after --run")
    parser.add_argument("--root", type=Path, default=ROOT, help="repository root")
    parser.add_argument("--no-import-check", action="store_true",
                        help="skip the go list check for importers outside the repo")
    args = parser.parse_args(argv)
    root = args.root.resolve()
    plan = make_plan(root, None if args.no_import_check else go_list(root))
    print(describe(plan))
    if not plan.modules:
        print("\nnothing to fold: go.mod has no local replace lines")
        return 0
    if not args.run:
        print("\ndry run: nothing written. Pass --run to apply.")
        return 0
    apply(plan, root, tidy=not args.no_tidy)
    print("\napplied")
    return 0


if __name__ == "__main__":
    sys.exit(main())
