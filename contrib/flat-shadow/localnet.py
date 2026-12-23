#!/usr/bin/env python3
"""Move a one-validator localnet from IAVL to the flat store and crash it.

Runs IAVL to height H with bank, staking, Wasm and EVM transactions, stops,
imports H, starts the same home with --flat-store, sends more transactions,
then kills the node with SIGKILL and restarts it several times. A failed check
is recorded and the run goes on; the exit code is nonzero if any failed. Needs
`cast` and the default localnet ports.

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
# Receives the bank sends. Not the account that `cast` spends from.
OTHER = "nibi1cr6tg4cjvux00pj6zjqkh6d0jzg7mksaywxyl3"


FAILED = []


class Failed(Exception):
    """A step that the rest of its caller cannot go on without."""


def check(ok, what):
    print("ok  " if ok else "FAIL", what, flush=True)
    if not ok:
        FAILED.append(what)
    return bool(ok)


def equal(got, want, what):
    """Compare values that were read. A missing one is a failure, not a match."""
    return check(got == want and not missing(got), f"{what}: {got}"
                 + ("" if got == want else f", expected {want}"))


def missing(value):
    if isinstance(value, (list, tuple)):
        return any(missing(v) for v in value)
    return value is None


def attempt(step, *args, **kwargs):
    """Run one step. If it breaks, record that and return None."""
    try:
        return step(*args, **kwargs)
    except (Failed, OSError, LookupError, ValueError, subprocess.TimeoutExpired) as e:
        check(False, f"{getattr(step, '__name__', 'step')}: {type(e).__name__}: {e}")


def finish():
    print(f"== {len(FAILED)} checks failed")
    for what in FAILED:
        print("FAIL", what)
    sys.exit(bool(FAILED))


def run(*args, timeout=60):
    p = subprocess.run(args, capture_output=True, text=True, timeout=timeout)
    if p.returncode:
        lines = (p.stderr or p.stdout).strip().splitlines()
        errors = [line for line in lines if "error" in line.lower()] or lines[-5:]
        raise Failed(f"{' '.join(args[:4])}: {' | '.join(errors)[:800]}")
    return p.stdout.strip()


class Localnet:
    """One node. signer is the key that sends its transactions."""

    def __init__(self, nibid, home, host="127.0.0.1", signer="validator"):
        self.nibid, self.home, self.host, self.signer = nibid, home, host, signer
        self.node, self.flags = None, []
        self.client = ["--home", home, "--node", f"tcp://{host}:26657"]
        self.log = home.rstrip("/") + ".log"

    def start(self, *args, env=None):
        for port in PORTS:
            with socket.socket() as s:
                s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
                try:
                    s.bind((self.host, port))
                except OSError:
                    sys.exit(f"{self.host}:{port} is in use")
        with open(self.log, "a") as log:
            self.node = subprocess.Popen(args, env={**os.environ, **(env or {})},
                                         stdout=log, stderr=subprocess.STDOUT)

    def start_node(self, *args):
        self.start(self.nibid, "start", "--home", self.home, "--pruning", "nothing",
                   "--log_level", "error", *self.flags, *args)

    def start_flat(self):
        self.start_node("--flat-store")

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
        with urllib.request.urlopen(f"http://{self.host}:26657/{path}", timeout=5) as r:
            return json.load(r)["result"]

    def height(self):
        return int(self.rpc("status")["sync_info"]["latest_block_height"])

    def wait(self, height, limit=90):
        """Wait for a block and for EVM JSON-RPC, which opens seconds later."""
        end = time.time() + limit
        while True:
            try:
                if self.height() >= height:
                    socket.create_connection((self.host, 8545), timeout=5).close()
                    return
            except (OSError, KeyError):
                pass  # A server is not up yet.
            if self.node.poll() is not None or time.time() > end:
                raise Failed(f"{self.host} did not reach height {height} with EVM RPC, see {self.log}")
            time.sleep(0.2)

    def app_hash(self, height):
        """App hash in the header of height: the state after height - 1."""
        return self.rpc(f"block?height={height}")["block"]["header"]["app_hash"]

    def query(self, *args):
        return json.loads(run(self.nibid, "q", *args, "--output", "json", *self.client))

    def tx(self, *args, fails=False):
        """Send and wait for the block. Returns its height, or None if the code is wrong."""
        sent = json.loads(run(
            self.nibid, "tx", *args, "--from", self.signer, *self.client,
            "--gas", "3000000", "--fees", "3000000unibi", "-y", "--output", "json"))
        what = " ".join(args[:2])
        if sent["code"]:
            check(False, f"{what} enters the mempool, raw_log: {sent['raw_log']}")
            return None
        end = time.time() + 30
        while time.time() < end:
            try:
                res = self.rpc(f"tx?hash=0x{sent['txhash']}")
            except (OSError, KeyError):
                time.sleep(0.2)
                continue
            code, log = res["tx_result"]["code"], res["tx_result"]["log"]
            ok = check((code != 0) == fails, f"{what} at height {res['height']}, code {code}"
                       + (f", raw_log: {log}" if code else ""))
            return int(res["height"]) if ok else None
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
        attempt(milestone, net, os.path.abspath(a.flat_import), a.kills)
    finally:
        if net.node is not None and net.node.poll() is None:
            net.node.kill()
            net.node.wait()
    finish()


def milestone(net, flat_import, kills):
    localnet_sh = f"{REPO}/x/cli/localnet.sh"
    with open(localnet_sh) as f:
        mnemonic = re.search(r'^MNEMONIC="(.*)"', f.read(), re.M)[1]
    key = run("cast", "wallet", "private-key", mnemonic, "m/44'/118'/0'/0/0")
    eth = ["--rpc-url", "http://127.0.0.1:8545"]

    def deposit():
        out = json.loads(run("cast", "send", WNIBI, "deposit()", "--value", "1ether",
                             "--private-key", key, "--legacy", "--json", *eth))
        ok = check(out["status"] == "0x1", f"WNIBI deposit at height {int(out['blockNumber'], 16)}")
        return out["transactionHash"] if ok else None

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
        return net.tx("staking", "delegate", val, "1000000unibi")

    def count():
        query = base64.b64encode(b'{"count":{}}').decode()
        data = net.query("wasm", "contract-state", "smart", contract, query, "--b64")["data"]
        return data["count"]

    def increment():
        return net.tx("wasm", "execute", contract, '{"increment":{}}')

    def instantiate():
        net.tx("wasm", "store", f"{REPO}/evm/precompile/test/hello_world_counter.wasm")
        code = net.query("wasm", "list-code")["code_infos"][-1]["code_id"]
        net.tx("wasm", "instantiate", code, '{"count":0}', "--label", "c", "--no-admin")
        return net.query("wasm", "list-contract-by-code", code)["contracts"][-1]

    def state():
        """What can be read; None marks a value that could not be."""
        return [attempt(read) for read in (net.balance, count, wnibi)]

    attempt(send)
    attempt(net.tx, "bank", "send", addr, OTHER, "9" * 30 + "unibi", fails=True)
    contract = attempt(instantiate) or "none"
    attempt(increment)
    attempt(delegate)
    iavl_tx = attempt(deposit)
    net.wait(net.height() + 2)
    before = state()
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
    equal(state(), before, "state at the switch is unchanged")
    equal(attempt(net.balance, H), before[0], "bank query at H")
    equal(attempt(wnibi, H), before[2], "eth_call at H")
    if iavl_tx:
        receipt = attempt(run, "cast", "receipt", iavl_tx, "--json", *eth)
        check(receipt and json.loads(receipt)["status"] == "0x1",
              "receipt of an EVM transaction from before H")

    for i in range(kills + 1):
        had = state()
        sent_at = attempt(send)
        done = (sent_at, attempt(increment), attempt(deposit))
        attempt(delegate)
        # Only a transaction that succeeded changes its value.
        want = [value + step if value is not None and ok else value
                for value, step, ok in zip(had, (7, 1, 10**18), done)]
        equal(state(), want, "bank, Wasm and EVM state")
        if sent_at:
            equal(attempt(net.balance, sent_at - 1), had[0], f"bank query at height {sent_at - 1}")
            equal(attempt(wnibi, sent_at - 1), had[2], f"eth_call at height {sent_at - 1}")
        if i == kills:
            break
        time.sleep(random.random() * 2)
        top = net.height()
        net.stop(signal.SIGKILL)
        net.start_flat()
        net.wait(top + 2)
        equal(state(), want, f"same state after kill {i + 1} at height {top}")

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
