#!/usr/bin/env python3
"""Upgrade four validators straight from a released IAVL binary to flat storage.

  contrib/flat-shadow/one_upgrade.py --old BIN --new BIN --home NEW_DIR

--old is the released v2.25.0, built from its tag. --new is a test build whose
upgrade --name also covers chain nibiru-localnet-0. The network is private: each node
listens on 127.0.0.91 to 94, knows only the other three and looks for no more peers.
The keys are new. Nodes 0 and 1 use Pebble, 2 has its application store and 3 all its
stores on GoLevelDB.

The old binary updates the x-upgrade contract, governance schedules the upgrade, and
every node halts at its height U. Then, with no new setting, one node just starts, one
is killed during its import, one stops after its app has committed U and before
consensus has saved it, and one starts only when the others are past U. A second turn
repeats this from the same halted homes with the nodes swapped, so that both stops hit
both databases.

Failed checks accumulate. An unexpected query error stops the run. Either gives a nonzero exit.
"""
import argparse
import base64
import hashlib
import os
import re
import shutil
import signal
import time

import localnet4 as lab
from activation import migrate_contract

RETIRED = {
    "08-wasm", "authz", "crisis", "oracle", "capability", "devgas", "feegrant", "feeibc",
    "ibc", "icacontroller", "icahost", "transfer",
}
# Interchain accounts has a single module version for two stores.
RETIRED_MODULES = (RETIRED - {"icacontroller", "icahost"}) | {"interchainaccounts"}
STORES = RETIRED | {
    "acc", "bank", "consensus", "distribution", "epochs", "evidence", "evm",
    "gov", "inflation", "params", "slashing", "staking", "sudo", "tokenfactory",
    "upgrade", "wasm",
}
SWITCHED = "this node has switched to the flat store"
STOPPED = "*** fail-test 2 ***"
COMPARED = "compared the flat copy with IAVL"
VOTED = "validator signed its first vote on flat state"
REMOVED = "removed the old application.db"


def ask(net, store, data, height, path="key"):
    """(code, value) for one key, or for all records under a prefix with path subspace."""
    r = net.rpc(f"abci_query?path=%22/store/{store}/{path}%22&data=0x{data}&height={height}")["response"]
    code, value = r.get("code", 0), r.get("value")
    if code:
        if code == 6 and store in RETIRED and re.search(rf"no such store: {store}\b", r.get("log", "")):
            return code, None
        raise lab.Failed(f"{net.signer} {store} at {height}: {code} {r.get('log')}")
    return code, value


def bank_hash(net, height):
    _, value = ask(net, "bank", "02", height, "subspace")
    if not value:
        raise lab.Failed(f"{net.signer} returned no bank balances at {height}")
    return hashlib.sha256(base64.b64decode(value, validate=True)).hexdigest()


def fields(raw):
    """The values of a protobuf message that has only length-delimited fields."""
    i = 0
    while i < len(raw):
        i, size, shift = i + 1, 0, 0  # one byte of field number and type
        while True:
            byte, i = raw[i], i + 1
            size, shift = size | (byte & 127) << shift, shift + 7
            if byte < 128:
                break
        yield raw[i:i + size]
        i += size


def record(net, heights):
    """What the old binary answers for some keys of each store. It ignores the height of a
    subspace query, so that only finds the keys."""
    answers, full = {}, set()
    for store in sorted(STORES):
        keys = []
        for first in range(256):
            value = ask(net, store, f"{first:02x}", heights[-1], "subspace")[1]
            pairs = list(fields(base64.b64decode(value or "")))
            keys += [next(fields(pair)).hex() for pair in (pairs[:2] + pairs[-2:])]
        if keys:
            full.add(store)
        for key in keys or ["00"]:
            for h in heights:
                code, _ = answers[store, key, h] = ask(net, store, key, h)
                if code:
                    raise lab.Failed(f"the old binary has no store {store} at {h}")
    lab.check({"feegrant", "bank", "wasm", "evm"} <= full, f"{len(full)} of {len(STORES)} stores have records")
    moved = {s for s, k, h in answers if answers[s, k, h] != answers[s, k, heights[0]]}
    lab.check(len(moved) > 3, f"answers of {len(moved)} stores depend on the height")
    return answers


def same_answers(net, answers, when):
    wrong = []
    for (store, key, h), want in answers.items():
        got = ask(net, store, key, h)
        # A deleted store may only be refused, also at a height before U.
        expected = (6, None) if store in RETIRED else want
        if got != expected:
            wrong.append((store, key[:16], h, got[0]))
    lab.check(not wrong, f"{net.signer} {when}: {len(answers)} answers for old heights, {len(wrong)} wrong {wrong[:5]}")


def private(nets):
    """Nobody else may be connected."""
    for net in nets:
        peers = [p["remote_ip"] for p in net.rpc("net_info")["peers"]]
        if any(not ip.startswith("127.") for ip in peers):
            raise lab.Failed(f"{net.signer} has a peer outside: {peers}")


def interrupted_copy(log):
    counts = re.findall(r"\bphase=copy\b.*\brecords=(\d+)\b.*\btotal=(\d+)\b", log)
    if not counts or any(int(done) >= int(total) for done, total in counts):
        return False
    return not any(marker in log for marker in (
        "phase=verify", SWITCHED, "starting node with ABCI", VOTED, COMPARED))


def verified_handoff(log, reuse=False):
    # net.output() covers one process. A restart inside U can reuse its first handoff.
    before, switched, _ = log.partition(SWITCHED)
    if not switched or VOTED in before:
        return False
    if reuse and "phase=" not in before:
        return True
    return bool(re.search(r"\bphase=verify\b.*\brecords=([1-9]\d*)\b.*\btotal=\1\b", before))


def killed_at_import(net):
    net.start_node()
    lab.until(net, lambda: "phase=copy" in net.output(), "imports", limit=120)
    net.node.kill()
    killed = net.node.wait() == -signal.SIGKILL
    lab.check(killed and interrupted_copy(net.output()), f"{net.signer} was killed during copy")


def stopped_in_u(net):
    net.start_node(env={"FAIL_TEST_INDEX": "2"})
    net.node.wait(180)
    before, stopped, _ = net.output().partition(STOPPED)
    lab.check(bool(stopped) and verified_handoff(before), f"{net.signer} stopped inside U after verified handoff")
    return before


def turn(nets, U, name, answers):
    plain, imports, in_u, late = nets
    begin = time.monotonic()
    plain.start_node()
    killed_at_import(imports)
    before_stop = stopped_in_u(in_u)
    lab.check(plain.height() <= U, "no block after U with one of four validators")
    for net in (imports, in_u):
        net.start_node()
    early = [plain, imports, in_u]
    lab.wait_all(early, U + 5)
    lab.check("importing the stopped application mode=resume" in imports.output(),
              f"{imports.signer} resumed the interrupted import")
    print(f"three validators are at {U + 5} after {time.monotonic() - begin:.1f} s", flush=True)
    late.start_node()
    lab.wait_all(nets, U + 8)
    lab.wait_all_sign(nets)
    private(nets)

    for h in (U - 1, U, U + 1, U + 5):
        root = lab.same([lab.returned(n, h) if h >= U else n.app_hash(h + 1) for n in nets], f"app hash after {h}")
        lab.equal(lab.same([n.app_hash(h + 1) for n in nets], f"header {h + 1}"), root, f"header {h + 1} carries it")
    for net in nets:
        lab.equal(net.query("upgrade", "history"), [{"name": name, "block_height": str(U)}], f"{net.signer} upgrades")
        versions = {m["name"] for m in net.query("upgrade", "module_versions")["module_versions"]}
        lab.check(versions and not versions & RETIRED_MODULES, f"{net.signer} has {len(versions)} module versions")
        kept = {s for s in STORES if ask(net, s, "00", U + 1)[0] == 0}
        lab.equal(sorted(STORES - kept), sorted(RETIRED), f"{net.signer} stores that are gone after U")
        same_answers(net, answers, "first sample")
        print(f"{net.signer} application.db removal logged by end of first sample: {REMOVED in net.output()}")

    for net in nets:
        lab.until(net, lambda: REMOVED in net.output(), "removes application.db", limit=240)
        data = set(os.listdir(f"{net.home}/data"))
        lab.check("flat.db" in data and "application.db" not in data and not any("recovery" in x for x in data),
                  f"{net.signer} has flat.db only")
        same_answers(net, answers, "after its index")
        log = net.output()
        lab.check(VOTED in log and verified_handoff(log, reuse=net is in_u),
                  f"{net.signer} verified its import, then voted")
        if net is in_u:
            log = before_stop + log
        lab.check(0 <= log.find(COMPARED) < log.find(REMOVED), f"{net.signer} compared, then removed application.db")
    for h in (U - 1, U):
        sums = [bank_hash(n, h) for n in nets]
        lab.same(sums, f"all bank balances at {h}")

    top = max(net.height() for net in nets)
    for net in nets:
        net.stop()
    for net in nets:
        net.start_node()
    lab.wait_all(nets, top + 3)
    lab.wait_all_sign(nets)
    for net in nets:
        net.recovered(f"{net.signer} after a restart")
        same_answers(net, answers, "after a restart")


def run(nets, a):
    # Only the old binary has crisis. Skip its quadratic supply check when
    # booting the bulk genesis without passing the flag to v3 on restart.
    genesis_flags = ["--x-crisis-skip-assert-invariants"] if a.bulk else []
    for net in nets:
        net.start_node(*genesis_flags)
    lab.wait_all(nets, 2)
    for net, other in zip(nets, nets[1:] + nets[:1]):
        net.tx("feegrant", "grant", lab.address(net), lab.address(other), "--spend-limit", "1000unibi")
    migrate_contract(nets[0])  # the handler only checks it
    top = nets[0].height()
    nets[0].wait(top + 1)
    private(nets)
    answers = record(nets[0], [3, top])
    U = lab.schedule_and_halt(nets, a.name, 1)
    for net in nets:
        net.nibid = a.new
        os.rename(net.home, net.home + "-halted")
    for shift in range(0, a.turns * 2, 2):
        print(f"== turn {shift // 2 + 1}", flush=True)
        for net in nets:
            shutil.copytree(net.home + "-halted", net.home)
        turn(nets[shift % 4:] + nets[:shift % 4], U, a.name, answers)
        lab.kill(nets)
        for net in nets:
            shutil.rmtree(net.home)


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--old", required=True, type=os.path.abspath)
    ap.add_argument("--new", required=True, type=os.path.abspath)
    ap.add_argument("--home", required=True, type=os.path.abspath, help="new directory for the four nodes")
    ap.add_argument("--name", default="v3.0.0")
    ap.add_argument("--bulk", type=int, default=20000, help="coins to add to the genesis state")
    ap.add_argument("--turns", type=int, choices=[1, 2], default=2)
    a = ap.parse_args()
    os.umask(0o077)
    os.makedirs(a.home)
    nets = lab.create(a.old, a.home, a.bulk, first_ip=91, mixed=True)
    for net in nets:
        alone = {"pex": "false", "seeds": '""'}
        if net is nets[3]:
            alone["db_backend"] = '"goleveldb"'
        lab.edit(f"{net.home}/config/config.toml", net.host, alone)
    try:
        lab.attempt(run, nets, a)
    finally:
        lab.kill(nets)
    lab.finish()


if __name__ == "__main__":
    main()
