#!/usr/bin/env python3
"""Move a one-validator localnet from IAVL to the flat store and crash it.

Runs IAVL to height H with bank, staking, Wasm and EVM transactions, stops,
imports H, starts the same home with --flat-store, sends more transactions,
then kills the node with SIGKILL and restarts it several times. Exits nonzero
at the first check that fails. Needs `cast` and the default localnet ports.

  contrib/flat-shadow/localnet.py --nibid BIN --flat-import BIN --home NEW_DIR
"""
import argparse
import base64
import json
import os
import random
import re
import signal
import socket
import subprocess
import sys
import time
import urllib.request

REPO = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
PORTS = (26656, 26657, 6060, 1317, 9090, 8545, 8546)
WNIBI = "0x0CaCF669f8446BeCA826913a3c6B96aCD4b02a97"
OTHER = "nibi1cr6tg4cjvux00pj6zjqkh6d0jzg7mksaywxyl3"


def check(ok, what):
    print("ok  " if ok else "FAIL", what, flush=True)
    if not ok:
        sys.exit(1)


def run(*args, timeout=60):
    p = subprocess.run(args, capture_output=True, text=True, timeout=timeout)
    if p.returncode:
        sys.exit(f"FAIL {' '.join(args[:4])}: {(p.stderr or p.stdout).strip()[-800:]}")
    return p.stdout.strip()


class Localnet:
    def __init__(self, nibid, home):
        self.nibid, self.home, self.node = nibid, home, None
        self.log = home.rstrip("/") + ".log"

    def start(self, *args, env=None):
        for port in PORTS:
            with socket.socket() as s:
                s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
                try:
                    s.bind(("127.0.0.1", port))
                except OSError:
                    sys.exit(f"port {port} is in use")
        with open(self.log, "a") as log:
            self.node = subprocess.Popen(args, env={**os.environ, **(env or {})},
                                         stdout=log, stderr=subprocess.STDOUT)

    def start_flat(self):
        self.start(self.nibid, "start", "--home", self.home, "--pruning", "nothing",
                   "--log_level", "error", "--flat-store")

    def stop(self, sig=signal.SIGINT):
        if self.node is None or self.node.poll() is not None:
            return
        self.node.send_signal(sig)
        try:
            self.node.wait(30)
        except subprocess.TimeoutExpired:
            self.node.kill()
            self.node.wait()
            check(False, "the node stops within 30 s")

    def rpc(self, path):
        with urllib.request.urlopen(f"http://127.0.0.1:26657/{path}", timeout=5) as r:
            return json.load(r)["result"]

    def height(self):
        return int(self.rpc("status")["sync_info"]["latest_block_height"])

    def wait(self, height, limit=90):
        end = time.time() + limit
        while True:
            try:
                if self.height() >= height:
                    return
            except (OSError, KeyError):
                pass  # The RPC server is not up yet.
            if self.node.poll() is not None or time.time() > end:
                sys.exit(f"FAIL the node did not reach height {height}, see {self.log}")
            time.sleep(0.2)

    def app_hash(self, height):
        """App hash in the header of height: the state after height - 1."""
        return self.rpc(f"block?height={height}")["block"]["header"]["app_hash"]

    def query(self, *args):
        return json.loads(run(self.nibid, "q", *args, "--output", "json", "--home", self.home))

    def tx(self, *args, fails=False):
        """Send, wait for the block, and return (height, hash)."""
        sent = json.loads(run(
            self.nibid, "tx", *args, "--from", "validator", "--home", self.home,
            "--gas", "3000000", "--fees", "3000000unibi", "-y", "--output", "json"))
        what = " ".join(args[:2])
        if sent["code"]:
            check(False, f"{what} enters the mempool: {sent['raw_log']}")
        end = time.time() + 30
        while time.time() < end:
            try:
                res = self.rpc(f"tx?hash=0x{sent['txhash']}")
            except (OSError, KeyError):
                time.sleep(0.2)
                continue
            code = res["tx_result"]["code"]
            check((code != 0) == fails, f"{what} at height {res['height']}, code {code}")
            return int(res["height"]), sent["txhash"]
        check(False, f"{what} is in a block within 30 s")

    def balance(self, height=0):
        coins = self.query("bank", "balances", OTHER, "--height", str(height))["balances"]
        return sum(int(c["amount"]) for c in coins if c["denom"] == "unibi")


def main():
    ap = argparse.ArgumentParser(description=__doc__,
                                 formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--nibid", required=True)
    ap.add_argument("--flat-import", required=True)
    ap.add_argument("--home", required=True, help="new directory for the node")
    ap.add_argument("--kills", type=int, default=5)
    a = ap.parse_args()
    if os.path.exists(a.home):
        sys.exit(f"{a.home} exists")
    net = Localnet(os.path.abspath(a.nibid), os.path.abspath(a.home))
    try:
        milestone(net, os.path.abspath(a.flat_import), a.kills)
    finally:
        if net.node is not None and net.node.poll() is None:
            net.node.kill()
            net.node.wait()


def milestone(net, flat_import, kills):
    localnet_sh = f"{REPO}/x/cli/localnet.sh"
    with open(localnet_sh) as f:
        mnemonic = re.search(r'^MNEMONIC="(.*)"', f.read(), re.M)[1]
    key = run("cast", "wallet", "private-key", mnemonic, "m/44'/118'/0'/0/0")
    eth = ["--rpc-url", "http://127.0.0.1:8545"]

    def deposit():
        out = json.loads(run("cast", "send", WNIBI, "deposit()", "--value", "1ether",
                             "--private-key", key, "--legacy", "--json", *eth))
        check(out["status"] == "0x1", f"WNIBI deposit at height {int(out['blockNumber'], 16)}")
        return out["transactionHash"]

    def wnibi(block="latest"):
        out = run("cast", "call", WNIBI, "balanceOf(address)(uint256)", eth_addr,
                  "--block", str(block), *eth)
        return int(out.split()[0])

    print("== IAVL")
    net.start("bash", localnet_sh, "--log-level", "error",
              env={"NIBIRU_LOCALNET_HOME": net.home, "BINARY": net.nibid})
    net.wait(2)
    eth_addr = run("cast", "wallet", "address", "--private-key", key)
    addr = run(net.nibid, "keys", "show", "validator", "-a", "--home", net.home)
    val = run(net.nibid, "keys", "show", "validator", "--bech", "val", "-a", "--home", net.home)

    def send(**kw):
        return net.tx("bank", "send", addr, OTHER, "7unibi", **kw)

    def delegate():
        net.tx("staking", "delegate", val, "1000000unibi")

    def count():
        query = base64.b64encode(b'{"count":{}}').decode()
        return net.query("wasm", "contract-state", "smart", contract, query, "--b64")["data"]

    def increment():
        net.tx("wasm", "execute", contract, '{"increment":{}}')

    send()
    net.tx("bank", "send", addr, OTHER, "9" * 30 + "unibi", fails=True)
    net.tx("wasm", "store", f"{REPO}/evm/precompile/test/counter.wasm")
    code = net.query("wasm", "list-code")["code_infos"][-1]["code_id"]
    net.tx("wasm", "instantiate", code, '{"count":0}', "--label", "c", "--no-admin")
    contract = net.query("wasm", "list-contract-by-code", code)["contracts"][0]
    increment()
    delegate()
    iavl_tx = deposit()
    net.wait(net.height() + 2)
    before = (net.balance(), count(), wnibi())
    net.stop()

    print("== Import")
    source = [flat_import, "-source", f"{net.home}/data", "-dest"]
    out = run(*source, f"{net.home}/data", timeout=300)
    H = int(re.search(r"^height +(\d+)", out, re.M)[1])
    iavl_hash = re.search(r"^IAVL app hash +(\w+)", out, re.M)[1]
    flat_hash = re.search(r"^flat app hash +(\w+)", out, re.M)[1]
    print(f"H = {H}, IAVL {iavl_hash}, flat {flat_hash}")

    print("== Flat")
    net.start_flat()
    net.wait(H + 3)
    check(net.app_hash(H + 1) == iavl_hash, "header H+1 carries the IAVL hash of H")
    # Only the flat store is open, so the hash the app returned for H+1 is its.
    results = net.rpc(f"block_results?height={H + 1}")
    returned = base64.b64decode(results["app_hash"]).hex().upper()
    carried = net.app_hash(H + 2)
    print(f"header H+1 {net.app_hash(H + 1)}\nheader H+2 {carried}")
    check(carried == returned, "header H+2 carries the hash the flat store returned for H+1")
    check(carried not in (iavl_hash, flat_hash), "that hash is new")
    check((net.balance(), count(), wnibi()) == before, "state at the switch is unchanged")
    check(net.balance(H) == before[0], "bank query at H")
    check(wnibi(H) == before[2], "eth_call at H")
    receipt = json.loads(run("cast", "receipt", iavl_tx, "--json", *eth))
    check(receipt["status"] == "0x1", "receipt of an EVM transaction from before H")

    for i in range(kills + 1):
        had = (net.balance(), count(), wnibi())
        sent_at, _ = send()
        increment()
        delegate()
        deposit()
        want = (had[0] + 7, had[1] + 1, had[2] + 10**18)
        check((net.balance(), count(), wnibi()) == want, "bank, Wasm and EVM state after the transactions")
        check(net.balance(sent_at - 1) == had[0], f"bank query at height {sent_at - 1}")
        if i == kills:
            break
        time.sleep(random.random() * 2)
        top = net.height()
        net.stop(signal.SIGKILL)
        net.start_flat()
        net.wait(top + 2)
        check((net.balance(), count(), wnibi()) == want, f"same state after kill {i + 1} at height {top}")

    net.stop()
    net.start_flat()
    net.wait(H + 1)
    top = net.height()
    net.wait(top + 1)
    check(True, f"clean stop and restart, height {net.height()}")
    net.stop()
    # A new import takes the latest height in application.db.
    out = run(*source, f"{net.home}/second-import", timeout=300)
    check(re.search(rf"^height +{H}$", out, re.M) and iavl_hash in out,
          "application.db is still at H, so only the flat store committed blocks")


if __name__ == "__main__":
    main()
