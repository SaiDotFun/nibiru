#!/usr/bin/env python3
"""Join a flat localnet with a second node by state sync.

Node A runs IAVL to height H, imports H, goes on with --flat-store and takes
snapshots. Node B starts empty and joins by state sync. Both nodes must return
the same app hashes and the same bank, Wasm and EVM state. With --kills, B gets
SIGKILL at several points of its restore and once while it follows.
A failed check is recorded and the run goes on; the exit code is nonzero if any
failed.

--records N adds N EVM storage records to genesis, for a snapshot of many chunks.
1.6 million give about 11 chunks. --base HOME starts node A from a copy of a stopped
localnet.sh home on IAVL instead, with its unmodified app.toml and config.toml in
HOME/config-stock. The last restore is measured and printed.

A listens on 127.0.0.30 and B on 127.0.0.31, which needs Linux.

  contrib/flat-shadow/localnet_statesync.py --nibid BIN --flat-import BIN --home NEW_DIR
"""
import argparse
import base64
import glob
import json
import os
import random
import re
import shutil
import signal
import threading
import time

from localnet import (OTHER, P2P_PORT, REPO, WNIBI, Failed, Localnet, attempt, check, edit, equal,
                      finish, run, setup)
from localnet4 import CHAIN_ID, block_id, returned

A_HOST, B_HOST = "127.0.0.30", "127.0.0.31"
TRIES = 5  # per kill: a small state restores in milliseconds


def snapshots(net):
    return sorted(int(name) for name in os.listdir(f"{net.home}/data/snapshots") if name.isdigit())


def first_block(net):
    """The lowest height net has. State sync leaves out the blocks before it."""
    return int(net.rpc("status")["sync_info"]["earliest_block_height"])


def wait_for(ready, what, limit=300):
    end = time.time() + limit
    while time.time() < end:
        value = ready()
        if value:
            return value
        time.sleep(0.02)
    raise Failed(f"no {what} within {limit} s")


def imported(flat_import, net):
    """Import at any size. Returns the height and its IAVL app hash."""
    out = run(flat_import, "-source", f"{net.home}/data", "-dest", f"{net.home}/data", timeout=1800)
    return (int(re.search(r"^height +(\d+)", out, re.M)[1]),
            re.search(r"^IAVL app hash +(\w+)", out, re.M)[1])


def small_genesis(a):
    return f"{a.home}-genesis.json"


def fill(net, records):
    """Add random storage records to the WNIBI contract in genesis."""
    path, mark = f"{net.home}/config/genesis.json", "@RECORDS@"
    shutil.copy(path, small_genesis(net))
    if not records:
        return
    with open(path) as f:
        genesis = json.load(f)
    contract = next(c for c in genesis["app_state"]["evm"]["accounts"] if c["address"] == WNIBI)
    contract["storage"] = contract.get("storage", []) + [mark]
    before, after = json.dumps(genesis).split(f'"{mark}"')
    rand = random.Random(1)
    with open(path, "w") as f:
        f.write(before)
        for i in range(records):
            data = rand.randbytes(64).hex()
            f.write(f'{"," if i else ""}{{"key":"0x{data[:64]}","value":"0x{data[64:]}"}}')
        f.write(after)


def disk(path):
    """Bytes on disk below path. A file with two names counts once."""
    files = {}
    for folder, _, names in os.walk(path):
        for name in names:
            try:
                st = os.lstat(os.path.join(folder, name))
            except FileNotFoundError:
                continue
            files[st.st_ino] = st.st_blocks * 512
    return sum(files.values())


def memory(pid, field):
    with open(f"/proc/{pid}/status") as f:
        return next(int(line.split()[1]) * 1024 for line in f if line.startswith(field))


def measured(b, chunks, records):
    """Start b and measure its restore, from accepting the snapshot to the end."""
    before = disk(b.home)
    start_b(b)
    wait_for(lambda: "Snapshot accepted, restoring" in b.output(), "accepted snapshot")
    start, idle = time.time(), memory(b.node.pid, "VmRSS")
    with open(f"/proc/{b.node.pid}/clear_refs", "w") as f:
        f.write("5")  # Resets the peak, VmHWM.
    peak, done = [before], threading.Event()

    def watch():
        while not done.wait(0.05):
            peak.append(disk(b.home))
    thread = threading.Thread(target=watch)
    thread.start()
    try:
        wait_for(lambda: "Snapshot restored" in b.output(), "restored snapshot", 1200)
        seconds, hwm = time.time() - start, memory(b.node.pid, "VmHWM")
    finally:
        done.set()
        thread.join()
    print("MEASURED", json.dumps({
        "added_records": records, "chunks": chunks(), "seconds": round(seconds, 1),
        "flat_db_mb": disk(f"{b.home}/data/flat.db") >> 20,
        "saved_snapshot_mb": disk(f"{b.home}/data/snapshots") >> 20,
        "disk_before_mb": before >> 20, "disk_peak_mb": max(peak) >> 20,
        "memory_before_mb": idle >> 20, "memory_peak_mb": hwm >> 20,
        "downloads_mb": sum(disk(d) for d in glob.glob(f"{b.home}/data/tm-statesync*")) >> 20,
    }), flush=True)


def codes(net):
    return len(glob.glob(f"{net.home}/data/wasm/state/wasm/*"))


def replace(path, old, new):
    with open(path) as f:
        text = f.read()
    if text.count(old) != 1:
        raise Failed(f"{text.count(old)} lines have {old} in {path}")
    with open(path, "w") as f:
        f.write(text.replace(old, new))


def join(nodes, home, trusted):
    """Write an empty home that state syncs from node a and trusts one header."""
    a, b = nodes[0], Localnet(nodes[0].nibid, home, B_HOST)
    nodes.append(b)
    b.flags = ["--json-rpc.enable", "--grpc.enable", "--log_level", "info"]
    # A validator key of its own: with A's key both nodes would sign.
    run(b.nibid, "init", "b", "--chain-id", CHAIN_ID, "--home", home)
    # B never runs genesis, so it does not need the added records.
    shutil.copy(small_genesis(a), f"{home}/config/genesis.json")
    peer = run(a.nibid, "tendermint", "show-node-id", "--home", a.home)
    rpc = f"http://{a.host}:26657"
    edit(f"{home}/config/config.toml", b.host, {
        "persistent_peers": f'"{peer}@{a.host}:{P2P_PORT}"',
        "allow_duplicate_ip": "true",
        "addr_book_strict": "false",
        "enable": "true",  # [statesync] has the only key of this name.
        "rpc_servers": f'"{rpc},{rpc}"',
        "trust_height": trusted,
        "trust_hash": f'"{block_id(a, trusted)}"',
        "discovery_time": '"5s"',
    })
    edit(f"{home}/config/app.toml", b.host, {})
    return b


def start_b(b):
    """Start b with its temporary files, the chunks it downloads, in its home."""
    b.start_flat(env={"TMPDIR": f"{b.home}/data"})


def staged(b):
    """The tables that a restore has written, before the database has them."""
    return glob.glob(f"{b.home}/data/snapshots/restore/*.sst")


def installing(b):
    """The final write links the staged tables into the database, then commits them."""
    try:
        return any(os.stat(path).st_nlink > 1 for path in staged(b))
    except FileNotFoundError:
        return False


def killed_in(b, halfway, total):
    """Start b and send SIGKILL once halfway. False if the restore was faster."""
    start_b(b)
    end = time.time() + 300
    while not halfway():
        if b.node.poll() is not None or time.time() > end:
            raise Failed(f"b stopped or did not restore in 300 s, see {b.log}")
        if codes(b) == total:  # the last thing a restore writes
            break
        time.sleep(0.0002)
    b.stop(signal.SIGKILL)
    return halfway()


def interrupted(nodes, out, trusted, chunks):
    """A home whose restore was killed in every phase."""
    a, b, homes = nodes[0], None, 0

    def applied():
        return b.output().count("Applied snapshot chunk to ABCI app")
    many = [
        ("is between two chunks", lambda: 3 <= applied() < chunks() and not installing(b)),
        ("has staged a table and writes the next", lambda: len(staged(b)) > 1 and not installing(b)),
    ]
    staging = ("stages the records", lambda: os.path.isdir(f"{b.home}/data/snapshots/restore"))
    phases = [
        *(many if chunks() > 3 else [staging]),
        ("does the final write", lambda: installing(b)),
        # State is installed by now, and the marker for an unfinished one is set.
        ("stores the Wasm codes", lambda: 0 < codes(b) < codes(a)),
    ]
    for what, halfway in phases:
        for _ in range(TRIES):
            if b is None:
                homes += 1
                b = join(nodes, f"{out}/b{homes}", trusted)
            if killed_in(b, halfway, codes(a)):
                check(True, f"b is killed while it {what}: {applied()} of {chunks()} chunks applied, "
                      f"{len(staged(b))} tables staged, {codes(b)} of {codes(a)} codes stored")
                break
            b = None
        else:
            check(False, f"b is killed while it {what}, in {TRIES} tries")
    return b or join(nodes, f"{out}/b{homes + 1}", trusted)


def milestone(nodes, flat_import, out, records, base_home, kills):
    a, large = nodes[0], bool(records or base_home)
    localnet_sh = f"{REPO}/x/cli/localnet.sh"
    with open(localnet_sh) as f:
        mnemonic = re.search(r'^MNEMONIC="(.*)"', f.read(), re.M)[1]
    key = run("cast", "wallet", "private-key", mnemonic, "m/44'/118'/0'/0/0")
    eth_addr = run("cast", "wallet", "address", "--private-key", key)

    print("== IAVL")
    if base_home:
        run("cp", "-a", base_home, a.home, timeout=600)
        shutil.copy(f"{a.home}/config/genesis.json", small_genesis(a))
        for name in ("config", "app"):
            # edit() expects the listeners that localnet.sh writes.
            shutil.copy(f"{a.home}/config-stock/{name}.toml", f"{a.home}/config")
            edit(f"{a.home}/config/{name}.toml", a.host, {})
    else:
        setup(a, localnet_sh)
        fill(a, records)
    a.start_node(env={"GOGC": "50"} if records else None)  # Genesis needs the most memory.
    a.wait(2, limit=900)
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

    def counter(net, height):
        query = base64.b64encode(b'{"count":{}}').decode()
        return net.query("wasm", "contract-state", "smart", contract, query, "--b64",
                         "--height", str(height))["data"]["count"]

    def state(net, height):
        count = counter(net, height)
        wnibi = run("cast", "call", WNIBI, "balanceOf(address)(uint256)", eth_addr,
                    "--block", str(height), "--rpc-url", f"http://{net.host}:8545")
        return net.balance(height), count, int(wnibi.split()[0])

    def agree(b, first, height, want):
        """B's own app returned A's hash for first to height, and has A's state."""
        b.wait(height + 1, limit=600)
        a.wait(height + 1)
        wrong = [h for h in range(first, height + 1) if returned(a, h) != returned(b, h)]
        check(not wrong, f"same app hash returned for heights {first} to {height}"
              + (f", except {wrong}" if wrong else ""))
        check(block_id(a, height + 1) == block_id(b, height + 1), f"same block {height + 1}")
        for net in (a, b):
            equal(attempt(state, net, height), want, f"bank, Wasm and EVM state of {net.host} at {height}")
            attempt(net.own_evm)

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
    start = time.time()
    H, iavl_hash = imported(flat_import, a)
    print(f"imported in {time.time() - start:.0f} s")

    print(f"== Flat, H = {H}")
    # Keep every snapshot, so that none goes away while B fetches it. A large one
    # takes many blocks to write, and A should not write while B is measured.
    interval = 200 if base_home else 40 if records else 5
    a.flags = ["--state-sync.snapshot-interval", str(interval),
               "--state-sync.snapshot-keep-recent", "0", "--log_level", "info"]
    a.start_flat()
    a.wait(H + 2, limit=300)
    check(a.app_hash(H + 1) == iavl_hash, "header H+1 carries the IAVL hash of H")
    changed = change()

    # The light client also needs the two headers after a snapshot.
    a.wait(changed + interval + 3, limit=900)
    wait_for(lambda: a.output().count("completed state snapshot") == len(snapshots(a)),
             "completed snapshot", 900)
    taken = snapshots(a)
    check(taken and H < taken[0] and changed <= taken[-1], f"snapshots only above H: {taken}")

    def chunks():
        return len(glob.glob(f"{a.home}/data/snapshots/{taken[-1]}/4/*"))
    check(chunks() >= (10 if large else 1), f"snapshot {taken[-1]} has {chunks()} chunks")

    print("== Join")
    b = interrupted(nodes, out, H + 1, chunks) if kills else join(nodes, f"{out}/b1", H + 1)
    measured(b, chunks, records)
    b.wait(H + 2)
    first = first_block(b)
    S = first - 1
    check(S in snapshots(a), f"b's first block is {first}, right after a snapshot of a")
    # At S the joiner has no locally executed block to supply env.block.time.
    equal(attempt(counter, b, S), counter(a, S), f"Wasm smart query at restored height {S}")
    check(codes(b) == codes(a), f"b has all {codes(a)} Wasm codes")
    if kills:
        check("discarded an unfinished snapshot restore" in b.output(), "b discarded the half-restored state")
    agree(b, S + 1, max(S + 1, a.height()), after(2))
    agree(b, S + 1, change(), after(3))

    if kills:
        print("== Kill")
        b.stop(signal.SIGKILL)
        height = change()
        b.start_flat()
        agree(b, S + 1, height, after(4))
        check(first_block(b) == first, "b caught up without another state sync")
    for net in (b, a):
        net.stop()


def main():
    ap = argparse.ArgumentParser(description=__doc__,
                                 formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--nibid", required=True)
    ap.add_argument("--flat-import", required=True)
    ap.add_argument("--home", required=True, help="new directory for the nodes")
    ap.add_argument("--records", type=int, default=0, help="EVM storage records to add")
    ap.add_argument("--base", help="stopped localnet.sh home on IAVL, which is copied")
    ap.add_argument("--kills", action="store_true", help="also kill node B")
    args = ap.parse_args()
    if args.base and args.records:
        ap.error("--base and --records cannot be used together")
    out = os.path.abspath(args.home)
    os.makedirs(out)
    nodes = [Localnet(os.path.abspath(args.nibid), f"{out}/a", A_HOST)]
    try:
        attempt(milestone, nodes, os.path.abspath(args.flat_import), out, args.records, args.base and os.path.abspath(args.base), args.kills)
    finally:
        for net in nodes:
            if net.node is not None and net.node.poll() is None:
                net.node.kill()
                net.node.wait()
    finish()


if __name__ == "__main__":
    main()
