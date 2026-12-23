#!/usr/bin/env python3
"""Start a Go node with one of everything our apps query, then leave it running.
Its next block comes 25 seconds after this script ends.

  localnet.py NIBID HOME CONTRACT.wasm

Ports: RPC 47657, REST 47317, gRPC 47090. Everything in HOME is replaced. The
node's PID is in HOME/pid, and the names that go_test.rs uses in HOME/txs.json.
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
    for _ in range(400):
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
doc["app_state"]["bank"]["denom_metadata"] = [{
    "description": "A <test> & \u00e9", "base": "uusdc", "display": "usdc", "name": "USDC",
    "symbol": "USDC", "uri": "", "uri_hash": "",
    "denom_units": [
        {"denom": "uusdc", "exponent": 0, "aliases": []},
        {"denom": "usdc", "exponent": 6, "aliases": ["dollar"]},
    ],
}]
genesis.write_text(json.dumps(doc))
cli("genesis", "gentx", "validator", "900000000unibi", "--chain-id", CHAIN, *KEYRING)
cli("genesis", "collect-gentxs")

app = HOME / "config/app.toml"
app.write_text(re.sub(r'"tcp://[^"]*:1317"', '"tcp://127.0.0.1:47317"', app.read_text()))


def set_commit_timeout(value):
    path = HOME / "config/config.toml"
    line = f'timeout_commit = "{value}"'
    path.write_text(re.sub(r'timeout_commit = "[^"]*"', line, path.read_text()))


# Fast blocks keep this script short.
set_commit_timeout("300ms")

log = open(HOME / "log", "w")
START = [
    NIBID, "start", "--home", str(HOME), "--pruning", "nothing",
    "--rpc.laddr", "tcp://127.0.0.1:47657", "--p2p.laddr", "tcp://127.0.0.1:47656",
    "--grpc.enable", "--grpc.address", "127.0.0.1:47090", "--api.enable",
    "--grpc-web.enable=false", "--json-rpc.enable=false", "--log_level", "error",
]


def start():
    node = subprocess.Popen(
        START, stdout=log, stderr=subprocess.STDOUT, start_new_session=True
    )
    (HOME / "pid").write_text(str(node.pid))
    return node


def height():
    if node.poll() is not None:
        raise SystemExit((HOME / "log").read_text()[-3000:])
    return int(rpc("/status")["sync_info"]["latest_block_height"])


node = start()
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
# The genesis has contracts of its own.
listing = cli("q", "wasm", "list-code", "--node", RPC, "--output", "json")
code = json.loads(listing)["code_infos"][-1]["code_id"]
tx(
    "instantiate", "wasm", "instantiate", code, '{"count": 7}',
    "--label", "a6 counter", "--admin", address["validator"],
)
listing = cli("q", "wasm", "list-contract-by-code", code, "--node", RPC, "--output", "json")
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
    "messages": [], "metadata": "a6", "title": "a6", "summary": "a proposal",
    "deposit": "10000000unibi",
}))
tx("funtoken", "evm", "create-funtoken", "--bank-denom", "uusdc", gas="8000000")
tx("proposal", "gov", "submit-proposal", str(proposal))


def signed(amount, sequence):
    """An encoded transaction that nobody has sent."""
    common = ("--chain-id", CHAIN, "--node", RPC, *KEYRING)
    unsigned = cli(
        "tx", "bank", "send", address["alice"], address["validator"], amount,
        "--generate-only", "--gas", "200000", "--fees", "20000unibi", *common,
    )
    (HOME / "unsigned.json").write_text(unsigned)
    made = cli(
        "tx", "sign", str(HOME / "unsigned.json"), "--from", "alice", "--offline",
        "--account-number", account["account_number"], "--sequence", str(sequence), *common,
    )
    (HOME / "signed.json").write_text(made)
    return cli("tx", "encode", str(HOME / "signed.json")).strip()


def find_account():
    url = f"http://127.0.0.1:47317/cosmos/auth/v1beta1/accounts/{address['alice']}"
    with urllib.request.urlopen(url, timeout=3) as response:
        return json.load(response)["account"]


account = wait("the REST server", find_account)
sequence = int(account["sequence"])
sign = {
    "good": signed("1unibi", sequence),
    "poor": signed("9999999999999999uusdc", sequence),
    "stale": signed("1unibi", 0),
}

# The height must stand still, so that two answers can be compared. A node that has
# just started cannot answer contract queries before its first block.
node.terminate()
node.wait()
set_commit_timeout("25s")
node = start()
restarted = wait("the restart", height)
wait("one more block", lambda: height() > restarted)

(HOME / "txs.json").write_text(
    json.dumps({"txs": txs, "signed": sign, "contract": contract, "valoper": valoper, **address}, indent=1)
)
print((HOME / "txs.json").read_text())
