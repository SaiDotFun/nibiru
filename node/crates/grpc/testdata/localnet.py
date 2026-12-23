#!/usr/bin/env python3
"""Start a Go node with one of everything our apps query, then leave it running.

  localnet.py NIBID HOME CONTRACT.wasm

Ports: RPC 47657, REST 47317, gRPC 47090. Everything in HOME is replaced. The
node's PID is in HOME/pid and the hashes of its transactions in HOME/txs.json.
"""
import json
import re
import shutil
import subprocess
import sys
import time
import urllib.request
from pathlib import Path

NIBID, HOME, WASM = sys.argv[1], Path(sys.argv[2]).resolve(), sys.argv[3]
CHAIN = "nibiru-localnet-0"
RPC = "http://127.0.0.1:47657"


def cli(*args, stdin=None):
    done = subprocess.run(
        [NIBID, *args, "--home", str(HOME)], input=stdin, capture_output=True, text=True
    )
    if done.returncode:
        raise SystemExit(f"nibid {' '.join(args)}\n{done.stderr[-2000:]}")
    return done.stdout or done.stderr


def rpc(path):
    with urllib.request.urlopen(RPC + path, timeout=3) as response:
        return json.load(response)["result"]


def wait(what, check):
    for _ in range(300):
        try:
            if found := check():
                return found
        except OSError:
            pass
        time.sleep(0.1)
    raise SystemExit(f"timed out waiting for {what}")


shutil.rmtree(HOME, ignore_errors=True)
HOME.mkdir(parents=True)
cli("init", "a6", "--chain-id", CHAIN)
KEYRING = ("--keyring-backend", "test")
for name in ("validator", "alice"):
    cli("keys", "add", name, *KEYRING)
address = {
    n: cli("keys", "show", n, "-a", *KEYRING).strip() for n in ("validator", "alice")
}
coins = "10000000000000unibi,10000000000000uusdc,7777uusdt"
for a in address.values():
    cli("genesis", "add-genesis-account", a, coins)
genesis = HOME / "config/genesis.json"
doc = json.loads(genesis.read_text())
doc["app_state"]["sudo"]["sudoers"]["root"] = address["validator"]
doc["app_state"]["gov"]["params"]["voting_period"] = "3600s"
genesis.write_text(json.dumps(doc))
cli("genesis", "gentx", "validator", "900000000unibi", "--chain-id", CHAIN, *KEYRING)
cli("genesis", "collect-gentxs")

app = HOME / "config/app.toml"
app.write_text(re.sub(r'"tcp://[^"]*:1317"', '"tcp://127.0.0.1:47317"', app.read_text()))
# Fast blocks keep this script short.
config = HOME / "config/config.toml"
config.write_text(
    re.sub(r'timeout_commit = "[^"]*"', 'timeout_commit = "300ms"', config.read_text())
)

log = open(HOME / "log", "w")
node = subprocess.Popen(
    [
        NIBID, "start", "--home", str(HOME), "--pruning", "nothing",
        "--rpc.laddr", "tcp://127.0.0.1:47657", "--p2p.laddr", "tcp://127.0.0.1:47656",
        "--grpc.enable", "--grpc.address", "127.0.0.1:47090",
        "--api.enable",
        "--grpc-web.enable=false", "--json-rpc.enable=false",
        "--log_level", "error",
    ],
    stdout=log, stderr=subprocess.STDOUT, start_new_session=True,
)
(HOME / "pid").write_text(str(node.pid))


def height():
    if node.poll() is not None:
        raise SystemExit((HOME / "log").read_text()[-3000:])
    return int(rpc("/status")["sync_info"]["latest_block_height"])


wait("the first block", lambda: height() > 1)
txs = {}


def tx(label, *args, sender="validator", gas="3000000"):
    out = cli(
        "tx", *args, "--from", sender, "--chain-id", CHAIN, "--node", RPC, *KEYRING,
        "--gas", gas, "--fees", "300000unibi", "-y", "--output", "json",
        "--broadcast-mode", "sync", "--note", "a6 <&> \u00e9",
    )
    sent = json.loads(out)
    if sent["code"]:
        raise SystemExit(f"{label}: {sent['raw_log']}")

    def included():
        try:
            return rpc(f"/tx?hash=0x{sent['txhash']}")
        except OSError:
            return None

    txs[label] = sent["txhash"]
    return wait(label, included)["tx_result"]


valoper = cli("keys", "show", "validator", "--bech", "val", "-a", *KEYRING).strip()
tx("send", "bank", "send", address["validator"], address["alice"], "5unibi,6uusdc")
tx("store", "wasm", "store", WASM, gas="20000000")
tx(
    "instantiate", "wasm", "instantiate", "1", '{"count": 7}',
    "--label", "a6 counter", "--admin", address["validator"],
)
listing = cli("q", "wasm", "list-contract-by-code", "1", "--node", RPC, "--output", "json")
contract = json.loads(listing)["contracts"][0]
tx("execute", "wasm", "execute", contract, '{"increment": {}}')
tx("delegate", "staking", "delegate", valoper, "1000000unibi", sender="alice")
tx("unbond", "staking", "unbond", valoper, "400000unibi", sender="alice")
tx(
    "failed", "bank", "send", address["alice"], address["validator"],
    "9999999999999999uusdc", sender="alice",
)
proposal = HOME / "proposal.json"
proposal.write_text(json.dumps({
    "messages": [], "metadata": "", "title": "a6", "summary": "a proposal",
    "deposit": "10000000unibi",
}))
tx("proposal", "gov", "submit-proposal", str(proposal))
(HOME / "txs.json").write_text(
    json.dumps({"txs": txs, "contract": contract, "valoper": valoper, **address}, indent=1)
)
print((HOME / "txs.json").read_text())
