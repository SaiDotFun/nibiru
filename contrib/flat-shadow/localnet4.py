#!/usr/bin/env python3
"""Move a four-validator localnet from IAVL to the flat store.

Runs IAVL with bank, staking, Wasm and EVM transactions, halts every node at
the same height H, imports H separately on each node, then starts all four with
--flat-store. The nodes must agree on every hash from H+1 on and keep producing
blocks with all four signatures. Then one node gets SIGKILL and must catch up.
A failed check is recorded and the run goes on; the exit code is nonzero if any
failed.

Node i listens on 127.0.0.(i+1) with the default ports, which needs Linux.

  contrib/flat-shadow/localnet4.py --nibid BIN --flat-import BIN --home NEW_DIR
"""
import argparse
import base64
import concurrent.futures
import json
import os
import re
import shutil
import signal
import subprocess
import sys
import time

from localnet import (OTHER, Evm, REPO, Failed, Localnet, attempt, check, equal, finish,
                      missing, run)

COUNT = 4
CHAIN_ID = "nibiru-localnet-0"
# The bank account of the key that `cast` spends from.
EVM_ACCOUNT = "nibi1ltez0kkshywzm675rkh8rj2eaf8et78cqjqrhc"


def create(nibid, out):
    """Write four homes with one genesis. `nibid testnet` panics on app.toml."""
    nets = []
    for i in range(COUNT):
        net = Localnet(nibid, f"{out}/node{i}", f"127.0.0.{i + 1}", f"node{i}")
        os.makedirs(net.home)
        net.flags = ["--json-rpc.enable", "--json-rpc.enable-indexer", "--grpc.enable"]
        cli = ["--home", net.home]
        run(nibid, "init", net.signer, "--chain-id", CHAIN_ID, *cli)
        run(nibid, "config", "keyring-backend", "test", *cli)
        run(nibid, "config", "chain-id", CHAIN_ID, *cli)
        run(nibid, "keys", "add", net.signer, "--keyring-backend", "test", *cli)
        nets.append(net)
    first, *others = [f"{net.home}/config" for net in nets]
    home = ["--home", nets[0].home]
    for account in [address(net) for net in nets] + [EVM_ACCOUNT]:
        run(nibid, "genesis", "add-genesis-account", account, "1000000000unibi", *home)
    with open(f"{first}/genesis.json") as f:
        genesis = json.load(f)
    genesis["app_state"]["sudo"]["sudoers"]["root"] = address(nets[0])  # Must not be empty.
    with open(f"{first}/genesis.json", "w") as f:
        json.dump(genesis, f)
    for config in others:
        shutil.copy(f"{first}/genesis.json", config)
    os.makedirs(f"{first}/gentx")
    for net in nets:
        run(nibid, "genesis", "gentx", net.signer, "100000000unibi", "--chain-id", CHAIN_ID,
            "--keyring-backend", "test", "--home", net.home,
            "--output-document", f"{first}/gentx/{net.signer}.json")
    run(nibid, "genesis", "collect-gentxs", *home)
    run(nibid, "genesis", "validate-genesis", *home)
    for config in others:
        shutil.copy(f"{first}/genesis.json", config)
    peers = [run(nibid, "tendermint", "show-node-id", "--home", net.home) + f"@{net.host}:26656"
             for net in nets]
    for i, net in enumerate(nets):
        edit(f"{net.home}/config/config.toml", net.host, {
            "persistent_peers": f'"{",".join(peers[:i] + peers[i + 1:])}"',
            "allow_duplicate_ip": "true",  # Every connection comes from 127.0.0.1.
            "addr_book_strict": "false",
            "timeout_commit": '"1s"',
        })
        edit(f"{net.home}/config/app.toml", net.host, {})
    return nets


def address(net, *args):
    return run(net.nibid, "keys", "show", net.signer, *args, "-a", "--keyring-backend", "test",
               "--home", net.home)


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
    with open(path, "w") as f:
        f.write(text)


def halt_all(nets, H):
    """Stop every node right after it commits H.

    A node can miss the last votes for H when the others exit first. It then
    gets H from one peer: two of four nodes cannot commit H+1.
    """
    halt = f"--halt-height={H}"
    for net in nets:
        net.start_node(halt)
    end = time.time() + 90
    while time.time() < end and sum(n.node.poll() is None for n in nets) > 1:
        time.sleep(0.2)
    time.sleep(5)
    late = [n for n in nets if n.node.poll() is None]
    done = [n for n in nets if n not in late]
    if not check(done, f"a node halts at height {H}"):
        raise Failed("no node halted")
    for net in late:
        net.stop()
    for net in late:
        print(f"{net.signer} missed height {H}, catching up from {done[0].signer}")
        done[0].start_node()
        net.start_node(halt)
        try:
            net.node.wait(60)
        except subprocess.TimeoutExpired:
            check(False, f"{net.signer} reaches height {H}")
        done[0].stop()


def imported(flat_import, net):
    out = run(flat_import, "-source", f"{net.home}/data", "-dest", f"{net.home}/data",
              timeout=300)
    return (int(re.search(r"^height +(\d+)", out, re.M)[1]),
            re.search(r"^IAVL app hash +(\w+)", out, re.M)[1],
            re.search(r"^flat app hash +(\w+)", out, re.M)[1])


def same(values, what):
    agreed = len(set(values)) == 1
    check(agreed and not missing(values), f"{what}: {values[0] if agreed else values}")
    return values[0]


def block_id(net, height):
    return net.rpc(f"block?height={height}")["block_id"]["hash"]


def returned(net, height):
    """The app hash that this node's own app returned for height."""
    result = net.rpc(f"block_results?height={height}")["app_hash"]
    return base64.b64decode(result).hex().upper()


def signatures(net, height):
    commit = net.rpc(f"commit?height={height}")["signed_header"]["commit"]
    return sum(s["block_id_flag"] == 2 for s in commit["signatures"])


def wait_all(nets, height):
    for net in nets:
        net.wait(height)


def wait_all_sign(nets, limit=60):
    """All validators sign one block. A late vote may miss a single block."""
    height, end = nets[0].height(), time.time() + limit
    while time.time() < end:
        net = nets[0]
        net.wait(height + 1)
        if signatures(net, height) == COUNT:
            return check(True, f"all {COUNT} validators signed height {height}")
        height += 1
    check(False, f"all {COUNT} validators sign a block within {limit} s")


def milestone(nets, flat_import):
    with open(f"{REPO}/x/cli/localnet.sh") as f:
        mnemonic = re.search(r'^MNEMONIC="(.*)"', f.read(), re.M)[1]
    key = run("cast", "wallet", "private-key", mnemonic, "m/44'/118'/0'/0/0")
    addrs = [address(net) for net in nets]
    vals = [address(net, "--bech", "val") for net in nets]

    print("== IAVL")
    for net in nets:
        net.start_node()
    wait_all(nets, 2)
    sent = {"unibi": 0, "count": 0, "staked": COUNT * 100000000}
    first = nets[0]

    def instantiate():
        first.tx("wasm", "store", f"{REPO}/evm/precompile/test/hello_world_counter.wasm")
        code = first.query("wasm", "list-code")["code_infos"][-1]["code_id"]
        first.tx("wasm", "instantiate", code, '{"count":0}', "--label", "c", "--no-admin")
        return first.query("wasm", "list-contract-by-code", code)["contracts"][-1]

    contract = attempt(instantiate) or "none"
    count_query = base64.b64encode(b'{"count":{}}').decode()

    def traffic(i):
        """One transaction of each kind, sent through node i."""
        net = nets[i]
        if attempt(net.tx, "bank", "send", addrs[i], OTHER, "7unibi"):
            sent["unibi"] += 7
        if attempt(net.tx, "wasm", "execute", contract, '{"increment":{}}'):
            sent["count"] += 1
        if attempt(net.tx, "staking", "delegate", vals[(i + 1) % COUNT], "1000000unibi"):
            sent["staked"] += 1000000
        transfer = attempt(
            run, "cast", "send", "0x000000000000000000000000000000000000dEaD", "--value",
            "0.01ether", "--private-key", key, "--legacy", "--json",
            "--rpc-url", f"http://{net.host}:8545")
        check(transfer and json.loads(transfer)["status"] == "0x1", f"EVM transfer through {net.signer}")

    def state(net, height):
        at = ("--height", str(height))
        staked = sum(int(net.query("staking", "validator", v, *at)["tokens"]) for v in vals)
        reply = attempt(net.query, "wasm", "contract-state", "smart", contract, count_query,
                        "--b64", *at)
        return (net.balance(height), reply and reply["data"]["count"], staked,
                json.dumps(net.query("bank", "balances", EVM_ACCOUNT, *at)["balances"]))

    evm = Evm(f"http://{first.host}:8545", key)

    def evm_agree(label):
        """Every node must return the same EVM state, not only the same hash."""
        height = max(net.height() for net in nets)
        wait_all(nets, height + 1)
        states = [attempt(evm.read, height, f"http://{net.host}:8545") for net in nets]
        for net, state in zip(nets, states):
            evm.same(state, states[0], f"{label}: {net.signer} at {height}")
        return states[0]

    def agree(label):
        height = max(net.height() for net in nets)
        wait_all(nets, height + 1)
        same([block_id(net, height) for net in nets], f"{label}: block {height}")
        same([returned(net, height) for net in nets], f"{label}: app hash after {height}")
        agreed = same([state(net, height) for net in nets], f"{label}: state at {height}")
        equal(list(agreed[:3]), list(sent.values()), f"{label}: what the transactions add up to")
        return agreed

    traffic(0)
    traffic(1)
    attempt(evm.prepare)
    before = agree("IAVL")
    evm_before = evm_agree("IAVL")
    for net in nets:
        net.stop()

    print("== Halt and Import")
    # Far enough ahead for four restarts that may be a block apart.
    H = int(re.search(r'"height": *"(\d+)"', read(f"{first.home}/data/priv_validator_state.json"))[1]) + 5
    halt_all(nets, H)
    with concurrent.futures.ThreadPoolExecutor(COUNT) as pool:
        results = list(pool.map(lambda net: imported(flat_import, net), nets))
    height, iavl_hash, flat_hash = same(results, "height, IAVL hash and flat hash of the import")
    check(height == H, f"every node stopped at H = {H}")

    print("== Flat")
    for net in nets:
        net.start_flat()
    wait_all(nets, H + 3)
    for net in nets:
        attempt(net.recovered, f"first flat start of {net.signer}")
    check(same([net.app_hash(H + 1) for net in nets], "header H+1") == iavl_hash,
          "header H+1 carries the IAVL hash of H")
    new = same([returned(net, H + 1) for net in nets], "hash each node returned for H+1")
    check(same([net.app_hash(H + 2) for net in nets], "header H+2") == new,
          "header H+2 carries that hash")
    check(new not in (iavl_hash, flat_hash), "that hash is new")
    equal(same([state(net, H + 1) for net in nets], "state at H+1"), before,
          "the switch leaves the state unchanged")
    for net in nets:
        evm.same(attempt(evm.read, H + 1, f"http://{net.host}:8545"), evm_before,
                 f"the switch leaves EVM state unchanged on {net.signer}")
    attempt(evm.step, 1)
    for i in range(COUNT):
        traffic(i)
    agree("flat")
    evm_agree("flat")
    wait_all_sign(nets)

    print("== Kill One")
    victim, rest = nets[-1], nets[:-1]
    top = first.height()
    victim.stop(signal.SIGKILL)
    traffic(0)
    attempt(evm.step, 2)  # The victim must get this from its peers.
    wait_all(rest, top + 5)
    same([block_id(net, top + 4) for net in rest], "three validators go on: block")
    victim.start_flat()
    victim.wait(first.height() + 2)
    attempt(victim.recovered, "the killed node")
    traffic(COUNT - 1)
    agree("after the kill")
    evm_agree("after the kill")
    wait_all_sign(nets)
    wait_all(nets, first.height() + 10)
    agree("ten blocks later")
    for net in nets:
        net.stop()


def read(path):
    with open(path) as f:
        return f.read()


def main():
    ap = argparse.ArgumentParser(description=__doc__,
                                 formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--nibid", required=True)
    ap.add_argument("--flat-import", required=True)
    ap.add_argument("--home", required=True, help="new directory for the four nodes")
    a = ap.parse_args()
    if os.path.exists(a.home):
        sys.exit(f"{a.home} exists")
    nets = create(os.path.abspath(a.nibid), os.path.abspath(a.home))
    try:
        attempt(milestone, nets, os.path.abspath(a.flat_import))
    finally:
        for net in nets:
            if net.node is not None and net.node.poll() is None:
                net.node.kill()
                net.node.wait()
    finish()


if __name__ == "__main__":
    main()
