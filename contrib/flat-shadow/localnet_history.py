#!/usr/bin/env python3
"""Four local validators with active, paused, disabled and interrupted history.

Use localnet4.py's predecessor and scheduled flat successor. The home must be
new. All peer, gRPC, and JSON-RPC addresses are loopback.
"""
import argparse
import csv
import json
import re
import signal
import shutil
import tomllib
import time
from pathlib import Path

import localnet4 as lab
from switch_queries import BALANCE, message


def prepare(nets):
    for net in nets:
        config = Path(net.home, "config")
        lab.edit(config / "config.toml", net.host, {"timeout_commit": '"500ms"'})
        genesis = config / "genesis.json"
        doc = json.loads(genesis.read_text())
        doc["app_state"]["gov"]["params"]["voting_period"] = "12s"
        genesis.write_text(json.dumps(doc))
        net.start_node()
    lab.wait_all(nets, 2)
    first = nets[0]
    script = Path(lab.REPO, "x/cli/localnet.sh").read_text()
    mnemonic = re.search(r'^MNEMONIC="(.*)"', script, re.M)[1]
    key = lab.run("cast", "wallet", "private-key", mnemonic, "m/44'/118'/0'/0/0")
    evm = lab.Evm(f"http://{first.host}:8545", key)
    evm.prepare()
    first.tx("wasm", "store", f"{lab.REPO}/evm/precompile/test/hello_world_counter.wasm")
    code = first.query("wasm", "list-code")["code_infos"][-1]["code_id"]
    first.tx("wasm", "instantiate", code, '{"count":0}', "--label", "c", "--no-admin")
    contract = first.query("wasm", "list-contract-by-code", code)["contracts"][-1]
    queries = requests(evm, contract)
    heights = []
    for target in (25, 62, 106):
        first.wait(target)
        first.tx("bank", "send", lab.address(first), lab.OTHER, "7unibi")
        first.tx("wasm", "execute", contract, '{"increment":{}}')
        evm.send(evm.token, "deposit()", value="1")
        height = first.height()
        first.wait(height + 1)
        queries.same(first, [height])
        heights.append(height)
    for name in ("gRPC balance", "gRPC contract", "eth_call"):
        lab.check(len({v[name] for v in queries.known.values()}) == len(heights),
                  f"IAVL {name} changes across samples")
    if lab.FAILED:
        raise lab.Failed("IAVL reference failed")
    first.wait(115)
    return queries, heights


def requests(evm, contract):
    queries = lab.OldBlocks(evm, [], contract).ask
    # The bytes of both responses include the order of the returned records.
    queries.requests.update({
        "supply": ("/cosmos.bank.v1beta1.Query/TotalSupply", b""),
        "contract state": ("/cosmwasm.wasm.v1.Query/AllContractState", message(contract)),
    })
    return queries


def restart(options):
    """Restart disposable copies to test either source removal or retention."""
    source = Path(options.restart_from)
    known = json.loads((source / "answers.json").read_text())
    heights = sorted(int(h.split()[1]) for h in known)
    nets = []
    Path(options.home).mkdir(mode=0o700)
    for i in range(4):
        old = source / f"node{i}"
        if json.loads((old / "config/genesis.json").read_text())["chain_id"] != lab.CHAIN_ID:
            raise lab.Failed("not a localnet history fixture")
        peer = tomllib.loads((old / "config/config.toml").read_text())["p2p"]
        if peer["seeds"] or not all(re.fullmatch(r"[0-9a-f]+@127\.0\.0\.5[1-4]:27656", p)
                                    for p in peer["persistent_peers"].split(",")):
            raise lab.Failed("expected the four loopback peers")
        net = lab.Localnet(options.next_nibid, f"{options.home}/node{i}", f"127.0.0.{51+i}", f"node{i}")
        net.flags = ["--json-rpc.enable", "--json-rpc.enable-indexer", "--grpc.enable"]
        omit = not options.prune and i in (0, 3)
        shutil.copytree(old, net.home, ignore=shutil.ignore_patterns("application.db") if omit else None)
        if omit:
            print("IAVL bytes omitted", i, lab.run("du", "-sB1", str(old / "data/application.db")))
        nets.append(net)
    try:
        for net in nets:
            if options.prune:
                net.start_node("--pruning", "custom", "--pruning-keep-recent", "140",
                               "--pruning-interval", "10")
            else:
                net.start_node(env={"NIBIRU_BACKFILL_MODE": "disabled"})
        lab.wait_all(nets, 1)
        h = max(n.height() for n in nets)
        lab.wait_all(nets, h + 5)
        first = nets[0]
        code = first.query("wasm", "list-code")["code_infos"][-1]["code_id"]
        contract = first.query("wasm", "list-contract-by-code", code)["contracts"][-1]
        evm = lab.Evm(f"http://{first.host}:8545", None)
        evm.token = lab.run("cast", "compute-address", evm.addr, "--nonce", "0").split()[-1]
        evm.slots = {"balance": lab.run("cast", "index", "address", evm.addr, "3")}
        ask = requests(evm, contract)
        ask.known = known
        if options.prune:
            for net in nets[1:3]:
                lab.until(net, lambda: len(publications(net)) >= 2, "published while pruning")
                spans = publications(net)
                print(net.signer, spans)
                lab.check(int(spans[0]["cutoff"]) < int(spans[-1]["cutoff"]),
                          f"{net.signer} cutoff advanced during conversion")
        for net in nets:
            if options.prune:
                ask.pruned(net, heights[:2])
                ask.same(net, [heights[-1], h + 4])
            else:
                ask.same(net, heights + [h + 4])
        for k in range(h, h + 6):
            lab.same([lab.returned(net, k) for net in nets], f"app hash {k}")
        lab.wait_all_sign(nets)
        for i, net in enumerate(nets):
            net.stop()
            lab.check(Path(net.home, "data/application.db").exists() == (options.prune or i in (1, 2)),
                      f"V{i} retained the expected databases")
    finally:
        lab.kill(nets)
    lab.finish()


def publications(net):
    return [dict(re.findall(r"(\w+)=(\d+)", line)) for line in net.output().splitlines()
            if "flat history published" in line]


def rehearse(nets, options):
    ask, heights = prepare(nets)
    first, paused, disabled, victim = nets
    u = lab.upgrade(nets, options.next_nibid, options)
    lab.check(u > 150, f"{u-1} IAVL versions")
    ask.same(first, heights)
    lab.until(victim, lambda: "flat history paused" in victim.output(), "unfinished span")
    prior = publications(victim)
    lab.check(len(prior) == 1 and int(prior[0]["oldest"]) == u-65, f"interrupted at {prior}")
    ask.same(victim, heights)
    victim.stop(signal.SIGKILL)
    h = first.height()
    first.wait(h + 3)
    started = time.monotonic()
    victim.start_node()
    victim.wait(first.height())
    print(f"restart through observed catch-up {time.monotonic()-started:.3f}s")
    victim.recovered("interrupted history")
    for net in (first, victim):
        lab.until(net, lambda: any(p["oldest"] == "1" for p in publications(net)), "full history")
    progress = publications(first)
    lab.check([p["oldest"] for p in progress] ==
              [p["oldest"] for p in prior + publications(victim)],
              "same publication boundaries after restart")
    lab.check(len(progress) >= 3 and int(progress[1]["tip"]) > int(progress[0]["tip"]) > u,
              f"blocks advance while indexing {progress}")
    lab.check("flat history paused" in paused.output() and not publications(paused), "paused")
    lab.check("flat history started" not in disabled.output(), "disabled")
    for net in nets:
        ask.same(net, heights)
    lab.wait_all(nets, u + 50)
    top = min(net.height() for net in nets)
    for height in range(u, top + 1):
        lab.same([lab.returned(net, height) for net in nets], f"app hash {height}")
    lab.wait_all_sign(nets)
    Path(options.home, "answers.json").write_text(json.dumps(ask.known, sort_keys=True))
    for net in nets:
        net.stop()


def observe(home, height):
    """Run concurrently after the first reference sample, stop with the validators."""

    request = "0x" + message(lab.OTHER, "unibi").hex()
    nets = [lab.Localnet(None, f"{home}/node{i}", f"127.0.0.{51+i}") for i in (0, 2)]
    with Path(home, "latency.csv").open("x") as stream:
        samples = csv.writer(stream)
        samples.writerow(["monotonic_ns", "host", "tip", "height", "latency_ms", "status", "balance_hex"])
        last_ok = time.monotonic()
        while time.monotonic() - last_ok < 10:
            for net in nets:
                try:
                    tip = net.height()
                    for h in (0, height):
                        start = time.monotonic_ns()
                        answer = lab.SwitchQueries.abci(net, BALANCE, request, h)
                        samples.writerow([start, net.host, tip, h, (time.monotonic_ns()-start)/1e6, "ok", answer])
                    last_ok = time.monotonic()
                except (OSError, KeyError) as err:
                    samples.writerow([time.monotonic_ns(), net.host, "", "", "", type(err).__name__, ""])
            stream.flush()
            time.sleep(0.25)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--home", required=True)
    parser.add_argument("--observe", type=int, help="sample ABCI latency in another process at this height and latest")
    parser.add_argument("--prune", action="store_true", help="restart all copies with sources and a 140-block window")
    parser.add_argument("--restart-from", help="copy a stopped trial and omit IAVL for V0 and V3")
    parser.add_argument("--nibid")
    parser.add_argument("--next-nibid")
    options = parser.parse_args()
    if options.observe:
        return observe(options.home, options.observe)
    if options.prune and not options.restart_from:
        parser.error("--prune needs --restart-from")
    if options.restart_from and options.next_nibid:
        return restart(options)
    if not options.nibid or not options.next_nibid:
        parser.error("supply --nibid and --next-nibid")
    options.paired_flat = None
    options.scheduled = "flat"
    options.backfill_modes = ["default", "pause", "disabled", "interrupt"]
    nets = lab.create(options.nibid, options.home, first_ip=51, mixed=True)
    try:
        rehearse(nets, options)
    finally:
        lab.kill(nets)
    lab.finish()


if __name__ == "__main__":
    main()
