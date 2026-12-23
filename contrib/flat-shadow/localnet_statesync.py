#!/usr/bin/env python3
"""Join a flat localnet with a second node by state sync.

Node A runs IAVL to height H, imports H, goes on with --flat-store and takes
snapshots. Node B starts empty. It gets SIGKILL twice while it restores, once
while it stages the records and once while it stores the Wasm codes, and must
then sync from the start. Both nodes must return the same app hashes and the
same bank, Wasm and EVM state, also after B is killed while it follows. A failed
check is recorded and the run goes on; the exit code is nonzero if any failed.

A listens on 127.0.0.30 and B on 127.0.0.31, which needs Linux. The p2p port is
not the default one, because localnet.sh listens there on every address.

  contrib/flat-shadow/localnet_statesync.py --nibid BIN --flat-import BIN --home NEW_DIR
"""
import argparse
import base64
import glob
import json
import os
import re
import shutil
import signal
import socket
import time

import localnet
from localnet import OTHER, REPO, WNIBI, Failed, Localnet, attempt, check, finish, run
from localnet4 import CHAIN_ID, block_id, edit, imported, returned

A_HOST, B_HOST = "127.0.0.30", "127.0.0.31"
P2P_PORT = 36656
# The node dials its own gRPC server at 127.0.0.1, whatever its address is. On a
# shared port, node B would answer EVM calls from A's state.
GRPC_PORTS = {A_HOST: 19130, B_HOST: 19131}
LOG = ["--log_level", "info", "--log_format", "json"]  # logged() reads it.
TRIES = 5  # per kill: a small state restores in milliseconds


def logged(net, message):
    """Heights of every log line with message, oldest first. The log is JSON."""
    heights = []
    with open(net.log) as f:
        for line in f:
            if message in line:
                try:
                    entry = json.loads(line)
                except ValueError:
                    continue  # The node is still writing it, or a library printed it.
                if message in (entry.get("message"), entry.get("msg")):
                    heights.append(entry.get("height"))
    return heights


def wait_for(ready, what, limit=90):
    end = time.time() + limit
    while time.time() < end:
        value = ready()
        if value:
            return value
        time.sleep(0.2)
    raise Failed(f"no {what} within {limit} s")


def wait_evm(net):
    """JSON-RPC opens some seconds after the RPC server."""
    def is_open():
        with socket.socket() as s:
            return s.connect_ex((net.host, 8545)) == 0
    wait_for(is_open, f"JSON-RPC on {net.host}")


def codes(net):
    return len(glob.glob(f"{net.home}/data/wasm/state/wasm/*"))


def replace(path, old, new):
    with open(path) as f:
        text = f.read()
    if text.count(old) != 1:
        raise Failed(f"{text.count(old)} lines have {old} in {path}")
    with open(path, "w") as f:
        f.write(text.replace(old, new))


def listen(net, settings):
    """Move every listener of net to its own address, or to its own port."""
    config, app = f"{net.home}/config/config.toml", f"{net.home}/config/app.toml"
    edit(config, net.host, {"allow_duplicate_ip": "true", "addr_book_strict": "false", **settings})
    edit(app, net.host, {})
    replace(config, f'laddr = "tcp://{net.host}:26656"', f'laddr = "tcp://{net.host}:{P2P_PORT}"')
    replace(app, f'address = "{net.host}:9090"', f'address = "127.0.0.1:{GRPC_PORTS[net.host]}"')


def create(net, localnet_sh):
    """Let localnet.sh write the home, with a binary that does not start it."""
    binary = f"{net.home}-init"
    with open(binary, "w") as f:
        f.write(f'#!/bin/sh\n[ "$1" = start ] || exec "{net.nibid}" "$@"\n')
    os.chmod(binary, 0o755)
    env = ["env", f"NIBIRU_LOCALNET_HOME={net.home}", f"BINARY={binary}"]
    run(*env, "bash", localnet_sh, timeout=120)
    listen(net, {})


def join(nodes, home, trusted):
    """Write an empty home that state syncs from node a and trusts one header."""
    a, b = nodes[0], Localnet(nodes[0].nibid, home, B_HOST)
    nodes.append(b)
    b.flags = ["--json-rpc.enable", *LOG]
    # A validator key of its own: with A's key both nodes would sign.
    run(b.nibid, "init", "b", "--chain-id", CHAIN_ID, "--home", home)
    shutil.copy(f"{a.home}/config/genesis.json", f"{home}/config")
    peer = run(a.nibid, "tendermint", "show-node-id", "--home", a.home)
    rpc = f"http://{a.host}:26657"
    listen(b, {
        "persistent_peers": f'"{peer}@{a.host}:{P2P_PORT}"',
        "enable": "true",  # [statesync] has the only key of this name.
        "rpc_servers": f'"{rpc},{rpc}"',
        "trust_height": trusted,
        "trust_hash": f'"{block_id(a, trusted)}"',
        "discovery_time": '"5s"',
    })
    return b


def killed_in(b, halfway):
    """Start b and send SIGKILL once halfway. False if the restore was faster."""
    b.start_flat()
    end = time.time() + 90
    while not halfway():
        if b.node.poll() is not None or time.time() > end:
            raise Failed(f"b started no restore, see {b.log}")
        if codes(b) and logged(b, "Snapshot restored"):
            break
        time.sleep(0.0002)
    b.stop(signal.SIGKILL)
    return halfway() and not logged(b, "Snapshot restored")


def interrupted(nodes, out, trusted):
    """A home whose restore was killed in both phases."""
    a, b, homes = nodes[0], None, 0
    phases = [
        ("stages the records", lambda: os.path.isdir(f"{b.home}/data/snapshots/restore")),
        # State is installed by now, and the marker for an unfinished one is set.
        ("stores the Wasm codes", lambda: 0 < codes(b) < codes(a)),
    ]
    for what, halfway in phases:
        for _ in range(TRIES):
            if b is None:
                homes += 1
                b = join(nodes, f"{out}/b{homes}", trusted)
            if killed_in(b, halfway):
                check(True, f"b is killed while it {what}, {codes(b)} of {codes(a)} codes stored")
                break
            b = None
        else:
            check(False, f"b is killed while it {what}, in {TRIES} tries")
    return b or join(nodes, f"{out}/b{homes + 1}", trusted)


def milestone(nodes, flat_import, out):
    a = nodes[0]
    localnet_sh = f"{REPO}/x/cli/localnet.sh"
    with open(localnet_sh) as f:
        mnemonic = re.search(r'^MNEMONIC="(.*)"', f.read(), re.M)[1]
    key = run("cast", "wallet", "private-key", mnemonic, "m/44'/118'/0'/0/0")
    eth_addr = run("cast", "wallet", "address", "--private-key", key)

    print("== IAVL")
    create(a, localnet_sh)
    a.start_node()
    a.wait(2)
    wait_evm(a)
    addr = run(a.nibid, "keys", "show", "validator", "-a", "--home", a.home)

    def change():
        """Change bank, Wasm and EVM state. Returns the last height."""
        a.tx("bank", "send", addr, OTHER, "7unibi")
        a.tx("wasm", "execute", contract, '{"increment":{}}')
        sent = json.loads(run("cast", "send", WNIBI, "deposit()", "--value", "1ether",
                              "--private-key", key, "--legacy", "--json",
                              "--rpc-url", f"http://{a.host}:8545"))
        height = int(sent["blockNumber"], 16)
        check(sent["status"] == "0x1", f"WNIBI deposit at height {height}")
        return height

    def state(net, height):
        query = base64.b64encode(b'{"count":{}}').decode()
        count = net.query("wasm", "contract-state", "smart", contract, query, "--b64",
                          "--height", str(height))["data"]["count"]
        wnibi = run("cast", "call", WNIBI, "balanceOf(address)(uint256)", eth_addr,
                    "--block", str(height), "--rpc-url", f"http://{net.host}:8545")
        return net.balance(height), count, int(wnibi.split()[0])

    def agree(b, first, height, want):
        """B's own app returned A's hash for first to height, and has A's state."""
        b.wait(height + 1)
        a.wait(height + 1)
        wrong = [h for h in range(first, height + 1) if returned(a, h) != returned(b, h)]
        check(not wrong, f"same app hash returned for heights {first} to {height}"
              + (f", except {wrong}" if wrong else ""))
        check(block_id(a, height + 1) == block_id(b, height + 1), f"same block {height + 1}")
        wait_evm(b)
        got = attempt(state, a, height), attempt(state, b, height)
        check(got == (want, want), f"bank, Wasm and EVM state at {height}: {got}, expected {want}")

    for name in ("hello_world_counter", "counter"):  # Two, so that a kill can fall between them.
        a.tx("wasm", "store", f"{REPO}/evm/precompile/test/{name}.wasm")
    code = a.query("wasm", "list-code")["code_infos"][-2]["code_id"]
    a.tx("wasm", "instantiate", code, '{"count":0}', "--label", "c", "--no-admin")
    contract = a.query("wasm", "list-contract-by-code", code)["contracts"][-1]
    a.wait(a.height() + 1)
    base = state(a, a.height())

    def after(changes):
        return base[0] + 7 * changes, base[1] + changes, base[2] + changes * 10**18

    a.wait(change() + 1)
    a.stop()

    print("== Import")
    H, iavl_hash, _ = imported(flat_import, a)

    print(f"== Flat, H = {H}")
    # Keep every snapshot, so that none goes away while B fetches it.
    a.flags = ["--state-sync.snapshot-interval", "5", "--state-sync.snapshot-keep-recent", "0",
               *LOG]
    a.start_flat()
    a.wait(H + 2)
    check(a.app_hash(H + 1) == iavl_hash, "header H+1 carries the IAVL hash of H")
    wait_evm(a)
    changed = change()

    def snapshot():
        return [h for h in logged(a, "completed state snapshot") if h >= changed]
    a.wait(wait_for(snapshot, f"snapshot from height {changed} on")[0] + 3)
    taken = logged(a, "completed state snapshot")
    check(min(taken) > H, f"snapshots only above H: {taken}")

    print("== Join")
    b = interrupted(nodes, out, H + 1)
    b.start_flat()
    wait_for(lambda: b.node.poll() is not None or logged(b, "Snapshot restored"),
             "restored snapshot")
    restored = logged(b, "Snapshot restored")
    if not check(len(restored) == 1 and restored[0] > H, f"b restored one snapshot: {restored}"):
        raise Failed(f"b did not join, see {b.log}")
    check(logged(b, "discarded an unfinished snapshot restore"), "b discarded the half-restored state")
    S = restored[0]
    check(codes(b) == codes(a), f"b has all {codes(a)} Wasm codes")
    b.wait(S + 1)
    first = int(b.rpc("status")["sync_info"]["earliest_block_height"])
    check(first == S + 1, f"b's first block is {first}, right after the snapshot")
    agree(b, S + 1, max(S + 1, a.height()), after(2))
    agree(b, S + 1, change(), after(3))

    print("== Kill")
    b.stop(signal.SIGKILL)
    height = change()
    b.start_flat()
    agree(b, S + 1, height, after(4))
    check(logged(b, "Snapshot restored") == [S], "b caught up without another state sync")
    for net in (b, a):
        net.stop()


def main():
    ap = argparse.ArgumentParser(description=__doc__,
                                 formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--nibid", required=True)
    ap.add_argument("--flat-import", required=True)
    ap.add_argument("--home", required=True, help="new directory for the nodes")
    args = ap.parse_args()
    localnet.PORTS = [P2P_PORT if port == 26656 else port for port in localnet.PORTS]
    out = os.path.abspath(args.home)
    os.makedirs(out)
    nodes = [Localnet(os.path.abspath(args.nibid), f"{out}/a", A_HOST)]
    try:
        attempt(milestone, nodes, os.path.abspath(args.flat_import), out)
    finally:
        for net in nodes:
            if net.node is not None and net.node.poll() is None:
                net.node.kill()
                net.node.wait()
    finish()


if __name__ == "__main__":
    main()
