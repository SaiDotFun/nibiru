#!/usr/bin/env python3
"""Move a one-validator localnet from IAVL to the flat store.

Runs IAVL to height H with bank, staking, Wasm and EVM transactions, stops,
imports H, starts the home with --flat-store and checks the state, before and
after more transactions and a restart. --crashes and --kills add crashes. A
failed check is recorded and the run goes on; the exit code is nonzero if any
failed. Needs `cast` and Linux, because the node listens on 127.0.0.10.

  contrib/flat-shadow/localnet.py --nibid BIN --flat-import BIN --home NEW_DIR
"""
import argparse
import base64
import json
import os
import random
import re
import shutil
import signal
import socket
import subprocess
import sys
import time
import urllib.request

REPO = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
HOST = "127.0.0.10"
P2P_PORT = 27656
PORTS = (P2P_PORT, 26657, 6060, 1317, 8545, 8546)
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
    except Exception as e:  # Also a mistake in this script: the run still goes on.
        check(False, f"{getattr(step, '__name__', 'step')}: {type(e).__name__}: {e}")


def finish():
    print(f"== {len(FAILED)} checks failed")
    for what in FAILED:
        print("FAIL", what)
    sys.exit(bool(FAILED))


def run(*args, timeout=60, env=None):
    p = subprocess.run(args, capture_output=True, text=True, timeout=timeout,
                       env={**os.environ, **(env or {})})
    if p.returncode:
        lines = (p.stderr or p.stdout).strip().splitlines()
        errors = [line for line in lines if "error" in line.lower()] or lines[-5:]
        raise Failed(f"{' '.join(args[:4])}: {' | '.join(errors)[:800]}")
    return p.stdout.strip()


def free(host, port, limit=120):
    """Wait until host:port can be used, or fail with the process that holds it."""
    end = time.time() + limit
    while True:
        with socket.socket() as s:
            s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
            try:
                return s.bind((host, port))
            except OSError:
                pass
        if time.time() > end:
            holder = run("ss", "-Hltnp", f"sport = :{port}")
            raise Failed(f"{host}:{port} is still in use after {limit} s: {holder}")
        time.sleep(1)


def grpc_port(host):
    """The EVM RPC server dials its node's gRPC on 127.0.0.1, whatever address is set
    (app/server/start.go). With one port for all it would read another node's state."""
    return 19090 + int(host.rsplit(".", 1)[1])


def edit(path, host, settings):
    """Move every listener to host and change settings, which must exist."""
    with open(path) as f:
        text = f.read()
    text, moved = re.subn(r'^((?:[\w-]*addr|[\w-]*address) = "(?:tcp://)?)[^":/]*(:\d+")',
                          rf"\g<1>{host}\g<2>", text, flags=re.M)
    if not moved:
        sys.exit(f"FAIL no listener in {path}")
    for key, value in settings.items():
        text, n = re.subn(rf"^{key} = .*$", f"{key} = {value}", text, flags=re.M)
        if n != 1:
            sys.exit(f"FAIL {n} lines set {key} in {path}")
    # Other localnets listen for peers on 0.0.0.0:26656, which takes every address.
    text = text.replace(f"{host}:26656", f"{host}:{P2P_PORT}")
    text = text.replace(f'"{host}:9090"', f'"127.0.0.1:{grpc_port(host)}"')
    with open(path, "w") as f:
        f.write(text)


class Localnet:
    """One node. signer is the key that sends its transactions."""

    def __init__(self, nibid, home, host=HOST, signer="validator"):
        self.nibid, self.home, self.host, self.signer = nibid, home, host, signer
        self.node, self.flags = None, []
        self.asker = None  # Binary that asks this node for its flat-status.
        self.flat = ["--flat-store"]  # What a start on the flat store needs.
        self.client = ["--home", home, "--node", f"tcp://{host}:26657"]
        self.log = home.rstrip("/") + ".log"

    def start(self, *args, env=None):
        for port in PORTS:
            free(self.host, port)
        free("127.0.0.1", grpc_port(self.host))
        self.log_start = os.path.getsize(self.log) if os.path.exists(self.log) else 0
        with open(self.log, "a") as log:
            self.node = subprocess.Popen(args, env={**os.environ, **(env or {})},
                                         stdout=log, stderr=subprocess.STDOUT)

    def start_node(self, *args, env=None):
        # The consensus log has the heights that BFT found at startup.
        self.start(self.nibid, "start", "--home", self.home, "--pruning", "nothing",
                   "--log_level", "consensus:info,flatshadow:info,flatswitch:info,server:info,*:error", *self.flags, *args, env=env)

    def start_flat(self, env=None):
        self.start_node(*self.flat, env=env)

    def output(self):
        """The log since the last start, without colors."""
        with open(self.log) as f:
            f.seek(self.log_start)
            return re.sub(r"\x1b\[[0-9;]*m", "", f.read())

    def recovered(self, what):
        """Check the heights at the last start and return (app, store, state).

        BFT replays blocks that the app lost, which hides the loss. It saves its
        state only after the app's Commit returned, so the app may not be behind it.
        """
        line = next((x for x in self.output().splitlines() if "ABCI Replay Blocks" in x), "")
        found = [re.search(rf'{name}Height\W+(\d+)', line) for name in ("app", "store", "state")]
        if not all(found):
            raise Failed(f"{what}: no replay heights in {self.log}")
        app, store, state = heights = tuple(int(m[1]) for m in found)
        check(app >= state, f"{what}: no lost commit, app {app}, store {store}, state {state}")
        return heights

    def app_info(self):
        """The height and app hash that the store itself reported at the last start."""
        line = next((x for x in self.output().splitlines() if "ABCI Handshake App Info" in x), "")
        height = re.search(r"\bheight\W+(\d+)", line)
        app_hash = re.search(r"\bhash\W+([0-9A-F]{64})", line)
        if not height or not app_hash:
            raise Failed(f"no app hash of the start in {self.log}")
        return int(height[1]), app_hash[1]

    def rollback(self, *flags):
        """Undo the last block. Returns the height and app hash that it reports."""
        out = run(self.nibid, "rollback", *flags, "--home", self.home)
        found = re.search(r"Rolled back .*to height (\d+) and hash (\w+)", out)
        if not found:
            raise Failed(f"rollback reports no height: {out[-200:]}")
        return int(found[1]), found[2].upper()

    def handles_signals(self, limit=60):
        """Wait until SIGINT stops the node cleanly. It installs its handler last, right
        after the WebSocket port opens, which is 5 s after 8545 opens."""
        end = time.time() + limit
        while self.node.poll() is None and time.time() < end:
            try:
                socket.create_connection((self.host, 8546), timeout=5).close()
                time.sleep(0.5)
                return
            except OSError:
                time.sleep(0.2)

    def stop(self, sig=signal.SIGINT):
        if sig != signal.SIGKILL:
            self.handles_signals()
        code = self.node.poll()
        if code is not None:
            check(False, f"{self.host} is still running before it is stopped, exit code {code}")
            return
        self.node.send_signal(sig)
        try:
            code = self.node.wait(30)
            want = -sig if sig == signal.SIGKILL else 0
            check(code == want, f"{self.host} stops on {signal.Signals(sig).name}, exit code {code}")
        except subprocess.TimeoutExpired:
            self.node.kill()
            self.node.wait()
            check(False, "the node stops within 30 s")

    def rpc(self, path):
        with urllib.request.urlopen(f"http://{self.host}:26657/{path}", timeout=5) as r:
            return json.load(r)["result"]

    def own_evm(self):
        """Check that EVM RPC here reads this node: the process listens on its own
        gRPC port and has dialed no other. Call it after an EVM read."""
        own, pid = grpc_port(self.host), f"pid={self.node.pid},"
        listens = pid in run("ss", "-Hltnp", f"sport = :{own}")
        dialed = set()
        for line in run("ss", "-Htnp", "state", "established").splitlines():
            peer = re.search(r"\s127\.0\.0\.1:(\d+)\s+users:", line)
            if pid in line and peer and (peer[1] == "9090" or 19090 <= int(peer[1]) < 19346):
                dialed.add(int(peer[1]))
        check(listens and dialed == {own},
              f"{self.host} answers EVM calls itself: gRPC port {own}, dialed {sorted(dialed)}")

    def height(self):
        return int(self.rpc("status")["sync_info"]["latest_block_height"])

    def wait(self, height, limit=300, evm=True):
        """Wait for a block and for EVM JSON-RPC, which opens seconds later."""
        end = time.time() + limit
        while True:
            try:
                if self.height() >= height:
                    if evm:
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


class Evm:
    """One contract's storage and code, and the nonce and balance of a new account.

    Reads use JSON-RPC directly; `cast` only signs. Receipts, logs and blocks come
    from the consensus databases, so they do not show that the flat store works.
    """

    SPENDERS = ("0x" + "11" * 20, "0x" + "22" * 20)
    ZERO = "0x" + "0" * 64
    # Constructor: slot 0 = 42. Runtime: return slot 0.
    TINY = "0x602a600055600b6011600039600b6000f360005460005260206000f3"

    def __init__(self, url, funder, key="0x" + "5a" * 32):
        self.url, self.funder, self.key = url, funder, key
        self.addr = run("cast", "wallet", "address", "--private-key", key).lower()
        self.contracts = []

    def call(self, method, *params, url=None):
        body = json.dumps({"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
        req = urllib.request.Request(url or self.url, body.encode(),
                                     {"Content-Type": "application/json"})
        with urllib.request.urlopen(req, timeout=10) as r:
            out = json.load(r)
        if out.get("error"):
            raise Failed(f"{method}: {out['error']}")
        return out["result"]

    def send(self, *args, key=None, value="0", fails=False, url=None):
        """Send one transaction and return its receipt. The gas limit is fixed,
        because an estimate would stop a transaction that is meant to fail. This polls,
        because cast gives up when it sees the block before its receipt."""
        tx = run("cast", "send", "--async", "--legacy", "--gas-limit", "3000000", "--value", value,
                 "--private-key", key or self.key, "--rpc-url", url or self.url, *args).split()[-1]
        end = time.time() + 30
        while time.time() < end:
            receipt = self.call("eth_getTransactionReceipt", tx, url=url)
            if receipt:
                what = "EVM " + " ".join(a[:20] for a in args[:2])
                check(receipt["status"] == ("0x0" if fails else "0x1"),
                      f"{what} at height {int(receipt['blockNumber'], 16)}"
                      + (" fails in its block" if fails else ""))
                return receipt
            time.sleep(0.2)
        raise Failed(f"EVM transaction {tx} is not in a block within 30 s")

    def create(self, code):
        address = self.send("--create", code)["contractAddress"]
        self.contracts.append(address)
        return address

    def fees(self, before, after, value, receipts):
        """Receipts show a gas price of 0 on either store (WalletZeroBaseFeeWei in
        evm/jsonrpc/tx_info.go), but gas costs 1 unibi."""
        equal({r["effectiveGasPrice"] for r in receipts}, {"0x0"}, "gas price in the receipts")
        gas = sum(int(r["gasUsed"], 16) for r in receipts)
        equal(int(before, 16) - int(after, 16) - value, gas * 10**12, f"EVM fees for {gas} gas")

    def prepare(self):
        """Before H: a contract, set slots, a slot set and cleared, a failure."""
        with open(f"{REPO}/evm/embeds/artifacts/contracts/WNIBI.sol/WNIBI.json") as f:
            code = json.load(f)["bytecode"]
        self.send(self.addr, key=self.funder, value="100ether")
        self.token = self.create(code)
        balance = run("cast", "index", "address", self.addr, "3")
        owner = run("cast", "index", "address", self.addr, "4")
        allowed = [run("cast", "index", "address", s, owner) for s in self.SPENDERS]
        self.slots = dict(zip(("name", "symbol", "decimals", "balance", "allowed 0", "allowed 1"),
                              ("0x0", "0x1", "0x2", balance, *allowed)))
        old = self.read()
        receipts = [
            self.send(self.token, "deposit()", value="5ether"),
            self.send(self.token, "approve(address,uint256)", self.SPENDERS[0], "7"),
            self.send(self.token, "approve(address,uint256)", self.SPENDERS[1], "7"),
            self.send(self.token, "approve(address,uint256)", self.SPENDERS[1], "0"),
            self.send(self.token, "withdraw(uint256)", "1000ether", fails=True),
        ]
        now = self.read()
        self.fees(old["wei"], now["wei"], 5 * 10**18, receipts)
        want = {"balance": 5 * 10**18, "allowed 0": 7, "allowed 1": 0}
        for name, value in want.items():
            check(int(now[name], 16) == value, f"EVM slot {name} is {value} on IAVL")

    def read(self, height="latest", url=None):
        at = height if isinstance(height, str) else hex(height)

        def get(method, *params):
            return self.call(method, *params, at, url=url)

        state = {name: get("eth_getStorageAt", self.token, slot)
                 for name, slot in self.slots.items()}
        for i, address in enumerate(self.contracts):
            state[f"code {i}"] = get("eth_getCode", address)
        for i, address in enumerate(self.contracts[1:], 1):
            state[f"slot 0 of {i}"] = get("eth_getStorageAt", address, "0x0")
        state["nonce"] = get("eth_getTransactionCount", self.addr)
        state["wei"] = get("eth_getBalance", self.addr)
        state["token wei"] = get("eth_getBalance", self.token)
        return state

    def same(self, got, want, what):
        """Compare two reads. An empty one or a contract without code fails."""
        if not got or not want:
            return check(False, f"{what}: EVM state is missing")
        bad = [name for name in sorted(got.keys() | want.keys())
               if got.get(name) != want.get(name)]
        empty = [n for n in got if n.startswith("code") and len(got[n]) <= 2]
        return check(not bad and not empty, f"{what}: {len(got)} EVM values" + "".join(
            f"; {n}: {str(got.get(n))[:70]}, expected {str(want.get(n))[:70]}" for n in bad)
            + (f"; no {', '.join(empty)}" if empty else ""))

    def step(self, i):
        """Change, clear and create state, fail once, and check each value.
        Return the state, which must survive a crash."""
        old = self.read()
        first = self.send(self.token, "deposit()", value="1ether")
        receipts = [
            first,
            # Odd rounds clear slot 0 and set slot 1; even rounds do the reverse.
            self.send(self.token, "approve(address,uint256)", self.SPENDERS[0], str(7 * (i % 2 == 0))),
            self.send(self.token, "approve(address,uint256)", self.SPENDERS[1], str(7 * (i % 2))),
            self.send(self.token, "withdraw(uint256)", "1000ether", fails=True),
            self.send("--create", self.TINY),
        ]
        self.contracts.append(receipts[-1]["contractAddress"])
        n = len(self.contracts) - 1

        def word(value):
            return f"0x{value:064x}"

        want = dict(old)
        want["balance"] = word(int(old["balance"], 16) + 10**18)
        want["allowed 0"], want["allowed 1"] = word(7 * (i % 2 == 0)), word(7 * (i % 2))
        want["nonce"] = hex(int(old["nonce"], 16) + len(receipts))
        want["token wei"] = hex(int(old["token wei"], 16) + 10**18)
        want[f"code {n}"], want[f"slot 0 of {n}"] = "0x" + self.TINY[-22:], word(42)
        now = self.read()
        self.fees(old["wei"], now["wei"], 10**18, receipts)
        want["wei"] = now["wei"]
        self.same(now, want, f"EVM round {i}")
        past = int(first["blockNumber"], 16) - 1
        self.contracts.pop()  # It did not exist yet.
        attempt(lambda: self.same(self.read(past), old, f"EVM state at height {past}"))
        self.contracts.append(receipts[-1]["contractAddress"])
        check(self.call("eth_getCode", self.contracts[-1], hex(past)) == "0x",
              f"contract {n} has no code at height {past}")
        return now

    def refuses(self, what, method, *params):
        """The store cannot answer this, so an answer would be made up."""
        try:
            answer = self.call(method, *params)
        except Failed as e:
            return check(True, f"{what} is refused: {str(e)[:120]}")
        return check(False, f"{what} is answered: {str(answer)[:120]}")


def main():
    ap = argparse.ArgumentParser(description=__doc__,
                                 formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--nibid", required=True)
    ap.add_argument("--flat-import", required=True)
    ap.add_argument("--home", required=True, help="new directory for the node")
    ap.add_argument("--kills", type=int, default=0, help="times to SIGKILL the node")
    ap.add_argument("--crashes", type=int, default=0, help="crash points to try after H, 13 for all")
    a = ap.parse_args()
    if os.path.exists(a.home):
        sys.exit(f"{a.home} exists")
    net = Localnet(os.path.abspath(a.nibid), os.path.abspath(a.home))
    try:
        attempt(milestone, net, os.path.abspath(a.flat_import), a.kills, a.crashes)
    finally:
        if net.node is not None and net.node.poll() is None:
            net.node.kill()
            net.node.wait()
    finish()


def setup(net, localnet_sh):
    """Let localnet.sh write the home, but not start the node on 127.0.0.1."""
    binary = f"{net.home}.setup"
    with open(binary, "w") as f:
        f.write(f'#!/bin/sh\n[ "$1" = start ] && exit 0\nexec "{net.nibid}" "$@"\n')
    os.chmod(binary, 0o755)
    run("bash", localnet_sh, env={"NIBIRU_LOCALNET_HOME": net.home, "BINARY": binary})
    edit(f"{net.home}/config/config.toml", net.host, {})
    edit(f"{net.home}/config/app.toml", net.host, {})


def crash_sweep(net, H, iavl_hash, read, before, crashes):
    """Crash copies of the imported home at each fail point from block H+1 on.

    bft/libs/fail exits the process at the nth point it passes. The sweep must
    hit both sides of the app's Commit, or it tested nothing.
    """
    seen, finished = [], None
    for n in range(crashes):
        what = f"crash point {n}"
        copy = Localnet(net.nibid, f"{net.home}-crash{n}")
        shutil.copytree(net.home, copy.home)
        try:
            copy.start_flat(env={"FAIL_TEST_INDEX": str(n)})
            try:
                copy.node.wait(60)
            except subprocess.TimeoutExpired:
                check(False, f"{what} is reached within 60 s")
                continue
            if not check(f"*** fail-test {n} ***" in copy.output(), f"{what} ends the node"):
                continue
            copy.start_flat()
            copy.wait(H + 3, evm=False)
            seen.append(copy.recovered(what))
            if finished is None and seen[-1] == (H + 1,) * 3:
                finished = n
            check(copy.app_hash(H + 1) == iavl_hash, f"{what}: header H+1 carries the IAVL hash")
            equal(read(copy), before, f"{what}: state")
            copy.stop(signal.SIGKILL)  # Thrown away, so no clean stop is needed.
        except (Failed, OSError, LookupError, ValueError) as e:
            check(False, f"{what}: {e}")
        finally:
            if copy.node is not None and copy.node.poll() is None:
                copy.node.kill()
                copy.node.wait()
    check(any(app == H and store == H + 1 for app, store, _ in seen),
          "a crash hit block H+1 before the app's commit")
    check(any(app == H + 1 and state == H for app, _, state in seen),
          "a crash hit block H+1 after the app's commit")
    if check(finished is not None, "a crash hit the end of block H+1"):
        attempt(rollback_to_import, net, H, iavl_hash, finished)


def rollback_to_import(net, H, iavl_hash, crash):
    """Roll a node that finished H+1 back to H, the last IAVL block and no further."""
    copy = Localnet(net.nibid, f"{net.home}-rollback")
    shutil.copytree(net.home, copy.home)
    try:
        copy.start_flat(env={"FAIL_TEST_INDEX": str(crash)})
        copy.node.wait(60)
        # Without --hard the block stays, and a second rollback is a no-op that passes.
        equal(copy.rollback("--hard"), (H, iavl_hash), "rollback from H+1 to H")
        try:
            check(False, f"a second rollback is refused, not {copy.rollback('--hard')}")
        except Failed as e:
            check("nothing was rolled back in consensus" in str(e),
                  f"a second rollback is refused: {str(e)[-200:]}")
        # A validator never signs a height twice. This one has no peers with block H+1.
        with open(f"{copy.home}/data/priv_validator_state.json", "w") as f:
            json.dump({"height": "0", "round": 0, "step": 0}, f)
        copy.start_flat()
        copy.wait(H + 3, evm=False)
        equal(copy.recovered("after the rollbacks"), (H, H, H), "both rollbacks left all heights at H")
        equal(copy.app_info(), (H, iavl_hash), "the store starts with the IAVL hash of H")
        check(copy.app_hash(H + 1) == iavl_hash, "the new header H+1 carries the IAVL hash")
    finally:
        if copy.node is not None and copy.node.poll() is None:
            copy.node.kill()
            copy.node.wait()


def milestone(net, flat_import, kills, crashes):
    localnet_sh = f"{REPO}/x/cli/localnet.sh"
    with open(localnet_sh) as f:
        mnemonic = re.search(r'^MNEMONIC="(.*)"', f.read(), re.M)[1]
    key = run("cast", "wallet", "private-key", mnemonic, "m/44'/118'/0'/0/0")
    eth = ["--rpc-url", f"http://{net.host}:8545"]

    def deposit():
        out = evm.send(WNIBI, "deposit()", key=key, value="1ether")
        return out["transactionHash"] if out["status"] == "0x1" else None

    def wnibi(block="latest"):
        out = run("cast", "call", WNIBI, "balanceOf(address)(uint256)", eth_addr,
                  "--block", str(block), *eth)
        return int(out.split()[0])

    print("== IAVL")
    setup(net, localnet_sh)
    net.start_node()
    net.wait(2)
    eth_addr = run("cast", "wallet", "address", "--private-key", key)
    addr = run(net.nibid, "keys", "show", "validator", "-a", "--home", net.home)
    val = run(net.nibid, "keys", "show", "validator", "--bech", "val", "-a", "--home", net.home)

    def send(**kw):
        return net.tx("bank", "send", addr, OTHER, "7unibi", **kw)

    def delegate():
        return net.tx("staking", "delegate", val, "1000000unibi")

    def count(node=net):
        query = base64.b64encode(b'{"count":{}}').decode()
        data = node.query("wasm", "contract-state", "smart", contract, query, "--b64")["data"]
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

    evm = Evm(eth[1], key)
    attempt(evm.prepare)
    iavl_tx = attempt(deposit)
    attempt(wnibi)
    attempt(net.own_evm)
    if FAILED:
        raise Failed("EVM calls fail on IAVL, so the rest would prove nothing")
    attempt(send)
    attempt(net.tx, "bank", "send", addr, OTHER, "9" * 30 + "unibi", fails=True)
    contract = attempt(instantiate) or "none"
    attempt(increment)
    attempt(delegate)
    net.wait(net.height() + 2)
    before = state()
    evm_before = attempt(evm.read)
    net.stop()

    print("== Import")
    source = [flat_import, "-source", f"{net.home}/data", "-dest"]
    out = run(*source, f"{net.home}/data", timeout=300)
    H = int(re.search(r"^height +(\d+)", out, re.M)[1])
    iavl_hash = re.search(r"^IAVL app hash +(\w+)", out, re.M)[1]
    flat_hash = re.search(r"^flat app hash +(\w+)", out, re.M)[1]
    print(f"H = {H}, IAVL {iavl_hash}, flat {flat_hash}")

    if crashes:
        print("== Block H+1 on Copies")
        crash_sweep(net, H, iavl_hash, lambda node: [node.balance(), count(node)], before[:2], crashes)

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
    attempt(net.recovered, "first flat start")
    equal(state(), before, "state at the switch is unchanged")
    attempt(net.tx, "bank", "send", addr, OTHER, "9" * 30 + "unibi", fails=True)
    equal(attempt(net.balance, H), before[0], "bank query at H")
    equal(attempt(wnibi, H), before[2], "eth_call at H")
    evm.same(attempt(evm.read), evm_before, "EVM state after the switch")
    attempt(net.own_evm)
    evm.same(attempt(evm.read, H), evm_before, "EVM state at H")
    if evm_before:
        attempt(evm.refuses, "storage at H-1", "eth_getStorageAt", evm.token,
                evm.slots["balance"], hex(H - 1))
        attempt(evm.refuses, "a storage proof", "eth_getProof", evm.token, ["0x0"], hex(H + 1))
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
        evm_now = attempt(evm.step, i + 1) if evm_before else None
        if i == kills:
            break
        time.sleep(random.random() * 2)
        top = net.height()
        net.stop(signal.SIGKILL)
        net.start_flat()
        net.wait(top + 2)
        attempt(net.recovered, f"kill {i + 1}")
        equal(state(), want, f"same state after kill {i + 1} at height {top}")
        evm.same(attempt(evm.read), evm_now, f"after kill {i + 1}")

    net.stop()
    net.start_flat()
    net.wait(H + 1)
    top = net.height()
    net.wait(top + 1)
    attempt(net.recovered, "clean stop")
    equal(state(), want, "same state after a clean stop")
    evm.same(attempt(evm.read), evm_now, "after a clean stop")
    net.stop()
    # A new import takes the latest height in application.db.
    out = run(*source, f"{net.home}/second-import", timeout=300)
    check(re.search(rf"^height +{H}$", out, re.M) and iavl_hash in out,
          "application.db is still at H, so only the flat store committed blocks")


if __name__ == "__main__":
    main()
