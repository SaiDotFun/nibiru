#!/usr/bin/env python3
"""Lets nibirud follow Go validators, and compares every block.

  follow.py NIBID NIBIRUD SEED FLAT_IMPORT START HOME [--control]

NIBID has the flat store and all eight module contracts, and its IBC module does not
write the localhost client at the start of each block, because nibirud has no
IBC module. SEED is the example of this crate, FLAT_IMPORT Go's command.
START is a stopped localnet: the validators' homes in node*/nibid, the key node0
in the first, and in trace what `replay/export` recorded there. Needs `cast`.
Replaces HOME. Run it in its own network.

START has at least three validators, and epochs of seconds with inflation on, so that
several end in the run. The traffic changes the validators and their powers.

With --control, NIBID is a build that does write that record. Then nibirud must
end with 1 at the first header whose hash it checks.
"""

import base64
import json
import re
import shutil
import subprocess
import sys
import time
import urllib.request
from pathlib import Path
from typing import Any

CONTROL = sys.argv[-1] == "--control"
NIBID, NIBIRUD, SEED, FLAT_IMPORT, START, HOME = (
    Path(p).resolve() for p in sys.argv[1:7]
)
WASM = Path(__file__).resolve().parents[4] / "x/wasm/testdata/hackatom.wasm"
CHAIN = "nibiru-localnet-0"
KEYRING = ("--keyring-backend", "test")
CAST_KEY = "0x" + "07" * 32  # throwaway
# Emits a log with topic 0xaa and returns 42. The first 12 bytes deploy it.
CODE = "0x6011600c60003960116000f3602a60005260aa60206000a160206000f3"
SAY = "0x" + "09" * 20
ED25519 = "/cosmos.crypto.ed25519.PubKey"
TO = "nibi1zaavvzxez0elundtn32qnk9lkm8kmcsz44g7xl"
# Below the ports that Linux gives to outgoing connections.
NODES = {"go": 28000, "rust": 29000}
GO, RUST = HOME / "go0", HOME / "rust"
STARTS = sorted(START.glob("node*/nibid"))

failures = 0
sent = 0


def check(ok: Any, what: str) -> None:
    global failures
    print(f"{'ok  ' if ok else 'FAIL'} {what}", flush=True)
    failures += not ok


def run(*args: Any) -> str:
    done = subprocess.run([str(a) for a in args], capture_output=True, text=True)
    if done.returncode:
        raise SystemExit(f"{args[:4]}: {(done.stderr or done.stdout)[-900:]}")
    return done.stdout or done.stderr


def ask(node: str, call: str) -> Any:
    with urllib.request.urlopen(
        f"http://127.0.0.1:{NODES[node] + 657}/{call}", timeout=5
    ) as answer:
        return json.load(answer)["result"]


def height(node: str) -> int:
    return int(ask(node, "status")["sync_info"]["latest_block_height"])


def wait(what: str, test, seconds: float = 30) -> Any:
    end = time.monotonic() + seconds
    while time.monotonic() < end:
        try:
            if result := test():
                return result
        except OSError:
            pass
        time.sleep(0.1)
    raise SystemExit(f"FAIL no {what} in {seconds} s, see the logs in {HOME}")


def peers(but: int | None = None) -> str:
    """The Go nodes, without one."""
    return ",".join(
        run(NIBID, "node", "bft", "show-node-id", "--home", home).strip()
        + f"@127.0.0.1:{NODES['go'] + 100 * i + 656}"
        for i, home in enumerate(STARTS)
        if i != but
    )


def make_go_homes() -> None:
    """They stopped at different heights. A block that one ran on IAVL and another
    on the flat store has two hashes, so all go on from the first one's data."""
    signed = "priv_validator_state.json"
    data = GO / "data"
    for i, start in enumerate(STARTS):
        home = HOME / f"go{i}"
        shutil.copytree(start, home)
        if i == 0:
            print(run(FLAT_IMPORT, "-source", data, "-dest", data).strip())
        else:
            shutil.rmtree(home / "data")
            shutil.copytree(data, home / "data")
            shutil.copy(start / "data" / signed, home / "data")


def start_go(i: int) -> subprocess.Popen:
    base = NODES["go"] + 100 * i
    home = HOME / f"go{i}"
    command = [
        *(NIBID, "start", "--home", home, "--flat-store", "--log_level", "error"),
        *("--rpc.laddr", f"tcp://127.0.0.1:{base + 657}"),
        *("--p2p.laddr", f"tcp://127.0.0.1:{base + 656}"),
        *("--p2p.persistent_peers", peers(but=i)),
        *("--grpc.address", f"127.0.0.1:{base + 90}"),
        *("--api.enable=false", "--grpc-web.enable=false"),
        *("--minimum-gas-prices", "0unibi", "--json-rpc.enable"),
        *("--json-rpc.address", f"127.0.0.1:{base + 545}"),
        *("--json-rpc.ws-address", f"127.0.0.1:{base + 546}"),
    ]
    log = open(HOME / f"go{i}.log", "w")
    return subprocess.Popen(command, stdout=log, stderr=log)


def make_rust_home() -> None:
    """With a key of its own, which is no validator's."""
    base = NODES["rust"]
    run(NIBID, "init", "follower", "--chain-id", CHAIN, "--home", RUST)
    config = RUST / "config"
    shutil.copy(GO / "config/genesis.json", config)
    (config / "config.toml").write_text(
        f"moniker = 'follower'\n[rpc]\nladdr = 'tcp://127.0.0.1:{base + 657}'\n"
        f"[p2p]\nladdr = 'tcp://127.0.0.1:{base + 656}'\n"
        f"persistent_peers = '{peers()}'\n"
    )
    (config / "app.toml").write_text(
        f"[grpc]\naddress = '127.0.0.1:{base + 90}'\n"
        f"[api]\naddress = 'tcp://127.0.0.1:{base + 17}'\n"
        f"[json-rpc]\nenable = true\naddress = '127.0.0.1:{base + 545}'\n"
        f"ws-address = '127.0.0.1:{base + 546}'\n"
    )


def start_rust() -> subprocess.Popen:
    log = open(HOME / "rust.log", "a")
    return subprocess.Popen([NIBIRUD, RUST], stdout=log, stderr=log)


def cosmos(*args: str, key: str = "node0") -> None:
    """Sends a transaction to Go and waits until it is in a block."""
    global sent
    node = ("--node", f"tcp://127.0.0.1:{NODES['go'] + 657}", "--home", GO)
    pay = ("--gas", "3000000", "--fees", "300000unibi", "--chain-id", CHAIN)
    sign = ("--from", key, *KEYRING, "-y", "--output", "json")
    text = run(NIBID, "tx", *args, *sign, *pay, *node)
    answer = json.loads(text[text.index("{") :])
    assert answer["code"] == 0, answer
    found = wait("transaction", lambda: result(answer["txhash"]))
    sent += 1
    check(found["code"] == 0, " ".join(args[:2]))
    if found["code"]:
        print(found["log"])


def result(tx_hash: str) -> Any:
    return ask("go", f"tx?hash=0x{tx_hash}")["tx_result"]


def query(*args: str) -> Any:
    node = ("--node", f"tcp://127.0.0.1:{NODES['go'] + 657}", "--home", GO)
    return json.loads(run(NIBID, "q", *args, *node, "--output", "json"))


def ethereum(what: str, *args: str) -> str:
    global sent
    node = ("--rpc-url", f"http://127.0.0.1:{NODES['go'] + 545}")
    pay = ("--private-key", CAST_KEY, "--async")
    tx = run("cast", "send", *node, *pay, *args).strip()
    # cast itself gives up if it asks before Go's index has the block.
    receipt = ("cast", "rpc", *node, "eth_getTransactionReceipt", tx)
    found = wait("receipt", lambda: json.loads(run(*receipt)))
    sent += 1
    check(found["status"] == "0x1", f"Ethereum {what}")
    return found["contractAddress"]


def traffic() -> None:
    """A transfer, a contract and a call, in both virtual machines."""
    cosmos("bank", "send", OWNER, TO, "7unibi")
    cosmos("wasm", "store", str(WASM))
    code = query("wasm", "list-code")["code_infos"][-1]["code_id"]
    init = json.dumps({"verifier": OWNER, "beneficiary": TO})
    how = ("--label", "escrow", "--no-admin", "--amount", "100unibi")
    cosmos("wasm", "instantiate", code, init, *how)
    contract = query("wasm", "list-contract-by-code", code)["contracts"][-1]
    cosmos("wasm", "execute", contract, '{"release":{}}')
    ethereum("transfer", "--value", "5000000000000", SAY)
    made = ethereum("create", "--create", CODE)
    ethereum("call", made)
    staking()


def address(key: str, bech: str = "acc", home: Path | None = None) -> str:
    args = ("--bech", bech, *KEYRING, "--home", home or GO)
    return run(NIBID, "keys", "show", key, "-a", *args).strip()


def new_validator() -> None:
    """Its node does not exist, so it misses blocks and is jailed."""
    run(NIBID, "keys", "add", "new", *KEYRING, "--home", GO)
    cosmos("bank", "send", OWNER, address("new"), "50000000unibi")
    key = base64.b64encode(b"\x07" * 32).decode()
    cosmos(
        *("staking", "create-validator", "--amount", "3000000unibi"),
        *("--pubkey", json.dumps({"@type": ED25519, "key": key})),
        *("--moniker", "new", "--min-self-delegation", "1"),
        *("--commission-rate", "0.05", "--commission-max-rate", "0.2"),
        *("--commission-max-change-rate", "0.01"),
        key="new",
    )


def staking() -> None:
    """Every transaction but the last changes the power of a validator."""
    one, two = (address(f"node{i}", "val", STARTS[i]) for i in (1, 2))
    cosmos("staking", "delegate", one, "50000000unibi")
    cosmos("staking", "redelegate", one, two, "20000000unibi")
    cosmos("staking", "unbond", one, "10000000unibi")
    cosmos("distribution", "withdraw-rewards", one)


def follows(process: subprocess.Popen) -> None:
    """The newest block waits for the next one."""
    goal = height("go") + 2

    def there() -> bool:
        if process.poll() is not None:
            tail = (HOME / "rust.log").read_text()[-900:]
            raise SystemExit(f"FAIL nibirud ended with {process.returncode}: {tail}")
        return height("rust") >= goal

    wait(f"block {goal} on nibirud", there)


def shape(value: Any) -> Any:
    if isinstance(value, dict):
        return {key: shape(inner) for key, inner in value.items()}
    if isinstance(value, list):
        return [shape(value[0])] if value else []
    return type(value).__name__


def compare(first: int, last: int) -> None:
    """Each block, its hashes, its validators with their powers and priorities, and
    all results: gas, codes, logs, data and events."""
    txs, bad, sets, minted = 0, [], [], 0
    for at in range(first, last + 1):
        for call in ("block", "block_results", "commit", "validators"):
            go, rust = (ask(node, f"{call}?height={at}") for node in NODES)
            if call == "block":
                txs += len(go["block"]["data"]["txs"])
            if call == "validators":
                powers = {v["address"]: v["voting_power"] for v in go["validators"]}
                if not sets or sets[-1] != powers:
                    sets.append(powers)
            if call == "block_results":
                minted += "inflation" in json.dumps(go["finalize_block_events"])
            if go != rust:
                keys = [k for k in go if go[k] != rust.get(k)]
                bad.append(f"{call} {at}: {keys}")
    print("\n".join(bad))
    blocks = last + 1 - first
    check(txs == sent, f"{txs} of the {sent} transactions are in these blocks")
    sizes = [len(powers) for powers in sets]
    print(f"validators after each change of the set or a power: {sizes}")
    check(len(sets) > 9, "the powers changed at least nine times")
    check(max(sizes) > sizes[0] == sizes[-1], "a validator came and went")
    check(minted, f"inflation in {minted} blocks")
    check(not bad, f"{blocks} blocks equal, {first} to {last}, {txs} transactions")


def control(process: subprocess.Popen, seeded: int) -> None:
    code = process.wait(timeout=30)
    text = (HOME / "rust.log").read_text()
    print(text[-600:])
    check(code == 1, f"nibirud ended with {code}")
    check("wrong AppHash" in text, "it names the app hash")
    last = re.search(r"stopped after block (\d+)", text)
    check(last and int(last[1]) == seeded, f"it added no block to the {seeded}")


genesis = json.loads((STARTS[0] / "config/genesis.json").read_text())
for epoch in genesis["app_state"]["epochs"]["epochs"]:
    if float(epoch["duration"].rstrip("s")) > 60:
        raise SystemExit(f"START: the epoch {epoch['identifier']} is too long to end")
shutil.rmtree(HOME, ignore_errors=True)
HOME.mkdir(parents=True)
begin = time.monotonic()
make_go_homes()
processes = [start_go(i) for i in range(len(STARTS))]
OWNER = address("node0")
try:
    old = wait("Go node", lambda: height("go"))
    wait("block on the flat store", lambda: height("go") > old + 3)
    make_rust_home()
    url = f"http://127.0.0.1:{NODES['go'] + 657}"
    out = run(SEED, START / "trace", url, RUST).strip()
    print(out)
    seeded = int(out.split()[-1])
    rust = start_rust()
    processes.append(rust)
    if CONTROL:
        control(rust, seeded)
    else:
        wait("follower", lambda: height("rust"))
        new_validator()
        traffic()
        follows(rust)
        nets = [ask(node, "net_info") for node in NODES]
        check(shape(nets[0]) == shape(nets[1]), "net_info has Go's fields")
        count = str(len(STARTS))
        check(nets[1]["n_peers"] == count, f"nibirud has {count} peers")
        wait(
            "end of the catching up",
            lambda: not ask("rust", "status")["sync_info"]["catching_up"],
        )

        rust.terminate()
        check(rust.wait(timeout=30) == 0, "nibirud stopped with 0")
        traffic()
        rust = start_rust()
        processes.append(rust)
        wait("follower after the restart", lambda: height("rust"))
        traffic()
        last = height("go")
        follows(rust)
        compare(seeded + 1, last)
        check(rust.poll() is None, "nibirud still runs")
finally:
    for process in reversed(processes):
        process.terminate()
        process.wait(timeout=30)
print(f"{failures} failed, {time.monotonic() - begin:.0f} s")
sys.exit(failures > 0)
