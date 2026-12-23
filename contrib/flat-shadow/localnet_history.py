#!/usr/bin/env python3
"""Check history on a one-validator localnet that moved to the flat store.

Runs IAVL to height H and imports it like localnet.py, then checks on the flat
store, with a SIGKILL and restart in each part:

1. H answers as IAVL did, and lower heights are refused.
2. After flat-backfill, the ten heights below H answer as IAVL did.
3. Pruning removes heights in order, first below H and then H itself.
4. A second node joins by state sync and commits the same app hashes.

  contrib/flat-shadow/localnet_history.py --nibid BIN --flat-import BIN \\
      --flat-backfill BIN --home NEW_DIR

Needs `cast`, the default localnet ports and the same ports plus 10000. An
untouched copy of the node on IAVL gives the expected answers.
"""
import argparse
import base64
import json
import os
import re
import shutil
import signal
import socket
import subprocess
import sys
import time
import urllib.request

from localnet import OTHER, PORTS, REPO, WNIBI, Localnet, check, run

BELOW = 10  # heights below H to compare
PRUNE_EVERY = 20  # blocks, long enough for the checks between two passes
SNAPSHOT_EVERY = 10


class Node(Localnet):
    """A localnet node whose ports are moved by offset."""

    def __init__(self, nibid, home, offset=0):
        super().__init__(nibid, home)
        self.offset = offset

    def start(self, *args, env=None):
        for port in PORTS:
            with socket.socket() as s:
                s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
                try:
                    s.bind(("127.0.0.1", port + self.offset))
                except OSError:
                    sys.exit(f"port {port + self.offset} is in use")
        with open(self.log, "a") as log:
            self.node = subprocess.Popen(args, env={**os.environ, **(env or {})},
                                         stdout=log, stderr=subprocess.STDOUT)

    def start_node(self, *flags):
        self.flags = flags
        self.start(self.nibid, "start", "--home", self.home, "--log_level", "error", *flags)

    def kill_and_restart(self):
        top = self.height()
        self.stop(signal.SIGKILL)
        self.start_node(*self.flags)
        self.wait(top + 1)

    def rpc(self, path):
        url = f"http://127.0.0.1:{26657 + self.offset}/{path}"
        with urllib.request.urlopen(url, timeout=5) as r:
            return json.load(r)["result"]

    def query(self, *args):
        return super().query(*args, "--node", f"tcp://127.0.0.1:{26657 + self.offset}")

    def store_query(self, height):
        """The unibi supply record, read straight from the bank store."""
        return self.rpc('abci_query?path=%22/store/bank/key%22&data=0x00'
                        + b"unibi".hex() + f"&height={height}")["response"]

    def answers(self, height, contract, eth_addr):
        record = self.store_query(height)
        check(record["code"] == 0 and record["value"], f"store query at height {height}")
        count = self.query("wasm", "contract-state", "smart", contract,
                           base64.b64encode(b'{"count":{}}').decode(), "--b64",
                           "--height", str(height))["data"]
        wnibi = run("cast", "call", WNIBI, "balanceOf(address)(uint256)", eth_addr,
                    "--block", str(height), "--rpc-url", f"http://127.0.0.1:{8545 + self.offset}")
        return record["value"], self.balance(height), count, wnibi

    def refused(self, height):
        r = self.store_query(height)
        return bool(r["code"]) and not r.get("value") and "outside retained history" in r["log"]


def main():
    ap = argparse.ArgumentParser(description=__doc__,
                                 formatter_class=argparse.RawDescriptionHelpFormatter)
    for name in ("--nibid", "--flat-import", "--flat-backfill", "--home"):
        ap.add_argument(name, required=True)
    a = ap.parse_args()
    home = os.path.abspath(a.home)
    nibid = os.path.abspath(a.nibid)
    nodes = [Node(nibid, home), Node(nibid, home + "-iavl"), Node(nibid, home + "-joined", 10_000)]
    for node in nodes:
        if os.path.exists(node.home):
            sys.exit(f"{node.home} exists")
    try:
        stages(*nodes, os.path.abspath(a.flat_import), os.path.abspath(a.flat_backfill))
    finally:
        for node in nodes:
            if node.node is not None and node.node.poll() is None:
                node.node.kill()
                node.node.wait()


def stages(net, iavl, joined, flat_import, flat_backfill):
    localnet_sh = f"{REPO}/x/cli/localnet.sh"
    with open(localnet_sh) as f:
        mnemonic = re.search(r'^MNEMONIC="(.*)"', f.read(), re.M)[1]
    key = run("cast", "wallet", "private-key", mnemonic, "m/44'/118'/0'/0/0")
    eth_addr = run("cast", "wallet", "address", "--private-key", key)

    print("== IAVL")
    net.start("bash", localnet_sh, "--log-level", "error",
              env={"NIBIRU_LOCALNET_HOME": net.home, "BINARY": net.nibid})
    net.wait(2)
    addr = run(net.nibid, "keys", "show", "validator", "-a", "--home", net.home)
    net.tx("wasm", "store", f"{REPO}/evm/precompile/test/hello_world_counter.wasm")
    code = net.query("wasm", "list-code")["code_infos"][-1]["code_id"]
    net.tx("wasm", "instantiate", code, '{"count":0}', "--label", "c", "--no-admin")
    contract = net.query("wasm", "list-contract-by-code", code)["contracts"][0]

    def change():
        """Change bank, Wasm and EVM state in at least two blocks."""
        net.tx("bank", "send", addr, OTHER, "7unibi")
        net.tx("wasm", "execute", contract, '{"increment":{}}')
        run("cast", "send", WNIBI, "deposit()", "--value", "1ether", "--private-key", key,
            "--legacy", "--rpc-url", "http://127.0.0.1:8545")

    first = net.height()
    while net.height() < first + BELOW + 2:
        change()
    net.stop()
    shutil.copytree(net.home, iavl.home)

    out = run(flat_import, "-source", f"{net.home}/data", "-dest", f"{net.home}/data", timeout=300)
    H = int(re.search(r"^height +(\d+)", out, re.M)[1])
    print(f"H = {H}")
    iavl.start_node("--pruning", "nothing")
    iavl.wait(H + 1)
    want = {h: iavl.answers(h, contract, eth_addr) for h in range(H - BELOW, H + 1)}
    for i, what in enumerate(("balance", "Wasm count", "WNIBI balance"), 1):
        check(len({str(answer[i]) for answer in want.values()}) > 2, f"{what} differs between heights")
    iavl.stop()

    def same(node, heights):
        for h in heights:
            got = node.answers(h, contract, eth_addr)
            check(got == want[h], f"height {h} answers as before" +
                  ("" if got == want[h] else f": {got}, want {want[h]}"))

    print("== Flat, no history below H")
    net.start_node("--flat-store", "--pruning", "nothing")
    net.wait(H + 2)
    for part in ("before", "after"):
        same(net, [H])
        for h in (H - 1, H - BELOW):
            check(net.refused(h), f"height {h} is refused")
        check(net.store_query(net.height() + 100)["code"] != 0, "a height above the tip is refused")
        if part == "before":
            change()
            net.kill_and_restart()

    print("== Backfill")
    net.stop()
    print(run(flat_backfill, "-source", f"{net.home}/data", "-dest", f"{net.home}/data",
              timeout=300).splitlines()[-1])
    net.start_node("--flat-store", "--pruning", "nothing")
    net.wait(H + 1)
    same(net, range(H - BELOW, H + 1))
    net.kill_and_restart()
    same(net, (H - BELOW, H - 1, H))
    # Only the flat store has these heights; the next part prunes up to them.
    kept = (H + 15, H + 16)
    while net.height() <= kept[-1]:
        change()
    for h in kept:
        want[h] = net.answers(h, contract, eth_addr)

    print("== Pruning across H")
    # The first pass leaves H - 5 as the oldest height, the next one H + 15.
    tip = net.height()
    net.stop()
    due = ((tip + 2) // PRUNE_EVERY + 1) * PRUNE_EVERY
    keep = due - (H - 5)
    net.start_node("--flat-store", "--pruning", "custom", "--pruning-keep-recent", str(keep),
                   "--pruning-interval", str(PRUNE_EVERY))
    for due, oldest in ((due, H - 5), (due + PRUNE_EVERY, H + 15)):
        net.wait(due)
        end = time.time() + 5  # the pass runs in the background
        while not net.refused(oldest - 1) and time.time() < end:
            time.sleep(0.1)
        check(net.refused(oldest - 1), f"height {oldest - 1} is pruned after block {due}")
        same(net, [oldest])
        net.kill_and_restart()
        check(net.refused(oldest - 1), f"height {oldest - 1} is still refused after a kill")
        same(net, kept if oldest > H else (oldest, H, *kept))
        check(net.height() < due + PRUNE_EVERY, "the checks ended before the next pass")
        change()

    print("== State sync")
    net.stop()
    net.start_node("--flat-store", "--pruning", "custom", "--pruning-keep-recent", "20",
                   "--pruning-interval", str(PRUNE_EVERY),
                   "--state-sync.snapshot-interval", str(SNAPSHOT_EVERY))
    net.wait(tip)
    trusted = net.height()
    trust_hash = net.rpc(f"block?height={trusted}")["block_id"]["hash"]
    snapshot = (trusted // SNAPSHOT_EVERY + 1) * SNAPSHOT_EVERY
    join_by_state_sync(net, joined, trusted, trust_hash)
    # The light client needs the two headers after the snapshot.
    net.wait(snapshot + 3)
    change()
    joined.start_node("--flat-store", "--pruning", "nothing")
    joined.wait(snapshot + 4, limit=120)
    status = joined.rpc("status")["sync_info"]
    base = int(status["earliest_block_height"])
    check(base > trusted, f"the second node starts at height {base}, not at genesis")
    for part in ("before", "after"):
        change()
        height = net.height()
        for node in (net, joined):
            node.wait(height + 1)  # the results of the latest block may not be saved yet
        for h in range(height - 1, height + 1):
            hashes = [n.rpc(f"block_results?height={h}")["app_hash"] for n in (net, joined)]
            check(hashes[0] and hashes[0] == hashes[1], f"both nodes commit the same app hash at {h}")
        check(net.answers(height, contract, eth_addr) == joined.answers(height, contract, eth_addr),
              f"both nodes give the same answers at height {height}")
        check(joined.refused(base - 2), f"the second node refuses height {base - 2}")
        if part == "before":
            joined.kill_and_restart()
    joined.stop()
    net.stop()


def join_by_state_sync(net, joined, height, block_hash):
    """Prepare an empty home that will sync from net's snapshots."""
    run(joined.nibid, "init", "joined", "--chain-id", "nibiru-localnet-0", "--home", joined.home)
    shutil.copy(f"{net.home}/config/genesis.json", f"{joined.home}/config/genesis.json")
    peer = net.rpc("status")["node_info"]["id"] + "@127.0.0.1:26656"
    settings = {
        "p2p": {"persistent_peers": f'"{peer}"', "addr_book_strict": "false",
                "allow_duplicate_ip": "true"},
        "statesync": {"enable": "true",
                      "rpc_servers": '"http://127.0.0.1:26657,http://127.0.0.1:26657"',
                      "trust_height": str(height), "trust_hash": f'"{block_hash}"',
                      "trust_period": '"168h0m0s"'},
    }
    ports = re.compile(r":(%s)\b" % "|".join(map(str, (*PORTS, 9091, 26658, 26660))))
    for name in ("app.toml", "config.toml"):
        with open(f"{net.home}/config/{name}") as f:
            text = ports.sub(lambda m: f":{int(m[1]) + joined.offset}", f.read())
        if name == "config.toml":
            for section, values in settings.items():
                head, found, rest = text.partition(f"\n[{section}]\n")
                check(found, f"config.toml has a section {section}")
                body, sep, tail = rest.partition("\n[")
                for k, v in values.items():
                    body, n = re.subn(rf"(?m)^{k} = .*$", lambda _: f"{k} = {v}", body)
                    check(n == 1, f"config.toml sets {section}.{k}")
                text = head + found + body + sep + tail
        with open(f"{joined.home}/config/{name}", "w") as f:
            f.write(text)


if __name__ == "__main__":
    main()
