#!/usr/bin/env python3
"""Records the chains in testdata/chains from a Go node.

usage: record.py CHECKOUT OUT [contracts | mint | hooks | staking]...

CHECKOUT is a work tree of SaiDotFun/nibiru at the commit that testdata/README.md
names. This changes it: it copies the exporter into it, and it hides the paths of
the machine that built the contracts. It builds both programs without build
paths, because Go puts its source paths into errors. OUT gets the files
of testdata/chains. The ports 26656, 26657, 9090 and 1317 must be free.
"""

import gzip
import hashlib
import os
import re
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path

import contracts
import hooks
import mint
import staking
from common import activated

REPO = Path(__file__).resolve().parents[5]
SCENARIOS = {"contracts": contracts, "mint": mint, "hooks": hooks, "staking": staking}


def hide_paths(checkout):
    """Overwrites the folders of a local build in the embedded contracts, byte
    for byte, so that the code stays the same. CI builds name /usr/local/cargo."""
    crates = b"/.cargo/registry/src"
    for path in checkout.rglob("x_*.wasm.gz"):
        old = gzip.decompress(path.read_bytes())
        before = [old[max(0, m.start() - 64) : m.start()] for m in re.finditer(re.escape(crates), old)]
        if not before:
            continue
        home = os.path.commonprefix([text[::-1] for text in before])[::-1]
        home = home[home.index(b"/") :]
        folder = re.escape(home) + rb"(?:[\w./-]*?(?=/lib/nibiru-std/)|(?=/\.cargo/))"
        new = re.sub(folder, lambda m: b"/" + b"x" * (len(m[0]) - 1), old)
        if new == old:
            continue
        assert home not in new, f"{path} still names {home}"
        pack(new, path)
        sums = [hashlib.sha256(code).hexdigest() for code in (old, new)]
        for source in path.parent.glob("*.go"):
            text = source.read_text()
            if sums[0] in text:
                source.write_text(text.replace(*sums))


def build(checkout, tmp):
    hide_paths(checkout)
    for part in ("node/crates/replay/export", "contrib/cutover"):
        shutil.copytree(REPO / part, checkout / part, dirs_exist_ok=True)
    built = []
    for name, package in (("nibid", "./x/cli"), ("export", "./node/crates/replay/export")):
        built.append(str(tmp / name))
        subprocess.run(["go", "build", "-trimpath", "-o", built[-1], package], cwd=checkout, check=True)
    return built


def pack(data, path):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(gzip.compress(data, 9, mtime=0))


def record(name, nibid, export, checkout, out, tmp):
    module, chain, trace = SCENARIOS[name], tmp / name, tmp / f"{name}-trace"
    changes = {key: getattr(module, key) for key in ("genesis", "before") if hasattr(module, key)}
    with activated(nibid, chain, **changes) as c:
        c.checkout = checkout
        module.scenario(c)
    subprocess.run(
        [export, "-home", str(c.home), "-out", str(trace), "-unset-at", f"{c.upgrade}:NIBIRU_STAKINGNET_PRE"],
        check=True,
        env=os.environ | {"NIBIRU_STAKINGNET_PRE": "1"},
    )
    pack((trace / "trace.bin").read_bytes(), out / f"{name}.bin.gz")
    # A test must keep the code that a transaction uploads, so it does not get it.
    uploaded = {hashlib.sha256((checkout / p).read_bytes()).hexdigest() for p in (hooks.TESTER, hooks.REFLECT)}
    for code in (trace / "wasm").iterdir():
        if code.stem not in uploaded:
            pack(code.read_bytes(), out / "wasm" / f"{code.name}.gz")
    print(f"{name}: the contracts run from block {c.upgrade + 1}", flush=True)


def main():
    checkout, out, *names = sys.argv[1:]
    checkout, out = Path(checkout).resolve(), Path(out).resolve()
    with tempfile.TemporaryDirectory() as tmp:
        nibid, export = build(checkout, Path(tmp))
        for name in names or SCENARIOS:
            record(name, nibid, export, checkout, out, Path(tmp))


if __name__ == "__main__":
    main()
