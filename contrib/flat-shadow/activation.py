"""Rehearse v2.27 and a later scheduled switch in four disposable homes."""
import argparse
import base64
import gzip
import hashlib
import json
import os
import subprocess
from pathlib import Path

import localnet4 as lab


def migrate_contract(net):
    address = net.query("upgrade", "status")["contract_address"]
    artifact = Path(lab.REPO, "app/testdata/x_upgrade_v2_27.wasm.gz")
    digest = hashlib.sha256(gzip.decompress(artifact.read_bytes())).digest()
    if digest.hex() != "474619ae15760f46b43a05f1990029b437461b486a45dcdb0e103e79a70bf6be":
        raise lab.Failed("unexpected x-upgrade artifact")
    if not net.tx("wasm", "store", str(artifact), "--instantiate-anyof-addresses", address):
        raise lab.Failed("store x-upgrade")
    codes = net.query("wasm", "list-code")["code_infos"]
    code, = [c for c in codes if c["data_hash"] in (
        digest.hex(), digest.hex().upper(), base64.b64encode(digest).decode())]
    code_id = int(code.get("code_id", code.get("id")))
    msg = json.dumps({"migrate": {"code_id": code_id, "msg": "e30="}})
    if not net.tx("wasm", "execute", address, msg):
        raise lab.Failed("migrate x-upgrade")
    lab.equal(net.query("wasm", "list-contract-by-code", str(code_id))["contracts"],
              [address], "migrated contract")


def verify(nets, history, flat):
    height = int(history[-1]["block_height"])
    lab.wait_all(nets, height + 5)
    for net in nets:
        net.recovered(net.signer)
        lab.equal(net.query("upgrade", "history"), history, net.signer + " history")
        lab.equal(Path(net.home, "data/flat-store.used").exists(), flat, net.signer + " ownership")
    for h in (height - 1, height, height + 1):
        root = lab.same([lab.returned(n, h) for n in nets], f"app hash at {h}")
        lab.equal(lab.same([n.app_hash(h + 1) for n in nets], f"next header at {h+1}"),
                  root, "next header includes the committed root")
    lab.wait_all_sign(nets)
    if lab.FAILED:
        raise lab.Failed("validator checks failed")


def run(nets, args):
    for net in nets:
        net.start_node()
    lab.wait_all(nets, 2)
    migrate_contract(nets[0])
    first = lab.schedule_and_halt(nets, "v2.27.0", 1)
    history = [{"name": "v2.27.0", "block_height": str(first)}]
    for net in nets:
        net.nibid = str(args.retirement.resolve())
        net.start_node()
    verify(nets, history, False)
    height = lab.schedule_and_halt(nets, lab.UPGRADE, 2)
    history.append({"name": lab.UPGRADE, "block_height": str(height)})
    for i, net in enumerate(nets):
        handoff = Path(net.home, "data/upgrade-info.json")
        if i == 0:
            handoff.rename(handoff.with_suffix(".saved"))
        else:
            handoff.write_bytes([None, b"", b"{", b'{"name":"other","height":1}'][i])
        net.nibid = str(args.successor.resolve())
        # Only a staged build has the flat flags, and there they must not matter.
        usage = subprocess.run([net.nibid, "start", "--help"], capture_output=True, text=True, check=True).stdout
        leftover = ["--flat-shadow", "--flat-store", f"--flat-switch-height={height+3}"]
        net.start_node(f"--unsafe-skip-upgrades={height}", *(leftover if "--flat-shadow" in usage else []))
    verify(nets, history, True)
    top = max(net.height() for net in nets)
    for net in nets:
        info = json.loads(Path(net.home, "data/upgrade-info.json").read_text())
        lab.equal((info["name"], int(info["height"])), (lab.UPGRADE, height), "restored handoff")
        output = net.output()
        for token in ("phase=copy", "phase=verify", "checking stopped flat store",
                      "compared the flat copy with IAVL"):
            lab.check(token in output, net.signer + " " + token)
        net.stop()
    for net in nets:
        Path(net.home, "data/upgrade-info.json").write_bytes(b"{")
        net.start_node()
    lab.wait_all(nets, top + 2)
    verify(nets, history, True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("predecessor", "retirement", "successor", "home"):
        parser.add_argument(name, type=Path)
    args = parser.parse_args()
    os.umask(0o077)
    args.home.mkdir(mode=0o700)
    nets = lab.create(str(args.predecessor.resolve()), str(args.home.resolve()), first_ip=81)
    try:
        run(nets, args)
    finally:
        for net in nets:
            if net.node is not None and net.node.poll() is None:
                net.node.kill()
                net.node.wait()
    lab.finish()
