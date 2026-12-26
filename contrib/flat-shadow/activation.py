"""Shared fixture for the v3.0.0 rehearsal in one_upgrade.py."""
import base64
import gzip
import hashlib
import json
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


if __name__ == "__main__":
    raise SystemExit("For the single v3.0.0 upgrade, run python3 contrib/flat-shadow/one_upgrade.py --help")
