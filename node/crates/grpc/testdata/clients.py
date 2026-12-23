#!/usr/bin/env python3
"""Uses nibirud through gRPC and REST like our apps, next to a Go node.

  clients.py NIBID NIBIRUD CLIENTS CONTRACT.wasm HOME

CLIENTS is `go build ./node/crates/grpc/testdata/clients`, the calls of
sai-keeper and Heart Monitor. This script makes the web app's REST calls itself.
CONTRACT is evm/precompile/test/hello_world_counter.wasm. Replaces HOME, which
holds two throwaway localnets with the same genesis. One line for each call says
whether the answers are equal: all but hashes, heights and times. The nodes stop
at the end.
"""

import base64
import json
import re
import shutil
import subprocess
import sys
import time
import urllib.error
import urllib.request
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
from typing import Any

NIBID, NIBIRUD, CLIENTS, WASM = sys.argv[1:5]
HOME = Path(sys.argv[5]).resolve()
CHAIN = "nibiru-localnet-0"
KEYRING = ("--keyring-backend", "test")
NODES = {"go": 48000, "rust": 49000}
RPC, GRPC, REST = 657, 90, 317
RECIPIENT = "nibi1zaavvzxez0elundtn32qnk9lkm8kmcsz44g7xl"
# These differ between two runs of the same node.
VOLATILE = {"height", "timestamp", "txhash", "time", "signature", "signatures"}


def run(*args: Any) -> str:
    done = subprocess.run(
        [str(a) for a in args], capture_output=True, text=True, timeout=60
    )
    if done.returncode:
        raise SystemExit(f"{args[:4]}\n{(done.stderr or done.stdout)[:2000]}")
    return done.stdout or done.stderr


def make_homes() -> str:
    """Returns the address of the validator."""
    shutil.rmtree(HOME, ignore_errors=True)
    go = ("--home", HOME / "go")
    run(NIBID, "init", "clients", "--chain-id", CHAIN, *go)
    run(NIBID, "keys", "add", "validator", *KEYRING, *go)
    owner = run(NIBID, "keys", "show", "validator", "-a", *KEYRING, *go).strip()
    for address in (owner, run(CLIENTS, "address").strip()):
        coins = "10000000000000unibi,10000000000000uusdc"
        run(NIBID, "genesis", "add-genesis-account", address, coins, *go)
    path = HOME / "go/config/genesis.json"
    genesis = json.loads(path.read_text())
    genesis["app_state"]["sudo"]["sudoers"]["root"] = owner
    genesis["app_state"]["bank"]["denom_metadata"] = [{
        "description": "A test coin", "base": "uusdc", "display": "usdc",
        "name": "USDC", "symbol": "USDC", "uri": "", "uri_hash": "",
        "denom_units": [
            {"denom": "uusdc", "exponent": 0, "aliases": []},
            {"denom": "usdc", "exponent": 6, "aliases": []},
        ],
    }]
    path.write_text(json.dumps(genesis))
    stake = ("validator", "900000000unibi", "--chain-id", CHAIN)
    run(NIBID, "genesis", "gentx", *stake, *KEYRING, *go)
    run(NIBID, "genesis", "collect-gentxs", *go)
    config = HOME / "go/config/config.toml"
    fast = 'timeout_commit = "200ms"'
    config.write_text(re.sub(r'timeout_commit = "\w+"', fast, config.read_text()))
    app = HOME / "go/config/app.toml"
    rest = f'"tcp://127.0.0.1:{NODES["go"] + REST}"'
    app.write_text(re.sub(r'"tcp://[^"]*:1317"', rest, app.read_text()))

    # What nibirud needs changed in a home that `nibid init` made.
    rust = HOME / "rust/config"
    rust.mkdir(parents=True)
    key = path.parent / "priv_validator_key.json"
    shutil.copy(key, rust)
    genesis = json.loads(path.read_text())
    public = json.loads(key.read_text())["pub_key"]
    genesis["validators"] = [{"pub_key": public, "power": "900", "name": ""}]
    (rust / "genesis.json").write_text(json.dumps(genesis))
    base = NODES["rust"]
    (rust / "config.toml").write_text(
        f"[rpc]\nladdr = 'tcp://127.0.0.1:{base + RPC}'\n"
        "[consensus]\ntimeout_commit = '200ms'\n"
    )
    (rust / "app.toml").write_text(
        f"[grpc]\naddress = '127.0.0.1:{base + GRPC}'\n"
        f"[api]\naddress = 'tcp://127.0.0.1:{base + REST}'\n"
        f"[json-rpc]\naddress = '127.0.0.1:{base + 545}'\n"
    )
    return run(NIBID, "keys", "show", "validator", "--bech", "val", "-a", *KEYRING, *go).strip()


def start(node: str) -> subprocess.Popen:
    base = NODES[node]
    command = [NIBIRUD, HOME / "rust"]
    if node == "go":
        command = [
            *(NIBID, "start", "--home", HOME / "go", "--log_level", "error"),
            *("--rpc.laddr", f"tcp://127.0.0.1:{base + RPC}"),
            *("--p2p.laddr", f"tcp://127.0.0.1:{base + 656}"),
            *("--grpc.enable", "--grpc.address", f"127.0.0.1:{base + GRPC}"),
            *("--api.enable", "--grpc-web.enable=false", "--json-rpc.enable=false"),
            *("--minimum-gas-prices", "0unibi", "--pruning", "nothing"),
        ]
    log = open(HOME / f"{node}.log", "w")
    return subprocess.Popen([str(a) for a in command], stdout=log, stderr=subprocess.STDOUT)


def rest(node: str, path: str, body: Any = None) -> Any:
    url = f"http://127.0.0.1:{NODES[node] + REST}{path}"
    data = None if body is None else json.dumps(body).encode()
    try:
        with urllib.request.urlopen(url, data, timeout=10) as response:
            return json.load(response)
    except urllib.error.HTTPError as e:
        return {"status": e.code, "body": json.load(e)}


def wait_for_blocks(node: str) -> None:
    for _ in range(200):
        try:
            block = rest(node, "/cosmos/base/tendermint/v1beta1/blocks/latest")
            if int(block["block"]["header"]["height"]) > 1:
                return
        except (OSError, KeyError):
            pass
        time.sleep(0.2)
    raise SystemExit(f"the {node} node makes no blocks, see {HOME / node}.log")


def web_app(node: str, made: dict[str, Any]) -> dict[str, Any]:
    contract, wasm = made["contract"], "/cosmwasm/wasm/v1/contract"
    blocks = "/cosmos/base/tendermint/v1beta1"
    query = base64.b64encode(b'{"count": {}}').decode()
    latest = rest(node, f"{blocks}/blocks/latest")
    height = latest["block"]["header"]["height"]
    info = rest(node, f"{blocks}/node_info")
    balances = f"/cosmos/bank/v1beta1/balances/{RECIPIENT}"
    first = rest(node, f"{balances}?pagination.limit=1")
    key = urllib.request.quote((first.get("pagination") or {}).get("next_key") or "", safe="")
    return {
        "account": rest(node, f"/cosmos/auth/v1beta1/accounts/{made['sender']}"),
        "balances": rest(node, balances),
        "balances, first page": first,
        "balances, next page": rest(node, f"{balances}?pagination.key={key}"),
        "transaction": rest(node, f"/cosmos/tx/v1beta1/txs/{made['hash']}"),
        "simulate": rest(node, "/cosmos/tx/v1beta1/simulate", {"tx_bytes": made["tx"]}),
        "contract": rest(node, f"{wasm}/{contract}"),
        "contract, not one": rest(node, f"{wasm}/{made['sender']}"),
        "contract, smart query": rest(node, f"{wasm}/{contract}/smart/{query}"),
        "contract, state": rest(node, f"{wasm}/{contract}/state?pagination.limit=1"),
        "node_info": [sorted(info), info["default_node_info"]["network"]],
        "latest block": [sorted(latest), sorted(latest["block"]["header"])],
        "block by height": rest(node, f"{blocks}/blocks/{height}")["block"]["header"]["chain_id"],
        "an unknown path": rest(node, "/cosmos/no/such/path"),
    }


def use(node: str, validator: str) -> dict[str, Any]:
    target = f"127.0.0.1:{NODES[node] + GRPC}"
    text = run(CLIENTS, target, WASM, RECIPIENT, validator)
    lines = [json.loads(line) for line in text.splitlines()]
    answers = {f"gRPC {a.pop('name')}": a.get("shown", a) for a in lines}
    made = answers.pop("gRPC for REST") | {"sender": run(CLIENTS, "address").strip()}
    answers |= {f"REST {k}": v for k, v in web_app(node, made).items()}
    return {k: comparable(v, made) for k, v in answers.items()}


def comparable(value: Any, made: dict[str, Any]) -> Any:
    if isinstance(value, dict):
        kept = {k: v for k, v in value.items() if k not in VOLATILE}
        if value.get("key") == "signature":  # an event's attribute
            kept.pop("value")
        return {k: comparable(v, made) for k, v in kept.items()}
    if isinstance(value, list):
        return [comparable(v, made) for v in value]
    if isinstance(value, str) and made["contract"]:
        return value.replace(made["contract"], "CONTRACT").replace(made["hash"], "HASH")
    return value


def differences(go: Any, rust: Any, at: str = "") -> list[str]:
    """Where two answers differ, one line for each place."""
    if isinstance(go, dict) and isinstance(rust, dict) and go.keys() == rust.keys():
        return [d for k in go for d in differences(go[k], rust[k], f"{at}.{k}")]
    if isinstance(go, list) and isinstance(rust, list) and len(go) == len(rust):
        pairs = enumerate(zip(go, rust))
        return [d for i, (g, r) in pairs for d in differences(g, r, f"{at}[{i}]")]
    if go == rust:
        return []
    return [f"{at}\n      go   {json.dumps(go)[:600]}\n      rust {json.dumps(rust)[:600]}"]


begin = time.monotonic()
validator = make_homes()
nodes = [start(node) for node in NODES]
try:
    for node in NODES:
        wait_for_blocks(node)
    with ThreadPoolExecutor() as pool:
        go, rust = pool.map(lambda node: use(node, validator), NODES)
finally:
    for process in nodes:
        process.terminate()
    codes = [process.wait(timeout=30) for process in nodes]
failures = 0
for name in go | rust:
    found = differences(go.get(name), rust.get(name))
    failures += bool(found)
    print(f"{'DIFFERENT' if found else 'same'}  {name}")
    for line in found[:6]:
        print(f"    {line}")
if codes[1]:
    failures += 1
    print(f"nibirud ended with {codes[1]}")
print(f"{failures} of {len(go | rust)} different, {time.monotonic() - begin:.0f} s")
sys.exit(failures > 0)
