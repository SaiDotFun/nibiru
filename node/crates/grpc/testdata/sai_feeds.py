#!/usr/bin/env python3
"""What sai-keeper receives from nibirud for real Sai events, next to a Go node.

  sai_feeds.py NIBID NIBIRUD CLIENTS SEED CONTRACT.wasm CHAIN HOME SDK SAI

The first arguments are those of feeds.py. SAI is a checkout of sai-perps with
the Wasm files of a release in `artifacts/` and the packages of `scripts/`
installed. It is copied, not changed. Its own scripts deploy the contracts, open
and close positions, and run on each node alone, in a network of its own, because
they use the standard ports.
"""

import os
import re
import shutil
import subprocess
import sys
from collections import Counter
from pathlib import Path
from typing import Any

import clients
import feeds
from clients import CHAIN, HOME, NIBID, NODES, RPC, SEED

SAI = Path(sys.argv[9]).resolve()
NODES.update(go=26000, rust=26000)
# From the suite, scripts/e2e/sai_e2e.ts. RECIPIENT is its first address.
WORDS = (
    "guard cream sadness conduct invite crumble clock pudding hole grit liar hotel "
    "maid produce squeeze return argue turtle know drive eight casino maze host"
)
# The suite makes the last two itself if they are missing, but at random.
KEYS = ("validator", "e2e-evm-funder", "e2e-wasm-trader")
USDC = f"tf/{clients.RECIPIENT}/usdc"


# Inside the values of Sai's events: blocks, times, and the borrowing fee, which
# grows with each block.
PLACE = re.compile(
    r'(\\*"(?:created_block|closed_block|last_oi_update_ts|\w+_last_update_time)\\*":\\*"?'
    r'|"key\\*":\\*"acc_(?:\w+_)?fee(?:_\w+)?\\*",\\*"value\\*":\\*")[\d.]+'
)


def prepare() -> None:
    """Both nodes start from the same block of the same chain."""
    clients.make_homes()
    go = clients.start("go")
    try:
        clients.wait_for_blocks("go", clients.FIRST)
        go_rpc = f"http://127.0.0.1:{NODES['go'] + RPC}"
        clients.run(SEED, CHAIN / "trace", go_rpc, HOME / "rust")
    finally:
        go.terminate()
        go.wait(timeout=30)
    shutil.rmtree(HOME / "go/data")
    shutil.copytree(CHAIN / "go/data", HOME / "go/data")
    # The suite reads the answers of nibid as JSON.
    clients.run(NIBID, "config", "output", "json", "--home", HOME / "user/.nibid")
    keys = ("--keyring-backend", "test", "--home", HOME / "user/.nibid")
    for index, name in enumerate(KEYS):
        subprocess.run(
            [NIBID, "keys", "add", name, "--recover", "--index", str(index), *keys],
            input=f"{WORDS}\n", text=True, check=True, capture_output=True,
        )  # fmt: skip
    (HOME / "bin").mkdir()
    (HOME / "bin/nibid").symlink_to(Path(NIBID).resolve())
    shutil.copy(Path(__file__).with_name("feeds.ts"), feeds.SDK)


def from_root(node: str, *message: str) -> None:
    clients.run(
        *(NIBID, "tx", *message, "--from", "node0", "-y"),
        *("--node", f"tcp://127.0.0.1:{NODES[node] + RPC}"),
        *("--chain-id", "nibiru-localnet-0", "--keyring-backend", "test"),
        *("--home", HOME / "go", "--fees", "60000unibi", "--gas", "600000"),
    )
    clients.wait_for_blocks(node, clients.height(node) + 3)


def suite(node: str, script: str) -> int:
    """Runs a script of the suite with nothing of this user's environment."""
    environment = {
        "HOME": str(HOME / "user"),
        "PATH": f"{HOME / 'bin'}:{os.environ['PATH']}",
        "LD_LIBRARY_PATH": os.environ.get("LD_LIBRARY_PATH", ""),
        "SAI_E2E_TRACE_DIR": str(HOME / f"{node}-suite/trace"),
    }
    with open(HOME / f"{node}-{script}.log", "w") as log:
        return subprocess.run(
            ["bun", "run", f"scripts/e2e/{script}"],
            cwd=HOME / f"{node}-suite", env=environment, stdout=log, stderr=log,
        ).returncode  # fmt: skip


def use(node: str) -> None:
    folder = HOME / f"{node}-suite"
    folder.mkdir()
    for part in ("artifacts", "evm", "scripts"):
        packages = shutil.ignore_patterns("node_modules")
        shutil.copytree(SAI / part, folder / part, ignore=packages)
        if part != "artifacts":
            packages = SAI / "scripts/node_modules"
            (folder / part / "node_modules").symlink_to(packages)
    process = clients.start(node)
    listener = None
    try:
        clients.wait_for_blocks(node, clients.FIRST)
        listener = feeds.Listener(node, ())
        clients.wait_for_blocks(node, clients.height(node) + 3)
        root = clients.RECIPIENT
        from_root(node, "bank", "send", "node0", root, "500000000000unibi")
        from_root(node, "sudo", "change-root", root)
        # It stops where its Solidity contracts begin: they are not built here.
        suite(node, "e2e_deploy.ts")
        made = [
            r["events"]["instantiate._contract_address"][0]
            for _, name, r in feeds.Received(node).events
            if name == "tx" and "instantiate._contract_address" in r["events"]
        ]
        assert len(made) == 4, f"{made}, see {HOME}/{node}-e2e_deploy.ts.log"
        where = ("--keyring-backend", "test", "--home", HOME / "user/.nibid")
        trader = clients.run(NIBID, "keys", "show", KEYS[2], "-a", *where).strip()
        (folder / "scripts/e2e/.cache/localnet_contracts.env").write_text(
            f'ORACLE_ADDRESS="{made[0]}"\nPERP_ADDRESS="{made[1]}"\n'
            f'USDC="{USDC}"\nE2E_WASM_TRADER_ADDR="{trader}"\n'
        )
        code = suite(node, "test_wasm_trading.ts")
        print(f"{node}: the trading script ended with {code}")
        # The block after a transaction has its results in the header.
        clients.wait_for_blocks(node, clients.height(node) + 3)
        listener.tell(f"end {clients.FIRST + 1} {listener.last_height()}")
        assert listener.process.wait(timeout=120) == 0
    finally:
        for running in (process, listener and listener.process):
            if running:
                running.terminate()
                running.wait(timeout=30)


def shown(value: Any) -> Any:
    """Without the place in the chain. Each node packs its own blocks, and gas
    depends on the place in a block: the replay of a whole chain compares it."""
    if isinstance(value, dict):
        if str(value.get("key")).startswith("acc_"):
            return value["key"]
        hidden = re.compile(r"index|tx_index|gas_used|(.*[.])?acc_(\w+_)?fee(_\w+)?")
        return {k: shown(v) for k, v in value.items() if not hidden.fullmatch(k)}
    if isinstance(value, list):
        return [shown(v) for v in value]
    return PLACE.sub(r"\1PLACE", value) if isinstance(value, str) else value


def by_transaction(node: feeds.Received, wanted: set[str]) -> dict[str, Any]:
    """What came for each transaction: the answer, the frame of its event and
    what sai-keeper's filter took from it."""
    came: dict[str, Any] = {name: {} for name in ("tx_search", "tx", "intents")}
    for tx in node.search["tx_search asc"]["txs"]:
        came["tx_search"][tx["hash"]] = tx
    for _, name, result in node.events:
        if name == "tx":
            came[name][result["events"]["tx.hash"][0]] = result
        elif name == "intents" and "tx_hash" in result:
            came[name][result["tx_hash"]] = result
    return {
        name: {h: shown(feeds.shown(found[h])) for h in sorted(wanted & found.keys())}
        for name, found in came.items()
    }


def compare() -> int:
    received = {node: feeds.Received(node) for node in NODES}
    sent: dict[str, set[str]] = {}
    for name, node in received.items():
        feeds.check(node)
        sent[name] = {tx["hash"] for tx in node.search["tx_search asc"]["txs"]}
    both = sent["go"] & sent["rust"]
    for name, node in received.items():
        for tx in node.search["tx_search asc"]["txs"]:
            if tx["hash"] not in both:
                print(f"only {name}: {re.findall('/[a-z.0-9]+[.]Msg[A-Za-z]+', tx['tx_result']['log'])[:1]}")
    kinds = Counter(
        kind
        for *_, r in received["go"].events
        for row in r.get("events", []) if "tx_hash" in r
        for kind in row["event"]
    )
    print(f"{len(both)} transactions in both, events of Sai: {dict(kinds)}")
    return feeds.report(received, {n: by_transaction(r, both) for n, r in received.items()})


def main() -> None:
    if len(sys.argv) > 10:
        use(sys.argv[10])
        return
    prepare()
    alone = ["unshare", "-rn", "sh", "-c", 'ip link set lo up && exec "$@"', "sh"]
    command = [*alone, sys.executable, "-B", *sys.argv]
    running = [subprocess.Popen([*command, node]) for node in NODES]
    if any([process.wait() for process in running]):
        sys.exit("a node failed")
    sys.exit(compare() > 0)


if __name__ == "__main__":
    main()
