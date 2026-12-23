#!/usr/bin/env python3
"""Check history on a one-validator localnet that moved to the flat store.

Runs IAVL to height H and imports it like localnet.py, then checks on the flat
store, with a SIGKILL and restart in each part:

1. H answers as IAVL did, and lower heights are refused.
2. After flat-backfill, the ten heights below H answer as IAVL did.
3. Pruning removes heights in order, first below H and then H itself.

  contrib/flat-shadow/localnet_history.py --nibid BIN --flat-import BIN \\
      --flat-backfill BIN --home NEW_DIR

Needs `cast` and the default localnet ports on 127.0.0.20, and
127.0.0.1:19190. An untouched copy of the node on
IAVL gives the expected answers.
"""
import argparse
import base64
import json
import os
import re
import shlex
import shutil
import signal
import socket
import subprocess
import sys
import time
import urllib.request

from localnet import OTHER, PORTS, REPO, WNIBI, Localnet, check, run

HOST = "127.0.0.20"  # other localnets use 127.0.0.1 and up
EVM_RPC = f"http://{HOST}:8545"
GRPC = "127.0.0.1:19190"  # the EVM server always dials gRPC on 127.0.0.1
BELOW = 10  # heights below H to compare
PRUNE_EVERY = 30  # blocks, long enough for the checks between two passes


def move_listeners(home):
    """Move every listener and the CLI's default node to HOST."""
    for name in ("app.toml", "config.toml"):
        path = f"{home}/config/{name}"
        with open(path) as f:
            text = f.read()
        text, moved = re.subn(r'^((?:[\w-]*addr|[\w-]*address) = "(?:tcp://)?)[^":/]*(:\d+")',
                              rf"\g<1>{HOST}\g<2>", text, flags=re.M)
        if not moved:
            sys.exit(f"FAIL no listener in {path}")
        if name == "app.toml":
            old = f'"{HOST}:9090"'
            if text.count(old) != 1:
                sys.exit(f"FAIL {path} does not set {old} once")
            text = text.replace(old, f'"{GRPC}"')
        with open(path, "w") as f:
            f.write(text)


class Node(Localnet):
    def create(self):
        """Let localnet.sh write the home, but not start the node on 127.0.0.1."""
        setup = self.home + "-setup.sh"
        with open(setup, "w") as f:
            f.write(f'#!/bin/sh\n[ "$1" = start ] || exec {shlex.quote(self.nibid)} "$@"\n')
        os.chmod(setup, 0o755)
        with open(self.log, "a") as log:
            subprocess.run(["bash", f"{REPO}/x/cli/localnet.sh"], check=True, timeout=120,
                           stdout=log, stderr=subprocess.STDOUT,
                           env={**os.environ, "NIBIRU_LOCALNET_HOME": self.home, "BINARY": setup})
        move_listeners(self.home)
        run(self.nibid, "config", "node", f"tcp://{HOST}:26657", "--home", self.home)

    def rpc(self, path):
        with urllib.request.urlopen(f"http://{HOST}:26657/{path}", timeout=5) as r:
            return json.load(r)["result"]

    def wait(self, height, limit=90):
        """Wait for height and for the EVM RPC server, which starts seconds later."""
        super().wait(height, limit)
        end = time.time() + limit
        while True:
            try:
                socket.create_connection((HOST, 8545), timeout=1).close()
                return
            except OSError:
                if time.time() > end or self.node.poll() is not None:
                    check(False, "the EVM RPC server starts")
            time.sleep(0.2)

    def start_node(self, *flags):
        self.flags = flags
        grpc_host, grpc_port = GRPC.split(":")
        for host, port in [(HOST, port) for port in PORTS] + [(grpc_host, int(grpc_port))]:
            with socket.socket() as s:
                s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
                try:
                    s.bind((host, port))
                except OSError:
                    sys.exit(f"{host}:{port} is in use")
        with open(self.log, "a") as log:
            self.node = subprocess.Popen(
                [self.nibid, "start", "--home", self.home, "--log_level", "error", *flags],
                stdout=log, stderr=subprocess.STDOUT)

    def kill_and_restart(self):
        top = self.height()
        self.stop(signal.SIGKILL)
        self.start_node(*self.flags)
        self.wait(top + 1)

    def receipt(self, tx_hash):
        """Wait for a receipt. `cast send` fails if the EVM index is behind the block."""
        body = json.dumps({"jsonrpc": "2.0", "id": 1, "method": "eth_getTransactionReceipt",
                           "params": [tx_hash]}).encode()
        request = urllib.request.Request(EVM_RPC, body, {"Content-Type": "application/json"})
        end = time.time() + 30
        while time.time() < end:
            with urllib.request.urlopen(request, timeout=5) as r:
                found = json.load(r).get("result")
            if found:
                return found
            time.sleep(0.2)
        check(False, f"receipt of {tx_hash} within 30 s")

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
                    "--block", str(height), "--rpc-url", EVM_RPC)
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
    nodes = [Node(nibid, home), Node(nibid, home + "-iavl")]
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


def stages(net, iavl, flat_import, flat_backfill):
    localnet_sh = f"{REPO}/x/cli/localnet.sh"
    with open(localnet_sh) as f:
        mnemonic = re.search(r'^MNEMONIC="(.*)"', f.read(), re.M)[1]
    key = run("cast", "wallet", "private-key", mnemonic, "m/44'/118'/0'/0/0")
    eth_addr = run("cast", "wallet", "address", "--private-key", key)

    print("== IAVL")
    net.create()
    net.start_node("--pruning", "nothing")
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
        sent = run("cast", "send", WNIBI, "deposit()", "--value", "1ether", "--private-key", key,
                   "--legacy", "--async", "--rpc-url", EVM_RPC)
        receipt = net.receipt(sent)
        height = int(receipt["blockNumber"], 16)
        check(receipt["status"] == "0x1", f"WNIBI deposit at height {height}")
        # A receipt can arrive before the commit; the next sender needs the new sequence.
        net.wait(height + 1)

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
    backfill = [flat_backfill, "-source", f"{net.home}/data", "-dest", f"{net.home}/data"]

    def nothing_left(when):
        last = run(*backfill, timeout=300).splitlines()[-1]
        check(": 0 records from 0 source reads" in last, f"backfill has nothing to do {when}")

    slow = subprocess.Popen([*backfill, "-max-io", "200"], stdout=subprocess.DEVNULL)
    time.sleep(1)
    check(slow.poll() is None, "backfill is still running when it gets SIGKILL")
    slow.kill()
    slow.wait()
    last = run(*backfill, timeout=300).splitlines()[-1]
    print(last)
    check(": 0 records" not in last, "backfill had work left after SIGKILL")
    nothing_left("the second time")
    net.start_node("--flat-store", "--pruning", "nothing")
    net.wait(H + 1)
    same(net, range(H - BELOW, H + 1))
    net.kill_and_restart()
    same(net, (H - BELOW, H - 1, H))
    # Only the flat store has these heights; the next part prunes up to them.
    second = H - 5 + PRUNE_EVERY  # the oldest height after the second pass
    kept = (second, second + 1)
    while net.height() <= kept[-1]:
        change()
    for h in kept:
        want[h] = net.answers(h, contract, eth_addr)

    print("== Pruning across H")
    # The first pass leaves H - 5 as the oldest height, the next one second.
    tip = net.height()
    net.stop()
    due = ((tip + 2) // PRUNE_EVERY + 1) * PRUNE_EVERY
    keep = due - (H - 5)
    net.start_node("--flat-store", "--pruning", "custom", "--pruning-keep-recent", str(keep),
                   "--pruning-interval", str(PRUNE_EVERY))
    for due, oldest in ((due, H - 5), (due + PRUNE_EVERY, second)):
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
    net.stop()
    nothing_left("after pruning")
    net.start_node(*net.flags)
    net.wait(due + 1)
    check(net.refused(kept[0] - 1), f"height {kept[0] - 1} is still refused after backfill")
    net.stop()


if __name__ == "__main__":
    main()
