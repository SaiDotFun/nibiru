#!/usr/bin/env python3
"""Uses nibirud through gRPC and REST like our apps, next to a Go node.

  clients.py NIBID NIBIRUD CLIENTS SEED CONTRACT.wasm CHAIN HOME

CLIENTS is `go build ./node/crates/grpc/testdata/clients`, the calls of
sai-keeper and Heart Monitor. This script makes the web app's REST calls itself.
CONTRACT is evm/precompile/test/hello_world_counter.wasm. CHAIN has `go`, the
home of a stopped Go localnet whose modules are contracts, and `trace`, the same
chain exported for nibiru-node-replay. SEED writes that chain into nibirud's
stores. Replaces HOME, where both nodes go on from that chain. One line for each
call says whether the answers are equal: all but hashes, heights and times. The
nodes stop at the end.

In some runs "undelegate" differs by 30 gas: its record holds the block's time,
whose nanoseconds take one byte less below 268435456.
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

NIBID, NIBIRUD, CLIENTS, SEED, WASM = sys.argv[1:6]
CHAIN, HOME = (Path(p).resolve() for p in sys.argv[6:8])
NODES = {"go": 48000, "rust": 49000}
RPC, GRPC, REST = 657, 90, 317
# From here to 16383 a height has two bytes in a record, so that both nodes count
# the same gas for it.
FIRST = 128
RECIPIENT = "nibi1zaavvzxez0elundtn32qnk9lkm8kmcsz44g7xl"
# These differ between two runs of the same node.
VOLATILE = {
    *("height", "block_height", "creation_height", "completion_time", "time"),
    *("timestamp", "txhash", "signature", "signatures"),
}
TIME = re.compile(r"\d{4}-\d\d-\d\dT[\d:.]+Z")


def run(*args: Any) -> str:
    done = subprocess.run(
        [str(a) for a in args], capture_output=True, text=True, timeout=60
    )
    if done.returncode:
        raise SystemExit(f"{args[:4]}\n{(done.stderr or done.stdout)[:2000]}")
    return done.stdout or done.stderr


def make_homes() -> None:
    shutil.rmtree(HOME, ignore_errors=True)
    shutil.copytree(CHAIN / "go", HOME / "go")
    rust = HOME / "rust/config"
    rust.mkdir(parents=True)
    for name in ("genesis.json", "priv_validator_key.json"):
        shutil.copy(HOME / "go/config" / name, rust)
    base = NODES["rust"]
    (rust / "config.toml").write_text(
        f"[rpc]\nladdr = 'tcp://127.0.0.1:{base + RPC}'\n"
        "[consensus]\ntimeout_commit = '300ms'\n"
    )
    (rust / "app.toml").write_text(
        f"[grpc]\naddress = '127.0.0.1:{base + GRPC}'\n"
        f"[api]\naddress = 'tcp://127.0.0.1:{base + REST}'\n"
    )
    app = HOME / "go/config/app.toml"
    rest = f'"tcp://127.0.0.1:{NODES["go"] + REST}"'
    app.write_text(re.sub(r'"tcp://[^"]*:1317"', rest, app.read_text()))


def key(*form: str) -> str:
    where = ("--keyring-backend", "test", "--home", HOME / "go")
    return run(NIBID, "keys", "show", "node0", "-a", *form, *where).strip()


def fund(node: str, address: str) -> None:
    coins = "1000000000unibi"
    url = f"tcp://127.0.0.1:{NODES[node] + RPC}"
    run(
        *(NIBID, "tx", "bank", "send", "node0", address, coins, "--node", url),
        *("--chain-id", "nibiru-localnet-0", "--keyring-backend", "test"),
        *("--home", HOME / "go", "--fees", "30000unibi", "-y"),
    )
    for _ in range(50):
        found = rest(node, f"/cosmos/bank/v1beta1/balances/{address}")
        if found.get("balances"):
            # The next block pays the fee out. Until then, a transfer finds a
            # balance in the fee collector and costs less gas.
            wait_for_blocks(node, height(node) + 2)
            return
        time.sleep(0.2)
    raise SystemExit(f"the {node} node does not pay {address}")


def start(node: str, *options: str) -> subprocess.Popen:
    base = NODES[node]
    command = [NIBIRUD, HOME / "rust"]
    if node == "go":
        command = [
            *(NIBID, "start", "--home", HOME / "go", "--log_level", "error"),
            *("--rpc.laddr", f"tcp://127.0.0.1:{base + RPC}"),
            *("--p2p.laddr", f"tcp://127.0.0.1:{base + 656}"),
            *("--grpc.enable", "--grpc.address", f"127.0.0.1:{base + GRPC}"),
            *("--api.enable", "--grpc-web.enable=false", "--json-rpc.enable=false"),
            *("--minimum-gas-prices", "0unibi", "--pruning", "nothing", *options),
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


def height(node: str) -> int:
    block = rest(node, "/cosmos/base/tendermint/v1beta1/blocks/latest")
    return int(block["block"]["header"]["height"])


def wait_for_blocks(node: str, wanted: int) -> None:
    for _ in range(250):
        try:
            if height(node) >= wanted:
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


def use(node: str, validator: str, owner: str) -> dict[str, Any]:
    sender = run(CLIENTS, "address").strip()
    fund(node, sender)
    coins = rest(node, f"/cosmos/bank/v1beta1/balances/{owner}")["balances"]
    denom = next(c["denom"] for c in coins if c["denom"].startswith("erc20/"))
    target = f"127.0.0.1:{NODES[node] + GRPC}"
    text = run(CLIENTS, target, WASM, RECIPIENT, validator, denom)
    lines = [json.loads(line) for line in text.splitlines()]
    answers = {f"gRPC {a.pop('name')}": a.get("shown", a) for a in lines}
    # The time when the coins are free, encoded.
    for found, part in (("simulate", "result"), ("GetTx", "tx_response")):
        answers[f"gRPC undelegate, {found}"].get(part, {}).pop("data", None)
    made = answers.pop("gRPC for REST") | {"sender": sender}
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
    if isinstance(value, str):
        value = value.replace(made["hash"], "HASH")
        value = value.replace(made["contract"] or "no contract", "CONTRACT")
        return TIME.sub("TIME", value)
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


def main() -> None:
    begin = time.monotonic()
    make_homes()
    owner, validator = key(), key("--bech", "val")
    nodes = [start("go")]
    try:
        wait_for_blocks("go", FIRST)
        print(run(SEED, CHAIN / "trace", f"http://127.0.0.1:{NODES['go'] + RPC}", HOME / "rust").strip())
        nodes.append(start("rust"))
        wait_for_blocks("rust", FIRST)
        with ThreadPoolExecutor() as pool:
            go, rust = pool.map(lambda node: use(node, validator, owner), NODES)
    finally:
        for process in nodes:
            process.terminate()
        codes = [process.wait(timeout=30) for process in nodes]
    failures = 0
    for name in go | rust:
        found = differences(go.get(name), rust.get(name))
        failures += bool(found)
        refused = isinstance(go.get(name), dict) and go[name].keys() & {"error", "status"}
        result = "DIFFERENT" if found else "same error" if refused else "same"
        print(f"{result}  {name}")
        for line in found[:6]:
            print(f"    {line}")
    if codes[1:] != [0]:
        failures += 1
        print(f"nibirud ended with {codes[1:]}")
    print(f"{failures} of {len(go | rust)} different, {time.monotonic() - begin:.0f} s")
    sys.exit(failures > 0)


if __name__ == "__main__":
    main()
