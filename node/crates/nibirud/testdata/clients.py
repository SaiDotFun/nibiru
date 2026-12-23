#!/usr/bin/env python3
"""Uses nibirud with the clients of our apps, next to a Go node.

  clients.py NIBID NIBIRUD SDK HOME

SDK is a folder where `bun add @nibiruchain/nibijs` ran. Needs `cast` and `bun`.
Replaces HOME, which holds two throwaway localnets with the same genesis. Each
step runs on both, and one line says whether the answers are equal: all but
hashes, heights and times. The nodes stop at the end.
"""

import json
import re
import shutil
import subprocess
import sys
import time
import urllib.request
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
from typing import Any

NIBID, NIBIRUD = sys.argv[1:3]
SDK, HOME = (Path(p).resolve() for p in sys.argv[3:5])
HERE = Path(__file__).resolve().parent
WASM = HERE.parents[3] / "x/wasm/testdata/hackatom.wasm"
CHAIN = "nibiru-localnet-0"
KEYRING = ("--keyring-backend", "test")
CAST_KEY = "0x" + "07" * 32  # throwaway
# Emits a log with topic 0xaa and returns 42. The first 12 bytes deploy it.
CODE = "0x6011600c60003960116000f3" + "602a600052" + "60aa60206000a1" + "60206000f3"
SAY = "0x" + "09" * 20
NODES = {"go": 48000, "rust": 49000}

failures = 0
Answers = dict[str, Any]


def run(*args: Any, cwd: Path | None = None) -> str:
    done = subprocess.run(
        [str(a) for a in args], capture_output=True, text=True, cwd=cwd, timeout=60
    )
    if done.returncode:
        # Without the help that nibid adds to an error.
        why = (done.stderr or done.stdout).split("\nUsage:")[0]
        raise RuntimeError(why.strip()[:900])
    return done.stdout or done.stderr


def url(node: str, server: int) -> str:
    return f"http://127.0.0.1:{NODES[node] + server}"


RPC, ETH = 657, 545


def report(name: str, answers: Answers) -> None:
    global failures
    if answers["go"] == answers["rust"] and "error" not in str(answers["go"])[:9]:
        print(f"same       {name}: {json.dumps(answers['go'])[:90]}")
        return
    failures += 1
    print(f"DIFFERENT  {name}")
    for node, answer in answers.items():
        print(f"    {node:5}{json.dumps(answer)[:900]}")


def step(name: str, ask) -> Answers:
    """Asks both nodes at the same time."""

    def answer(node: str) -> Any:
        try:
            return ask(node)
        except Exception as e:  # a failed step must not hide the later ones
            return {"error": str(e)}

    with ThreadPoolExecutor() as pool:
        answers = dict(zip(NODES, pool.map(answer, NODES)))
    report(name, answers)
    return answers


def make_homes() -> str:
    """Returns the address of the Go client's key."""
    shutil.rmtree(HOME, ignore_errors=True)
    go = ("--home", HOME / "go")
    run(NIBID, "init", "clients", "--chain-id", CHAIN, *go)
    run(NIBID, "keys", "add", "validator", *KEYRING, *go)
    owner = run(NIBID, "keys", "show", "validator", "-a", *KEYRING, *go).strip()
    cast = run("cast", "wallet", "address", CAST_KEY).strip()
    found = re.search(r"nibi1\w+", run(NIBID, "debug", "addr", cast[2:], *go))
    assert found
    cosmjs = run("bun", "clients.ts", "address", cwd=SDK).strip()
    for address in (owner, found[0], cosmjs):
        coins = "10000000000000unibi"
        run(NIBID, "genesis", "add-genesis-account", address, coins, *go)
    path = HOME / "go/config/genesis.json"
    genesis = json.loads(path.read_text())
    genesis["app_state"]["sudo"]["sudoers"]["root"] = owner
    path.write_text(json.dumps(genesis))
    stake = ("validator", "900000000unibi", "--chain-id", CHAIN)
    run(NIBID, "genesis", "gentx", *stake, *KEYRING, *go)
    run(NIBID, "genesis", "collect-gentxs", *go)
    config = HOME / "go/config/config.toml"
    text = re.sub(
        r'timeout_commit = "\w+"', 'timeout_commit = "200ms"', config.read_text()
    )
    config.write_text(text)

    # What nibirud needs changed in a home that `nibid init` made.
    rust = HOME / "rust/config"
    rust.mkdir(parents=True)
    key = path.parent / "priv_validator_key.json"
    shutil.copy(key, rust)
    genesis = json.loads(path.read_text())
    public = json.loads(key.read_text())["pub_key"]
    # It does not run the genesis transactions that make the validator.
    genesis["validators"] = [{"pub_key": public, "power": "900", "name": ""}]
    (rust / "genesis.json").write_text(json.dumps(genesis))
    base = NODES["rust"]
    (rust / "config.toml").write_text(
        f"[rpc]\nladdr = 'tcp://127.0.0.1:{base + RPC}'\n"
        "[consensus]\ntimeout_commit = '200ms'\n"
    )
    (rust / "app.toml").write_text(
        f"[grpc]\naddress = '127.0.0.1:{base + 90}'\n"
        f"[api]\naddress = 'tcp://127.0.0.1:{base + 17}'\n"
        f"[json-rpc]\nenable = true\naddress = '127.0.0.1:{base + ETH}'\n"
        f"ws-address = '127.0.0.1:{base + 546}'\n"
    )
    return owner


def start(node: str) -> subprocess.Popen:
    base = NODES[node]
    command = [NIBIRUD, HOME / "rust"]
    if node == "go":
        command = [
            *(NIBID, "start", "--home", HOME / "go", "--log_level", "error"),
            *("--rpc.laddr", f"tcp://127.0.0.1:{base + RPC}"),
            *("--p2p.laddr", f"tcp://127.0.0.1:{base + 656}"),
            *("--grpc.address", f"127.0.0.1:{base + 90}"),
            *("--api.enable=false", "--grpc-web.enable=false"),
            *("--minimum-gas-prices", "0unibi", "--json-rpc.enable"),
            *("--json-rpc.address", f"127.0.0.1:{base + ETH}"),
            *("--json-rpc.ws-address", f"127.0.0.1:{base + 546}"),
        ]
    log = open(HOME / f"{node}.log", "w")
    return subprocess.Popen(
        [str(a) for a in command], stdout=log, stderr=subprocess.STDOUT
    )


def wait_for_blocks(node: str) -> None:
    for _ in range(150):
        try:
            with urllib.request.urlopen(url(node, RPC) + "/status", timeout=2) as r:
                info = json.load(r)["result"]["sync_info"]
            if int(info["latest_block_height"]) > 1:
                return
        except OSError:
            pass
        time.sleep(0.2)
    raise SystemExit(f"the {node} node makes no blocks, see {HOME / node}.log")


def cast(node: str, command: str, *args: str) -> str:
    return run("cast", command, "--rpc-url", url(node, ETH), *args).strip()


def receipt(text: str) -> Any:
    found = json.loads(text)
    names = ("status", "type", "gasUsed", "effectiveGasPrice", "to", "contractAddress")
    logs = [{k: log[k] for k in ("address", "topics", "data")} for log in found["logs"]]
    return {**{name: found.get(name) for name in names}, "logs": logs}


def use_cast() -> None:
    key = ("--private-key", CAST_KEY, "--json")
    hashes = {}

    def send(node: str, *args: str) -> Any:
        try:
            text = cast(node, "send", *key, *args)
        except RuntimeError as e:
            # It names the transaction if only the wait for it failed.
            if sent := re.search(r"0x[0-9a-f]{64}", str(e)):
                hashes[node] = sent[0]
            raise
        hashes[node] = json.loads(text)["transactionHash"]
        return receipt(text)

    step("cast chain-id", lambda n: cast(n, "chain-id"))
    step("cast gas-price", lambda n: cast(n, "gas-price"))
    step("cast send, a transfer", lambda n: send(n, "--value", "5000000000000", SAY))
    step("cast balance", lambda n: cast(n, "balance", SAY))
    step("cast nonce", lambda n: cast(n, "nonce", address))
    made = step("cast send --create", lambda n: send(n, "--create", CODE))["go"]
    contract = made.get("contractAddress") or SAY
    step("cast code", lambda n: cast(n, "code", contract))
    step("cast call", lambda n: cast(n, "call", contract))
    step("cast send, a call", lambda n: send(n, contract))
    step("cast receipt", lambda n: receipt(cast(n, "receipt", "--json", hashes[n])))

    def logs(node: str) -> Any:
        found = cast(node, "logs", "--json", "--from-block", "1", "--address", contract)
        return [[log["topics"], log["data"]] for log in json.loads(found)]

    step("cast logs", logs)


def use_cosmjs(recipient: str) -> None:
    def ask(node: str) -> dict[str, Any]:
        done = subprocess.run(
            ["bun", "clients.ts", url(node, RPC), str(WASM), recipient],
            cwd=SDK,
            capture_output=True,
            text=True,
            timeout=60,
        )
        lines = [json.loads(line) for line in done.stdout.splitlines()]
        steps = {line.pop("name"): line.get("shown", line) for line in lines}
        return steps or {"start": {"error": done.stderr[-900:]}}

    with ThreadPoolExecutor() as pool:
        answers = dict(zip(NODES, pool.map(ask, NODES)))
    for name in answers["go"] | answers["rust"]:
        report(f"CosmJS, {name}", {n: a.get(name) for n, a in answers.items()})


def use_nibid(owner: str) -> None:
    def cli(node: str, *args: str) -> Any:
        where = ("--node", url(node, RPC), "--home", str(HOME / "go"))
        form = () if args == ("status",) else ("--output", "json")
        text = run(NIBID, *args, *where, *form)
        return json.loads(text[text.index("{") :])

    hashes = {}
    price = ("--gas", "auto", "--gas-adjustment", "1.5", "--gas-prices", "0.1unibi")
    signing = ("--chain-id", CHAIN, *KEYRING, "-y", *price)

    def send(node: str) -> Any:
        sent = cli(node, "tx", "bank", "send", owner, TO, "9unibi", *signing)
        hashes[node] = sent["txhash"]
        return {name: sent[name] for name in ("code", "codespace", "raw_log")}

    def tx(node: str) -> Any:
        for left in reversed(range(20)):
            try:
                found = cli(node, "q", "tx", hashes[node])
                return {k: found[k] for k in ("code", "gas_used", "gas_wanted")}
            except RuntimeError:
                if not left:
                    raise
                time.sleep(0.2)

    def account(node: str) -> Any:
        found = cli(node, "q", "account", owner)
        return found.get("base_account", found)

    step("nibid tx bank send", send)
    step("nibid q tx", tx)
    step("nibid q bank balances", lambda n: cli(n, "q", "bank", "balances", TO))
    step("nibid q account", account)
    step("nibid q wasm list-code", lambda n: cli(n, "q", "wasm", "list-code"))
    step("nibid status", lambda n: cli(n, "status")["NodeInfo"]["network"])


TO = "nibi1zaavvzxez0elundtn32qnk9lkm8kmcsz44g7xl"
shutil.copy(HERE / "clients.ts", SDK)
address = run("cast", "wallet", "address", CAST_KEY).strip()
begin = time.monotonic()
owner = make_homes()
nodes = [start(node) for node in NODES]
try:
    for node in NODES:
        wait_for_blocks(node)
    use_cast()
    use_cosmjs(TO)
    use_nibid(owner)
finally:
    for process in nodes:
        process.terminate()
    codes = [process.wait(timeout=30) for process in nodes]
if codes[1]:
    failures += 1
    print(f"nibirud ended with {codes[1]}")
print(f"{failures} different, {time.monotonic() - begin:.0f} s")
sys.exit(failures > 0)
