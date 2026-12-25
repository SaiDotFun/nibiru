#!/usr/bin/env python3
"""Move a four-validator localnet from IAVL to the flat store.

Runs IAVL with bank, staking, Wasm and EVM transactions, halts every node at
the same height H, imports H separately on each node, then starts all four with
--flat-store. The nodes must agree on every hash from H+1 on and keep producing
blocks with all four signatures. Then:

1. Governance passes a software upgrade without store changes. Every node halts at
   that height and goes on with --next-nibid, which has the handler. Build it with
   -tags "pebbledb nibiru_upgrade_e2e_next nibiru_flat_staged", and --nibid with
   the same tags except nibiru_upgrade_e2e_next.
2. One node rolls its last block back, without and with --hard, and gets it again.

With --kills, before that, one node gets SIGKILL and must catch up, and then all
four at once with transactions in flight, so no peer can hide a lost block.

With --live-switch the nodes copy their state while they run, and switch at a
restart. With --late-node one of them block-syncs through the switch height. Either
one takes --old-heights, which compares answers for heights below the switch with
those of a copy on IAVL. Each node restarts right after its own stop, as under a
supervisor. --two-behind checks that this also helps two nodes that are behind.

With --scheduled control --paired-flat BIN, each node upgrades on IAVL first,
then starts BIN on a separate copy of the same stopped home. Build BIN with
-tags "pebbledb nibiru_upgrade_e2e_next nibiru_flat_upgrade", which is ordinary
startup code with the example upgrade. That run needs no staged tag. The --single
variant uses one validator. --mixed uses two GoLevelDB application stores.
After a four-validator paired run, --delayed-from DIR tests delayed installation
from those stopped checkpoints, on the same loopback addresses.

A failed check is recorded and the run goes on; the exit code is nonzero if any
failed.

Node i listens on 127.0.0.(11+i), which needs Linux.

  contrib/flat-shadow/localnet4.py --nibid BIN --next-nibid BIN --flat-import BIN \
    --home NEW_DIR
"""
import argparse
import base64
import concurrent.futures
import hashlib
import json
import os
import random
import re
import shutil
import signal
import subprocess
import sys
import threading
import time

from localnet import (FAILED, OTHER, P2P_PORT, REPO, Evm, Failed, Localnet, attempt, check, edit,
                      equal, finish, missing, run)
from switch_queries import SwitchQueries

COUNT = 4
CHAIN_ID = "nibiru-localnet-0"
# How a node exits below --flat-switch-height (flatshadow.SwitchExitCode), so that a
# supervisor with Restart=on-failure starts it again.
SWITCH_EXIT = 75
OLD_HEIGHTS = ["--flat-old-heights"]  # Answer heights below the switch from application.db.
UPGRADE = "e2e-x-upgrade-next"  # app/upgrades/e2e_next.go
# The bank account of the key that `cast` spends from.
EVM_ACCOUNT = "nibi1ltez0kkshywzm675rkh8rj2eaf8et78cqjqrhc"
BULK_ACCOUNT = "nibi1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqq92n9mqdq"  # Nobody has its key.


def create(nibid, out, bulk=0, first_ip=11, mixed=False, count=COUNT):
    """Write four homes with one genesis. `nibid testnet` panics on app.toml.

    bulk adds that many coins to an unused account, three records each, so that an
    import takes long enough to watch.
    """
    nets = []
    for i in range(count):
        net = Localnet(nibid, f"{out}/node{i}", f"127.0.0.{first_ip + i}", f"node{i}")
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
    genesis["app_state"]["gov"]["params"].update(
        voting_period="20s", min_deposit=[{"denom": "unibi", "amount": "1000"}])
    # A stopped validator is not jailed, which would change the staked amounts.
    genesis["app_state"]["slashing"]["params"]["signed_blocks_window"] = "10000"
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
    if bulk:
        for net in nets:
            # At genesis the bank invariant takes time quadratic in the number of coins.
            net.flags.append("--x-crisis-skip-assert-invariants")
        with open(f"{first}/genesis.json") as f:
            genesis = json.load(f)
        bank = genesis["app_state"]["bank"]
        coins = [{"denom": f"bulk{i:07}", "amount": "1"} for i in range(bulk)]
        bank["balances"].append({"address": BULK_ACCOUNT, "coins": coins})
        if bank["supply"]:
            bank["supply"] = sorted(bank["supply"] + coins, key=lambda coin: coin["denom"])
        with open(f"{first}/genesis.json", "w") as f:
            json.dump(genesis, f)
    for config in others:
        shutil.copy(f"{first}/genesis.json", config)
    peers = [run(nibid, "tendermint", "show-node-id", "--home", net.home) + f"@{net.host}:{P2P_PORT}"
             for net in nets]
    for i, net in enumerate(nets):
        edit(f"{net.home}/config/config.toml", net.host, {
            "persistent_peers": f'"{",".join(peers[:i] + peers[i + 1:])}"',
            "allow_duplicate_ip": "true",  # Every connection comes from 127.0.0.1.
            "addr_book_strict": "false",
            "timeout_commit": '"1s"',
        })
        edit(f"{net.home}/config/app.toml", net.host,
             {"app-db-backend": '"goleveldb"'} if mixed and i >= 2 else {})
    return nets


def address(net, *args):
    return run(net.nibid, "keys", "show", net.signer, *args, "-a", "--keyring-backend", "test",
               "--home", net.home)


def halt_all(nets, H, *halt):
    """Start every node with the flags in halt, which stop it right after it commits H.

    A node can miss the last votes for H when the others exit first. It then
    gets H from one peer: two of four nodes cannot commit H+1.
    """
    for net in nets:
        net.start_node(*halt)
    halted(nets, H, *halt)


def halted(nets, H, *halt):
    """Wait until every node has stopped after H."""
    end = time.time() + 240
    while time.time() < end and sum(n.node.poll() is None for n in nets) > 1:
        time.sleep(0.2)
    # A node that got there while it was starting finishes that first, in about 10 s.
    end = time.time() + 20
    while time.time() < end and any(n.node.poll() is None for n in nets):
        time.sleep(0.2)
    late = [n for n in nets if n.node.poll() is None]
    done = [n for n in nets if n not in late]
    if not check(done, f"a node halts at height {H}"):
        raise Failed("no node halted")
    equal([n.node.poll() for n in done], [0] * len(done), f"exit codes after height {H}")
    for net in late:
        net.stop()
    for net in late:
        print(f"{net.signer} missed height {H}, catching up from {done[0].signer}")
        done[0].start_node()
        net.start_node(*halt)
        try:
            net.node.wait(60)
        except subprocess.TimeoutExpired:
            check(False, f"{net.signer} reaches height {H}")
        done[0].stop()


class Supervisor:
    """Restart each node right after it stops for the switch, as systemd does with
    Restart=on-failure. Waiting for all of them could take forever: two of four nodes
    can stop with a block that the other two still need.

    at_exit(net) runs before the restart. victim gets SIGKILL when it has switched."""

    def __init__(self, nets, at_exit=None, victim=None):
        self.at_exit, self.victim = at_exit, victim
        self.gone = {net: threading.Event() for net in nets}
        self.pool = concurrent.futures.ThreadPoolExecutor(len(nets))
        self.jobs = [self.pool.submit(self.watch, net) for net in nets]

    def watch(self, net):
        try:
            code = net.node.wait(600)
        except subprocess.TimeoutExpired:
            raise Failed(f"{net.signer} never stops for the switch, see {net.log}") from None
        finally:
            self.gone[net].set()
        check(code == SWITCH_EXIT, f"{net.signer} stops for the switch, exit code {code}")
        not_forced(net)
        if self.at_exit:
            attempt(self.at_exit, net)
        net.start_flat()
        if net is self.victim:
            until(net, lambda: "has switched to the flat store" in net.output(), "records the switch")
            net.stop(signal.SIGKILL)
            check("switching to the flat store" in net.output(), "kill 3 hit the start that switched")
            net.start_flat()

    def join(self):
        self.pool.shutdown()
        for job in self.jobs:
            job.result()


def not_forced(net):
    """A node that hangs in its stop exits after 2 minutes, with the usual code."""
    if "did not stop for the switch in time" in net.output():
        check(False, f"{net.signer} stops for the switch without force")


def switch_live(nets, H, bulk, kills, old=None, state=None):
    """Copy the state while the nodes run, stop them at H and switch at the next start,
    with the same flags. Returns the IAVL hash of H."""
    victim = nets[-1]
    for net in nets:
        net.flat = ["--flat-shadow", f"--flat-switch-height={H + 1}", *(OLD_HEIGHTS if old else [])]
        net.start_flat()
    if victim.asker and bulk:  # Otherwise the copy is complete at once.
        attempt(ask_not_ready, nets, H + 1)
    if kills:
        kill_while_copying(nets, victim)
    else:
        if bulk:  # Otherwise the import is over between two blocks.
            attempt(blocks_during_import, nets[0])
        for net in nets:
            until(net, lambda: "following the node" in net.output(), "follows with its copy")
    if victim.asker:
        attempt(ask_ready, nets, H + 1)
    supervisor = Supervisor(nets, old and old.at_exit(nets, H, state), victim if kills else None)
    if old:
        old.feed(nets, supervisor.gone[nets[0]])
    supervisor.join()
    return on_flat(nets, H)


def kill_while_copying(nets, victim):
    """SIGKILL victim during its import and while its copy catches up."""
    with concurrent.futures.ThreadPoolExecutor(1) as pool:
        watch = pool.submit(attempt, blocks_during_import, nets[0])
        # Each kill proves from the node's files or log that it hit its phase.
        importing = f"{victim.home}/data/flat-source.db"
        until(victim, lambda: os.path.exists(importing), "starts an import")
        time.sleep(0.2)
        victim.stop(signal.SIGKILL)
        check(os.path.exists(importing) and "imported live state" not in victim.output(),
              "kill 1 hit the import")
        watch.result()

    # Down for some blocks, so that the copy has blocks to catch up with.
    wait_all(nets[:-1], 1)  # Until RPC is open.
    wait_all(nets[:-1], nets[0].height() + 10)
    victim.start_flat()
    until(victim, lambda: "following the node" in victim.output(), "finishes the import")
    victim.stop(signal.SIGKILL)
    victim.start_flat()
    until(victim, lambda: "following the node" in victim.output(), "follows again")
    # The copy opens before the handshake that logs the height of the node.
    until(victim, lambda: "Completed ABCI Handshake" in victim.output(), "opens its own store")
    copy = int(re.search(r"following the node.*?from_height\W+(\d+)", victim.output())[1])
    app = victim.app_info()[0]
    check(copy < app, f"kill 2 hit the catch-up: the copy was at {copy}, the node at {app}")
    check("rebuilding the flat copy" not in victim.output(), "the copy goes on where it was")


def flat_status(net):
    """Ask a running node like an operator, from another process. Returns the exit code,
    the status or None, and the message."""
    p = subprocess.run([net.asker, "flat-status", "--home", net.home],
                       capture_output=True, text=True, timeout=30)
    out = p.stdout.strip()
    return p.returncode, json.loads(out) if out else None, p.stderr.strip()[-300:]


def ask_not_ready(nets, U):
    """While the state is imported, each node must say that it is not ready, and why."""
    def ask(net):
        end = time.time() + 20
        while True:  # The first status is written soon after the start.
            code, status, said = flat_status(net)
            if status or time.time() > end:
                return code, status, said
            time.sleep(0.2)

    with concurrent.futures.ThreadPoolExecutor(COUNT) as pool:
        for net, (code, status, said) in zip(nets, pool.map(ask, nets)):
            check(code != 0 and status and not status["ready"] and status.get("missing")
                  and status["switch_height"] == U and "not ready to switch: " in said,
                  f"flat-status of {net.signer} before its copy is complete: {status or said}")


def ask_ready(nets, U):
    """Wait until each running node says that it is ready for block U."""
    end = time.time() + 120
    for net in nets:
        code, status, said = flat_status(net)
        while code != 0 and time.time() < end and net.node.poll() is None:
            time.sleep(1)
            code, status, said = flat_status(net)
        check(code == 0 and status and status["ready"] and status["switch_height"] == U
              and status["node_height"] <= status["copy_height"] + 100
              and net.node.poll() is None and f"ready to switch at height {U}" in said,
              f"flat-status of {net.signer} with its copy: {status or ''} {said}")


def ask_switched(nets):
    for net in nets:
        code, status, said = flat_status(net)
        check(code != 0 and not status and "this node has switched" in said,
              f"flat-status of {net.signer} after the switch: {status or said}")


def until(net, test, what, limit=60):
    end = time.time() + limit
    while not test():
        if time.time() > end or net.node.poll() is not None:
            raise Failed(f"{net.signer} never {what}, exit code {net.node.poll()}, see {net.log}")
        time.sleep(0.002)
    print(f"{net.signer} {what}")


def blocks_during_import(net):
    """The node must commit blocks while its state is imported."""
    source = f"{net.home}/data/flat-source.db"
    until(net, lambda: os.path.exists(source), "starts an import")
    begin = time.time()
    # The RPC server may open later than the import starts, so count log lines.
    before = net.output().count("block_committed")
    until(net, lambda: "imported live state" in net.output(), "finishes the import")
    blocks = net.output().count("block_committed") - before
    check(blocks > 0, f"{net.signer} committed {blocks} blocks during an import of "
          f"{time.time() - begin:.1f} s")


def switched(nets, H):
    """Start stopped nodes at H, which must switch now. Returns the IAVL hash of H."""
    for net in nets:
        net.start_flat()
    return on_flat(nets, H)


def on_flat(nets, H):
    """The nodes were started for the switch and must go on. Returns the IAVL hash of H."""
    wait_all(nets, H + 3)
    for net in nets:
        # Since the stop, because a killed node has started twice.
        log = re.sub(r"\x1b\[[0-9;]*m", "", read(net.log)).rpartition("stopping to switch")[2]
        check("switching to the flat store" in log and "has switched to the flat store" in log,
              f"{net.signer} runs on the flat store")
        # Allowed, but it should not be needed when the node had a complete copy.
        again = [x for x in log.splitlines() if "importing the stopped application again" in x]
        print(f"{net.signer}: " + (again[0][:300] if again else "used the copy it made while it ran"))
        for line in log.splitlines():
            if "checked the tables of the flat copy" in line:
                print(f"{net.signer}: {line[:300]}")
    # BFT recorded this when the block ran, which was on IAVL.
    iavl_hash = same([returned(net, H) for net in nets], "IAVL hash of H")
    for net in nets:
        equal(net.app_info(), (H, iavl_hash), f"{net.signer}: the flat store starts at H")
    if nets[0].asker:
        attempt(ask_switched, nets)
    return iavl_hash


def switch_late(nets, H, flat_import, old=None, state=None):
    """Like switch_live, but the last node is down when the others switch, and
    block-syncs through the switch height: once without its copy, once with it."""
    rest, late = nets[:-1], nets[-1]
    for net in nets:
        net.flat = ["--flat-shadow", f"--flat-switch-height={H + 1}", *(OLD_HEIGHTS if old else [])]
        net.start_flat()
    end = time.time() + 60
    while "following the node" not in late.output():
        if time.time() > end:
            raise Failed(f"{late.signer} has no copy within 60 s, see {late.log}")
        time.sleep(0.2)
    late.wait(late.height() + 3)
    late.stop()
    if late.asker:
        attempt(ask_ready, rest, H + 1)
    supervisor = Supervisor(rest, old and old.at_exit(rest, H, state))
    if old:
        old.feed(rest, supervisor.gone[rest[0]])
    supervisor.join()
    iavl_hash = on_flat(rest, H)
    wait_all(rest, H + 30)  # Far ahead, so that block sync has H+1 as soon as H is done.

    empty = Localnet(late.nibid, f"{late.home}-empty", late.host, late.signer)
    empty.flat, empty.flags = late.flat, late.flags
    shutil.copytree(late.home, empty.home)
    for name in ("flat.db", "flat-source.db", "flat-journal.db", "flat-discarded.db",
                 "flat-verify-checkpoint"):
        shutil.rmtree(f"{empty.home}/data/{name}", ignore_errors=True)
    os.remove(f"{empty.home}/data/flat-shadow.owned")
    try:
        # One after the other: both have the same validator key.
        attempt(catch_up, rest, empty, H, iavl_hash, flat_import, "without a copy")
        if empty.node.poll() is None:
            empty.stop()
    finally:
        kill([empty])
    if SWITCH_EXIT:
        attempt(replay_at_start, rest, late, H, iavl_hash)
    catch_up(rest, late, H, iavl_hash, flat_import, "with its copy")
    return iavl_hash


class OldBlocks:
    """Ask switched nodes for heights below the switch. The first answers come from a
    copy of a home that stopped at H, started on IAVL."""

    def __init__(self, evm, addrs, contract):
        self.evm, self.addrs, self.contract = evm, addrs, contract
        self.ask = SwitchQueries(check, OTHER, contract, evm.token, evm.slots["balance"], evm.addr)

    def feed(self, nets, gone):
        """Send transactions until the first node is gone, so that neighboring heights
        have different answers."""
        first = nets[0]
        self.low = first.height()

        def flood(i, kind):
            while not gone.is_set():
                send_async(nets[i], kind, self.addrs[i], self.contract)
                time.sleep(0.1)

        threads = [threading.Thread(target=flood, args=pair) for pair in ((0, "unibi"), (1, "count"))]
        for thread in threads:
            thread.start()
        while not gone.is_set():
            try:
                self.evm.send(self.evm.token, "deposit()", value="1")
            except Exception:
                time.sleep(0.2)  # The node is stopping, in any part of the exchange.
        for thread in threads:
            thread.join()

    def at_exit(self, nets, H, state):
        """What to do with the first two nodes while they are stopped at H."""
        def step(net):
            if net is nets[0]:
                self.record(nets, H, state)
            elif net is nets[1]:
                run(net.nibid, "prune", "custom", "--pruning-keep-recent", "10",
                    "--pruning-interval", "10", "--app-db-backend", "pebbledb", "--home", net.home)
                self.pruned = net
        return step

    def record(self, nets, H, state):
        """The first node is stopped at H, the others may go on. Sets the state and EVM state of H."""
        net, self.H = nets[0], H
        copy = Localnet(net.nibid, f"{net.home}-iavl", net.host, net.signer)
        copy.flags = net.flags
        shutil.copytree(net.home, copy.home)
        # The copy must not take part in the chain: no keys of net, and no peers.
        for name in ("config/priv_validator_key.json", "data/priv_validator_state.json",
                     "config/node_key.json"):
            os.remove(f"{copy.home}/{name}")
        edit(f"{copy.home}/config/config.toml", copy.host, {"persistent_peers": '""'})
        try:
            copy.start_node()
            copy.wait(H)
            self.state, self.evm_state = state(copy, H), self.evm.read(H)
            # Near H, because one node gets its older heights pruned.
            self.blocks = [h for h in range(H - 7, H + 1)
                           if self.evm.call("eth_getBlockByNumber", hex(h), False)["transactions"]]
            check(self.blocks, f"blocks with EVM transactions before the switch: {self.blocks}")
            # The live copy keeps the history since its import, so the pruned node
            # answers from there too, and only refuses heights before the import.
            self.imported = int(re.search(r"imported live state.*?\bheight\W+(\d+)",
                                          re.sub(r"\x1b\[[0-9;]*m", "", read(nets[1].log)))[1])
            self.history = [self.imported + 1, H - 20]
            self.ask.same(copy, [*self.history, H - 1, H])
            self.ask.traces(copy, self.blocks)
            low, high = (self.ask.known.get(f"height {h}", {}) for h in (H - 1, H))
            changed = [name for name in high if name in low and high[name] != low[name]]
            check(changed, f"answers that differ between {H - 1} and {H}: {changed}")
            copy.stop()
        finally:
            kill([copy])

    def again(self, nets, what):
        print(f"old heights {what}")
        for net in nets:
            self.ask.same(net, [*self.history, self.H - 1, self.H, self.H + 1, self.H + 2])
            self.ask.traces(net, self.blocks)
        self.ask.pruned(self.pruned, [self.imported - 5])


def replay_at_start(rest, late, H, iavl_hash):
    """Give a node that stopped for the switch its older application and copy back. The
    start must replay up to H, stop for the switch again, and switch at the next start."""
    what, names = "startup replay", ("application.db", "flat.db", "flat-journal.db")
    net = Localnet(late.nibid, f"{late.home}-replay", late.host, late.signer)
    net.flat, net.flags = late.flat, late.flags
    shutil.copytree(late.home, net.home)
    data = f"{net.home}/data"
    try:
        net.start_flat()
        stops_itself(net, f"{what}, first stop")
        for name in names:
            shutil.rmtree(f"{data}/{name}")
            shutil.copytree(f"{late.home}/data/{name}", f"{data}/{name}")
        shutil.copy(f"{late.home}/data/flat-shadow.owned", data)
        net.start_flat()
        stops_itself(net, f"{what}, stop in the replay")
        app, store = net.app_info()[0], replay_store(net)
        check(app <= H - 2 and store >= H, f"{what} went through H = {H}: app {app}, blocks {store}")
        equal(switched([net], H), iavl_hash, f"{what}: IAVL hash of H")
        net.wait(rest[0].height() + 2)
        for height in range(H, H + 6):
            same([(block_id(n, height), returned(n, height)) for n in (*rest, net)],
                 f"{what}: block and app hash of {height}")
        net.stop()
    finally:
        kill([net])


def one_stops(nets):
    """On copies of the homes, only the last node has a switch height. It must stop by
    itself while the others go on and send to it, and run that block once on flat."""
    what, copies = "one node stops", []
    for net in nets:
        copy = Localnet(net.nibid, f"{net.home}-one", net.host, net.signer)
        copy.flags = net.flags
        shutil.copytree(net.home, copy.home)
        copies.append(copy)
    one, rest = copies[-1], copies[:-1]
    H = signed(one) + 45
    one.flat = ["--flat-shadow", f"--flat-switch-height={H + 1}"]
    try:
        for net in rest:
            net.start_node()
        one.start_flat()
        until(one, lambda: "following the node" in one.output(), "has a copy")
        stops_itself(one, what)
        top = rest[0].height()
        wait_all(rest, top + 5)
        check(top + 5 > H + 1, f"{what}: the others go on past {H + 1}, at {top + 5}")

        one.start_flat()
        until(one, lambda: "Completed ABCI Handshake" in one.output(), "starts on flat")
        check("has switched to the flat store" in one.output(), f"{what}: it switched")
        iavl_hash = same([returned(n, H) for n in rest], f"{what}: IAVL hash of H")
        equal(one.app_info(), (H, iavl_hash), f"{what}: the flat store starts at H")
        # The others ran H+1 on IAVL, so this node must refuse their header H+2. It may
        # stop over that, so its own store tells how far it came.
        end = time.time() + 20
        while time.time() < end and one.node.poll() is None:
            time.sleep(0.2)
        kill([one])
        one.start_flat()
        until(one, lambda: "ABCI Handshake App Info" in one.output(), "starts again")
        app, app_hash = one.app_info()
        check(app == H + 1 and app_hash != returned(rest[0], H + 1),
              f"{what}: it ran H+1 = {H + 1} once on flat and nothing after it, app {app}")
    finally:
        kill(copies)


def two_behind(nets):
    """On copies of the homes, two nodes are blocks behind when the other two stop for the
    switch. Two of four cannot make a block, so they need the others back, on flat."""
    what, copies = "two nodes behind", []
    H = signed(nets[0]) + 30
    for net in nets:
        copy = Localnet(net.nibid, f"{net.home}-behind", net.host, net.signer)
        copy.flags, copy.flat = net.flags, ["--flat-shadow", f"--flat-switch-height={H + 1}"]
        shutil.copytree(net.home, copy.home)
        copies.append(copy)
    try:
        for net in copies:
            net.start_flat()
        end = time.time() + 120
        while sum(net.node.poll() == SWITCH_EXIT for net in copies) < 2:
            if time.time() > end:
                raise Failed(f"{what}: no two nodes stop for the switch")
            time.sleep(0.1)
        ahead = [net for net in copies if net.node.poll() == SWITCH_EXIT][:2]
        behind = [net for net in copies if net not in ahead]
        kill(behind)
        for net in behind:  # Back to the older state, but never sign a height twice.
            state = f"{net.home}/data/priv_validator_state.json"
            newest = read(state)
            shutil.rmtree(f"{net.home}/data")
            shutil.copytree(f"{nets[copies.index(net)].home}/data", f"{net.home}/data")
            with open(state, "w") as f:
                f.write(newest)
            net.start_flat()
        wait_all(behind, 1)
        before = [net.height() for net in behind]
        time.sleep(10)
        equal([net.height() for net in behind], before, f"{what}: they make no block alone")
        check(max(before) < H, f"{what}: at {before}, the others at {H}")

        supervisor, begin = Supervisor(behind), time.time()
        for net in ahead:
            net.start_flat()
        supervisor.join()
        print(f"{what}: both had block {H} and restarted {time.time() - begin:.1f} s after the others")
        on_flat(copies, H)
        print(f"{what}: all four are past {H + 1} after {time.time() - begin:.1f} s")
        for height in range(H, H + 4):
            same([(block_id(net, height), returned(net, height)) for net in copies],
                 f"{what}: block and app hash of {height}")
    finally:
        kill(copies)


def stops_itself(net, what):
    """The node must exit for the switch without a signal, within seconds."""
    seen, end = None, time.time() + 150
    while net.node.poll() is None and time.time() < end:
        if seen is None and "stopping to switch" in net.output():
            seen = time.time()
        time.sleep(0.1)
    if net.node.poll() is None:
        raise Failed(f"{what}: {net.signer} does not stop, see {net.log}")
    took = f"{time.time() - seen:.1f} s after its message" if seen else "with no message seen"
    not_forced(net)
    check(net.node.poll() == SWITCH_EXIT and "panic:" not in net.output(),
          f"{what}: exit code {net.node.poll()}, {took}")


def replay_store(net):
    line = next(x for x in net.output().splitlines() if "ABCI Replay Blocks" in x)
    return int(re.search(r"storeHeight\W+(\d+)", line)[1])


def signed(net):
    state = read(f"{net.home}/data/priv_validator_state.json")
    return int(re.search(r'"height": *"(\d+)"', state)[1])


def kill(nets):
    for net in nets:
        if net.node is not None and net.node.poll() is None:
            net.node.kill()
            net.node.wait()


def late_stop(code, log, what):
    """Whether a node may stop like this in block sync, and what it did."""
    panics = "panic:" in log
    if SWITCH_EXIT:
        return code == SWITCH_EXIT and not panics, f"{what} stops, exit code {code}, panic: {panics}"
    if code == 0:
        return "stopping to switch" in log and not panics, f"{what} stops cleanly after H, exit code 0"
    # Block sync panics when it tries H+1 before the node has stopped.
    return (panics and "runs on the flat store: restart the node to switch" in log,
            f"{what} panics at H+1, exit code {code}")


def catch_up(rest, net, H, iavl_hash, flat_import, what):
    """Block-sync net to its stop at H and switch it."""
    what = f"late node {what}"
    net.start_flat()
    code = net.node.wait(150)
    log = net.output()
    not_forced(net)
    check(*late_stop(code, log, what))
    # From a copy: opening the database can write to it, and the next start must find
    # the home as the stop left it.
    shutil.copytree(f"{net.home}/data/application.db", f"{net.home}-check/application.db")
    out = run(flat_import, "-source", f"{net.home}-check", "-dest", f"{net.home}-check/flat",
              timeout=300)
    check(re.search(rf"^height +{H}$", out, re.M) and iavl_hash in out,
          f"{what}: application.db is at H and did not run H+1")
    equal(switched([net], H), iavl_hash, f"{what}: IAVL hash of H")
    # A block is saved before it runs, so the store shows whether H+1 was tried.
    app, store, state = net.recovered(what)
    check((app, state) == (H, H) and store in (H, H + 1),
          f"{what}: {'tried' if store > H else 'did not try'} H+1, heights {(app, store, state)}")
    net.wait(rest[0].height() + 2)
    for height in range(H, H + 6):
        same([(block_id(n, height), returned(n, height)) for n in (*rest, net)],
             f"{what}: block and app hash of {height}")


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
        if signatures(net, height) == len(nets):
            return check(True, f"all {len(nets)} validators signed height {height}")
        height += 1
    check(False, f"all {len(nets)} validators sign a block within {limit} s")


def landed(net, low, high):
    """Return {hash: (kind, code)} for each transaction in blocks low to high. This
    reads blocks, because the index can miss the last block before a crash."""
    found = {}
    for height in range(low, high + 1):
        txs = net.rpc(f"block?height={height}")["block"]["data"]["txs"] or []
        if not txs:
            continue
        results = net.rpc(f"block_results?height={height}")["txs_results"]
        for tx, result in zip(txs, results):
            raw = base64.b64decode(tx)
            kind = ("unibi" if b"MsgSend" in raw
                    else "count" if b"MsgExecuteContract" in raw else "other")
            found[hashlib.sha256(raw).hexdigest().upper()] = kind, result["code"]
    return found


def send_async(net, kind, addr, contract):
    """Returns the hash if the node accepts it, else None: the node is gone, or the
    last block changed the sequence."""
    args = (("bank", "send", addr, OTHER, "7unibi") if kind == "unibi"
            else ("wasm", "execute", contract, '{"increment":{}}'))
    try:
        out = json.loads(run(
            net.nibid, "tx", *args, "--from", net.signer, *net.client, "--gas",
            "3000000", "--fees", "3000000unibi", "-y", "--output", "json"))
    except (Failed, ValueError, subprocess.TimeoutExpired):
        return None
    return out["txhash"] if out["code"] == 0 else None


def kill_all(nets, addrs, contract, sent):
    """SIGKILL every node at once while each one takes transactions."""
    accepted, stop = set(), threading.Event()

    def flood(i):
        net, turn = nets[i], 0
        while not stop.is_set():
            tx = send_async(net, ("unibi", "count")[turn % 2], addrs[i], contract)
            if tx:
                accepted.add(tx)
                turn += 1
            time.sleep(0.1)

    low = min(net.height() for net in nets)
    threads = [threading.Thread(target=flood, args=(i,)) for i in range(COUNT)]
    for thread in threads:
        thread.start()
    time.sleep(6 + 2 * random.random())
    tops = [net.height() - 1 for net in nets]
    known = [(block_id(net, top), returned(net, top)) for net, top in zip(nets, tops)]
    alive = [net.node.poll() is None for net in nets]
    for net in nets:
        net.node.send_signal(signal.SIGKILL)
    stop.set()
    for net in nets:
        net.node.wait()
    for thread in threads:
        thread.join()
    check(all(alive), f"all {COUNT} nodes ran until the kill, {len(accepted)} transactions accepted")

    for net in nets:
        net.start_flat()
    wait_all(nets, max(tops) + 4)
    heights = [attempt(net.recovered, f"{net.signer} after the kill of all") for net in nets]
    print(f"heights at the kill, (app, store, state): {heights}")
    for net, top, was in zip(nets, tops, known):
        now = same([(block_id(n, top), returned(n, top)) for n in nets],
                   f"block and app hash of {top} after the kill of all")
        equal(list(now), list(was), f"{net.signer} kept block {top}")
    # The mempools died with the nodes, so nothing else can arrive after this.
    # Count what is in the blocks, not the replies: a node can die before it replies.
    found = landed(nets[0], low + 1, max(net.height() for net in nets))
    lost = len(accepted - found.keys())
    print(f"{len(found)} transactions are in blocks, {lost} accepted ones died in a mempool")
    check(found and all(kind in sent and code == 0 for kind, code in found.values()),
          "transactions in flight landed with code 0")
    for kind, code in found.values():
        if kind in sent and code == 0:
            sent[kind] += 7 if kind == "unibi" else 1


def rollback(nets, *flags):
    """Undo the last block of one stopped node, which must then get it again: from its
    own block store, or with --hard from its peers."""
    net, what = nets[-1], " ".join(("rollback", *flags))
    net.stop()
    try:
        run(net.nibid, "prune", "--home", net.home)
        check(False, "prune is refused on the flat store")
    except Failed as e:
        check("flat.db" in str(e), f"prune is refused on the flat store: {str(e)[-160:]}")
    height, app_hash = net.rollback(*flags)
    net.start_flat()
    net.wait(nets[0].height() + 2)
    equal(net.recovered(what), (height, height + (not flags), height), f"{what}: heights at the start")
    equal(net.app_info(), (height, app_hash), f"{what}: height and hash the store starts with")
    same([app_hash] + [n.app_hash(height + 1) for n in nets], f"{what}: app hash of {height}")
    same([(block_id(n, height + 1), returned(n, height + 1)) for n in nets],
         f"{what}: block {height + 1} and its app hash again")


def schedule_and_halt(nets, name, proposal_id, scheduled=True):
    """Pass a software upgrade and stop every predecessor at its handoff."""
    first = nets[0]
    account = first.query("auth", "module-account", "gov")
    account = account.get("account", account)
    authority = account.get("base_account", account)["address"]
    U = first.height() + 40  # The vote takes 20 s, and a block at least 1 s.
    path = f"{first.home}/upgrade.json"
    with open(path, "w") as f:
        json.dump({"messages": [{
            "@type": "/cosmos.upgrade.v1beta1.MsgSoftwareUpgrade", "authority": authority,
            "plan": {"name": name, "height": str(U), "info": ""},
        }], "metadata": "", "deposit": "1000unibi", "title": name, "summary": name}, f)
    if not first.tx("gov", "submit-proposal", path):
        raise Failed("the upgrade proposal was not submitted")
    for net in nets:
        attempt(net.tx, "gov", "vote", str(proposal_id), "yes")

    if scheduled:
        wait_all(nets, U - 1)
        print(f"last IAVL height {U-1} observed at {time.monotonic_ns()}", flush=True)
    end = time.time() + 180
    halted = f'UPGRADE "{name}" NEEDED at'
    waiting = list(nets)
    while waiting and time.time() < end:
        # The log may escape the quotes.
        waiting = [n for n in waiting if halted not in n.output().replace("\\", "")]
        time.sleep(0.5)
    if not check(not waiting, f"every node halts for the upgrade at height {U}"):
        raise Failed(f"no halt on {[n.signer for n in waiting]}: "
                     f"{first.query('gov', 'proposal', str(proposal_id))}")
    for net in nets:
        info = json.loads(read(f"{net.home}/data/upgrade-info.json"))
        check((info["name"], int(info["height"])) == (name, U), f"{net.signer} wrote {info}")
        # Consensus has stopped after a panic, and the process may have too.
        if net.node.poll() is None:
            net.node.kill()
        net.node.wait()

    return U


def upgrade(nets, next_nibid, scheduled=None, *, staged=False):
    """Pass a height-based upgrade, halt every node there, go on with next_nibid."""
    first = nets[0]
    U = schedule_and_halt(nets, UPGRADE, 1, scheduled)
    if scheduled:
        print(f"predecessors exited at {time.monotonic_ns()}", flush=True)
        if scheduled.paired_flat:
            for net in nets:
                if staged:
                    # Preserve the whole halted home. Only the controls lack the shadow.
                    os.rename(net.home, net.home + "-staged")
                    data = net.home + "-staged/data"
                    shadow = {"flat.db", "flat-journal.db", "flat-shadow.owned"}
                    shutil.copytree(net.home + "-staged", net.home,
                                    ignore=lambda path, names: shadow if path == data else set())
                shutil.copytree(net.home, net.home + "-handoff")
    result = resume_upgrade(nets, U, next_nibid, scheduled and scheduled.scheduled, scheduled)
    if scheduled and scheduled.paired_flat:
        for net in nets:
            net.stop()
            os.rename(net.home, net.home + "-control")
            shutil.copytree(net.home + "-handoff", net.home)
        if FAILED:
            raise Failed("control failed")
        trial = resume_upgrade(nets, U, scheduled.paired_flat, "flat", scheduled)
        equal(trial, result, "same decided upgrade block and execution results")
        if staged:
            root = returned(first, U)
            verify_flat_restart(nets, U, root)
            for net in nets:
                net.stop()
                os.rename(net.home, net.home + "-direct")
                os.rename(net.home + "-staged", net.home)
            print("== staged", flush=True)
            staged_result = resume_upgrade(nets, U, scheduled.paired_flat, "flat", scheduled)
            equal(staged_result, result, "staged decided upgrade block and execution results")
            for net in nets:
                equal(returned(net, U), root, "staged and direct upgrade roots")
                output = net.output()
                check("importing the stopped application again" not in output, "used the staged copy")
                check("compared the flat copy with IAVL" in output, "compared staged state at activation")
            verify_flat_restart(nets, U, root)
    return U


def verify_flat_restart(nets, height, root):
    top = max(net.height() for net in nets)
    for net in nets:
        net.stop()
    for net in nets:
        net.start_node()
    wait_all(nets, top + 2)
    for net in nets:
        net.recovered("scheduled restart")
        check(os.path.isfile(f"{net.home}/data/flat-store.used"), "flat ownership after restart")
        equal(returned(net, height), root, "upgrade root after restart")
        equal(net.query("upgrade", "history"), [{"name": UPGRADE, "block_height": str(height)}],
              "one durable upgrade after restart")
    wait_all_sign(nets)


def resume_upgrade(nets, U, next_nibid, mode, options):
    for i, net in enumerate(nets):
        net.nibid = next_nibid
        if mode:
            print(f"{mode} start {net.signer} at {time.monotonic_ns()}", flush=True)
            net.start_node(env={"NIBIRU_BACKFILL_MODE": options.backfill_modes[i]})
        else:
            net.start_flat()
    if mode:
        for net in nets:
            net.wait(U, evm=False)
            print(f"{mode} observed {net.signer} at {time.monotonic_ns()}", flush=True)
            equal(os.path.isfile(f"{net.home}/data/flat-store.used"), mode == "flat",
                  f"{net.signer} flat ownership")
    wait_all(nets, U + 5)
    for net in nets:
        attempt(net.recovered, f"{net.signer} with the next binary")
        applied = attempt(net.query, "upgrade", "applied", UPGRADE)
        equal(applied and int(applied["header"]["height"]), U, f"{net.signer} applied the upgrade at")
    last = same([returned(net, U - 1) for net in nets], f"app hash after {U - 1}, before the upgrade")
    check(same([net.app_hash(U) for net in nets], "header U") == last,
          "header U carries the hash from before the upgrade")
    done = same([returned(net, U) for net in nets], "app hash of the upgrade block")
    check(same([net.app_hash(U + 1) for net in nets], "header U+1") == done, "header U+1 carries it")
    print(f"U = {U}")
    if mode:
        for net in nets:
            equal(net.app_info(), (U-1, last), f"{net.signer} initial ABCI identity")
        results = nets[0].rpc(f"block_results?height={U}")
        del results["app_hash"]
        versions = []
        for h in (U-1, U, U+1):
            at = ("--height", str(h))
            records = nets[0].query("upgrade", "history", *at)
            expected = [] if h < U else [{"name": UPGRADE, "block_height": str(U)}]
            equal(records, expected, f"durable upgrade effects at {h}")
            versions.append(nets[0].query("upgrade", "module_versions", *at))
        equal(versions[1:], versions[:2], "vanilla upgrade preserves module versions")
        digest = hashlib.sha256(json.dumps((results, versions), sort_keys=True).encode()).hexdigest()
        return block_id(nets[0], U), digest


def milestone(nets, flat_import, next_nibid, live, late, bulk, kills, old_heights, behind, scheduled=None):
    with open(f"{REPO}/x/cli/localnet.sh") as f:
        mnemonic = re.search(r'^MNEMONIC="(.*)"', f.read(), re.M)[1]
    key = run("cast", "wallet", "private-key", mnemonic, "m/44'/118'/0'/0/0")
    addrs = [address(net) for net in nets]
    vals = [address(net, "--bech", "val") for net in nets]

    print("== IAVL")
    for net in nets:
        net.start_node()
    wait_all(nets, 2)
    sent = {"unibi": 0, "count": 0, "staked": len(nets) * 100000000}
    first = nets[0]

    evm = Evm(f"http://{first.host}:8545", key)

    def evm_agree(label):
        """Every node must return the same EVM state, not only the same hash."""
        height = max(net.height() for net in nets)
        wait_all(nets, height + 1)
        states = [attempt(evm.read, height, f"http://{net.host}:8545") for net in nets]
        for net, state in zip(nets, states):
            evm.same(state, states[0], f"{label}: {net.signer} at {height}")
            attempt(net.own_evm)
        return states[0]

    attempt(evm.prepare)
    evm_before = evm_agree("IAVL")
    if FAILED:
        raise Failed("EVM calls fail on IAVL, so the rest would prove nothing")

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
        if attempt(net.tx, "staking", "delegate", vals[(i + 1) % len(nets)], "1000000unibi"):
            sent["staked"] += 1000000
        transfer = attempt(evm.send, "0x000000000000000000000000000000000000dEaD", key=key,
                           value="0.01ether", url=f"http://{net.host}:8545")
        check(transfer and transfer["status"] == "0x1", f"EVM transfer through {net.signer}")

    def state(net, height):
        at = ("--height", str(height))
        staked = sum(int(net.query("staking", "validator", v, *at)["tokens"]) for v in vals)
        reply = attempt(net.query, "wasm", "contract-state", "smart", contract, count_query,
                        "--b64", *at)
        return (net.balance(height), reply and reply["data"]["count"], staked,
                json.dumps(net.query("bank", "balances", EVM_ACCOUNT, *at)["balances"]))

    def agree(label):
        height = max(net.height() for net in nets)
        wait_all(nets, height + 1)
        same([block_id(net, height) for net in nets], f"{label}: block {height}")
        same([returned(net, height) for net in nets], f"{label}: app hash after {height}")
        agreed = same([state(net, height) for net in nets], f"{label}: state at {height}")
        equal(list(agreed[:3]), list(sent.values()), f"{label}: what the transactions add up to")
        return agreed

    traffic(0)
    if len(nets) > 1:
        traffic(1)
    before = agree("IAVL")
    if scheduled:
        U = upgrade(nets, next_nibid, scheduled)
        traffic(0)
        agree("after the scheduled upgrade")
        evm_agree("after the scheduled upgrade")
        wait_all(nets, U + (6 if scheduled.single else 50))
        top = min(net.height() for net in nets)
        for h in range(U, top+1):
            same([(block_id(n,h), returned(n,h)) for n in nets], f"block and app hash {h}")
        wait_all_sign(nets)
        for net in nets:
            net.stop()
        return
    for net in nets:
        net.stop()

    if live and kills and SWITCH_EXIT:
        print("== One Node Stops, on Copies")
        attempt(one_stops, nets)

    if behind:
        print("== Two Nodes Behind, on Copies")
        attempt(two_behind, nets)

    old = OldBlocks(evm, addrs, contract) if old_heights else None
    print("== Live Switch" if live or late else "== Halt and Import")
    # Far enough ahead for four restarts that may be a block apart.
    # The node installs its SIGINT handler after starting RPC, about 10 s in.
    H = signed(first) + (45 if late else 16 if not live else 120 if bulk else 60)
    if late:
        iavl_hash, flat_hash = switch_late(nets, H, flat_import, old, state), None
    elif live:
        iavl_hash, flat_hash = switch_live(nets, H, bulk, kills, old, state), None
    else:
        halt_all(nets, H, f"--halt-height={H}")
        with concurrent.futures.ThreadPoolExecutor(COUNT) as pool:
            results = list(pool.map(lambda net: imported(flat_import, net), nets))
        height, iavl_hash, flat_hash = same(results, "height, IAVL hash and flat hash of the import")
        check(height == H, f"every node stopped at H = {H}")
        for net in nets:
            net.start_flat()

    print("== Flat")
    wait_all(nets, H + 3)
    for net in nets:
        attempt(net.recovered, f"first flat start of {net.signer}")
    check(same([net.app_hash(H + 1) for net in nets], "header H+1") == iavl_hash,
          "header H+1 carries the IAVL hash of H")
    new = same([returned(net, H + 1) for net in nets], "hash each node returned for H+1")
    check(same([net.app_hash(H + 2) for net in nets], "header H+2") == new,
          "header H+2 carries that hash")
    check(new not in (iavl_hash, flat_hash), "that hash is new")
    at = H + 1
    if old:
        # Block H+1 can have transactions, so compare H, which only application.db has.
        at, before, evm_before = H, old.state, old.evm_state
        for kind, code in landed(first, old.low + 1, first.height()).values():
            if kind in sent and code == 0:
                sent[kind] += 7 if kind == "unibi" else 1
    equal(same([state(net, at) for net in nets], f"state at {at}"), before,
          "the switch leaves the state unchanged")
    for net in nets:
        evm.same(attempt(evm.read, at, f"http://{net.host}:8545"), evm_before,
                 f"the switch leaves EVM state unchanged on {net.signer}")

    def old_blocks(what):
        if old:
            attempt(old.again, nets, what)

    old_blocks("after the switch")
    attempt(evm.step, 1)
    for i in range(COUNT):
        traffic(i)
    agree("flat")
    evm_agree("flat")
    wait_all_sign(nets)

    if kills:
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
        old_blocks("after the kill of one")

        for i in range(3):
            print(f"== Kill All, Round {i + 1}")
            was = evm_agree("before the kill of all")
            kill_all(nets, addrs, contract, sent)
            agree("after the kill of all")
            evm.same(evm_agree("after the kill of all"), was, "EVM state after the kill of all")
            old_blocks(f"after kill {i + 1} of all")
            wait_all_sign(nets)

    print("== Upgrade on Flat")
    was = evm_agree("before the upgrade")
    upgrade(nets, next_nibid)
    agree("after the upgrade")
    evm.same(evm_agree("after the upgrade"), was, "EVM state after the upgrade")
    old_blocks("after the upgrade")
    attempt(evm.step, 3)
    for i in range(COUNT):
        traffic(i)
    agree("traffic after the upgrade")
    evm_agree("traffic after the upgrade")
    wait_all_sign(nets)

    print("== Rollback on Flat")
    for flags in ((), ("--hard",)):
        attempt(rollback, nets, *flags)
        attempt(agree, "after the rollback")
        attempt(evm_agree, "after the rollback")
        old_blocks("after the rollback")
        attempt(wait_all_sign, nets)
    for net in nets:
        net.stop()


def read(path):
    with open(path) as f:
        return f.read()


def delayed_from(options):
    """Replay a decided upgrade with two, then three, then four successors."""
    nets = []
    for i in range(4):
        source = f"{options.delayed_from}/node{i}-handoff"
        info = json.loads(read(f"{source}/data/upgrade-info.json"))
        if i == 0:
            U = int(info["height"])
        equal((info["name"], int(info["height"])), (UPGRADE, U), f"node{i} handoff")
        host = "127.0.0." + str((61 if options.mixed else 31) + i)
        net = Localnet(options.next_nibid, f"{options.home}/node{i}", host, f"node{i}")
        net.flags = ["--json-rpc.enable", "--json-rpc.enable-indexer", "--grpc.enable"]
        shutil.copytree(source, net.home)
        nets.append(net)
    try:
        for net in nets[:2]:
            net.start_node()
        wait_all(nets[:2], U)
        for net in nets[:2]:
            until(net, lambda: re.search(rf"Timed out .*height={U+1} ", net.output()),
                  f"times out in consensus at {U+1}")
            equal(net.height(), U, "two validators replay U but cannot decide U+1")
        nets[2].start_node()
        wait_all(nets[:3], U+4)
        print(f"three validators reached {U+4} before the fourth started")
        started = time.monotonic()
        nets[3].start_node()
        wait_all(nets, U+5)
        print(f"fourth validator reached {U+5} in {time.monotonic()-started:.3f}s")
        wait_all_sign(nets)
        for net in nets:
            equal(net.recovered(net.signer), (U-1, U, U-1), "pending upgrade block")
            equal(net.app_info(), (U-1, net.app_hash(U)), "final IAVL identity")
            equal(net.app_hash(U+1), returned(net, U), "first flat hash in U+1")
            equal(int(net.query("upgrade", "applied", UPGRADE)["header"]["height"]), U,
                  "applied height")
        for h in range(U, min(n.height() for n in nets)+1):
            same([(block_id(n,h), returned(n,h)) for n in nets], f"block and app hash {h}")
    finally:
        kill(nets)


def main():
    ap = argparse.ArgumentParser(description=__doc__,
                                 formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--nibid")
    ap.add_argument("--delayed-from", help="stopped homes from a four-validator paired trial")
    ap.add_argument("--next-nibid", required=True, help="binary with the upgrade handler")
    ap.add_argument("--flat-import")
    ap.add_argument("--scheduled", choices=["control", "flat"], help="upgrade directly from IAVL")
    ap.add_argument("--mixed", action="store_true", help="start two application stores on GoLevelDB")
    ap.add_argument("--single", action="store_true", help="one validator for the scheduled upgrade")
    ap.add_argument("--paired-flat", help="repeat control from its stopped checkpoint with this successor")
    ap.add_argument("--backfill-modes", type=lambda s: s.split(","), default=[""] * COUNT)
    ap.add_argument("--live-switch", action="store_true",
                    help="use --flat-shadow and --flat-switch-height, not halt and import")
    ap.add_argument("--bulk", type=int, default=0, help="coins to add to the genesis state")
    ap.add_argument("--late-node", action="store_true",
                    help="like --live-switch, but one node block-syncs through that height")
    ap.add_argument("--kills", action="store_true",
                    help="also SIGKILL nodes, and stop one node at the switch alone")
    ap.add_argument("--old-heights", action="store_true",
                    help="with a live switch, ask for heights below it again and again")
    ap.add_argument("--two-behind", action="store_true",
                    help="first, on copies, let two nodes be behind when the others switch")
    ap.add_argument("--status-nibid", help="binary with flat-status, to ask the running nodes")
    ap.add_argument("--home", required=True, help="new directory for the four nodes")
    a = ap.parse_args()
    if os.path.exists(a.home):
        sys.exit(f"{a.home} exists")
    if a.delayed_from:
        attempt(delayed_from, a)
        finish()
    if not a.nibid:
        ap.error("provide --nibid")
    if not a.scheduled and (not a.flat_import or a.mixed or a.single or a.paired_flat):
        ap.error("provide --flat-import or select a scheduled upgrade")
    if a.scheduled and (a.live_switch or a.late_node or a.old_heights or a.two_behind or a.kills):
        ap.error("scheduled upgrade cannot run manual switch scenarios")
    if a.paired_flat and a.scheduled != "control":
        ap.error("--paired-flat requires --scheduled control")
    if a.single and a.mixed:
        ap.error("--mixed requires four validators")
    count = 1 if a.single else COUNT
    if len(a.backfill_modes) < count:
        ap.error("provide a backfill mode per validator")
    if a.kills and a.live_switch and not a.bulk:
        ap.error("--kills with --live-switch needs --bulk")
    if a.old_heights and not (a.live_switch or a.late_node):
        ap.error("--old-heights needs --live-switch or --late-node")
    nets = create(os.path.abspath(a.nibid), os.path.abspath(a.home), a.bulk,
                  41 if a.single else 61 if a.mixed else 31 if a.scheduled else 11, a.mixed, count)
    for net in nets:
        net.asker = a.status_nibid and os.path.abspath(a.status_nibid)
    if a.old_heights:
        for net in nets:
            net.flags += ["--json-rpc.api", "eth,net,web3,debug"]
    try:
        attempt(milestone, nets, a.flat_import and os.path.abspath(a.flat_import), os.path.abspath(a.next_nibid),
                a.live_switch, a.late_node, a.bulk, a.kills, a.old_heights, a.two_behind, a if a.scheduled else None)
    finally:
        for net in nets:
            if net.node is not None and net.node.poll() is None:
                net.node.kill()
                net.node.wait()
    finish()


if __name__ == "__main__":
    main()
