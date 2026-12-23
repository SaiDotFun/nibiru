#!/usr/bin/env python3
"""Runs the same commands with the Go client and this one, on a Go localnet.

  compare.py NIBID NIBIRU CONTRACT.wasm

CONTRACT.wasm is the counter in evm/precompile/test. Needs `cast` for one
Ethereum transaction. Uses only throwaway keys in a temporary directory, and
stops the node at the end. Ports: RPC 48657, gRPC 48090, Ethereum RPC 48545.
"""
import json, os, re, shutil, subprocess, sys, tempfile, time
import urllib.request
from pathlib import Path

GO, RUST, WASM = (os.path.abspath(a) for a in sys.argv[1:4])
WORK = Path(tempfile.mkdtemp())
HOME = WORK / "home"
CHAIN = "nibiru-localnet-0"
RPC = "http://127.0.0.1:48657"
# The public key of Foundry's documentation and Anvil's first account.
ETH_KEY = "0xac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80"
ETH_ADDRESS = "0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266"
failures, checks = [], 0


def run(binary, args, stdin=""):
    args = [str(a) for a in args]
    return subprocess.run([binary, *args, "--home", str(HOME)], input=stdin,
                          capture_output=True, text=True, timeout=60)


def go(*args, stdin=""):
    done = run(GO, args, stdin)
    if done.returncode:
        raise SystemExit(f"nibid {args}\n{done.stderr[-2000:]}")
    return done.stdout


def report(name, want, got):
    global checks
    checks += 1
    if want != got:
        failures.append(name)
        print(f"DIFFERS {name}\n  go   {want!r:.1500}\n  rust {got!r:.1500}")


def same(line, *more, stdin="", clean=lambda s: s, stderr=False):
    """Both clients print the same, or both fail with the same first line."""
    args = line.split() + list(more)
    results = []
    for binary in (GO, RUST):
        done = run(binary, args, stdin)
        first = done.stderr.split("\n")[0]
        err = clean(done.stderr if stderr and not done.returncode else first if done.returncode else "")
        results.append((done.returncode, clean(done.stdout), err))
    report(" ".join(args), *results)
    return results[0][1]


def rpc(path):
    with urllib.request.urlopen(RPC + path, timeout=3) as response:
        return json.load(response)["result"]


def eth_rpc(method, *params):
    body = json.dumps({"jsonrpc": "2.0", "id": 1, "method": method, "params": params}).encode()
    request = urllib.request.Request("http://127.0.0.1:48545", body, {"Content-Type": "application/json"})
    with urllib.request.urlopen(request, timeout=3) as response:
        return json.load(response)["result"]


def wait(what, check):
    for _ in range(300):
        try:
            if found := check():
                return found
        except (OSError, KeyError):
            pass
        time.sleep(0.1)
    raise SystemExit(f"timed out waiting for {what}: {(WORK / 'log').read_text()[-2000:]}")


def send(binary, *args, sender="alice"):
    """Sends a transaction, and checks that it succeeds in a block."""
    global checks
    checks += 1
    name = " ".join(map(str, args))
    done = run(binary, [*args, "--from", sender, "--gas", "auto", "--gas-adjustment", "1.3", "-y",
                        "--output", "json"])
    sent = json.loads(done.stdout) if done.returncode == 0 else {"code": done.stderr[:800]}
    if sent["code"] == 0:
        result = wait("a transaction", lambda: rpc(f"/tx?hash=0x{sent['txhash']}"))["tx_result"]
        if result["code"] == 0:
            return sent["txhash"]
        sent = result
    failures.append(name)
    print(f"FAILS {binary} {name}: {sent}")
    return "00" * 32


def start():
    HOME.mkdir()
    go("init", "a8", "--chain-id", CHAIN)
    for key, value in {"keyring-backend": "test", "chain-id": CHAIN, "node": RPC}.items():
        go("config", key, value)
    for name in ("alice", "bob", "carol"):
        go("keys", "add", name)
    go("keys", "add", "safe", "--multisig", "alice,bob,carol", "--multisig-threshold", "2")
    address = {n: go("keys", "show", n, "-a").strip() for n in ("alice", "bob", "carol", "safe")}
    parsed = json.loads(go("q", "evm", "account", ETH_ADDRESS, "--offline", "--output", "json"))
    address["ether"] = parsed["bech32_address"]
    for a in address.values():
        go("genesis", "add-genesis-account", a, "10000000000000unibi,777uusdc")
    genesis = HOME / "config/genesis.json"
    doc = json.loads(genesis.read_text())
    doc["app_state"]["sudo"]["sudoers"]["root"] = address["alice"]
    doc["app_state"]["bank"]["denom_metadata"] = [{
        "description": "A <test> & é", "base": "uusdc", "display": "usdc", "name": "USDC",
        "symbol": "USDC", "denom_units": [{"denom": "uusdc", "exponent": 0},
                                          {"denom": "usdc", "exponent": 6, "aliases": ["dollar"]}],
    }]
    genesis.write_text(json.dumps(doc))
    go("genesis", "gentx", "alice", "900000000unibi", "--chain-id", CHAIN)
    go("genesis", "collect-gentxs")
    path = HOME / "config/config.toml"
    path.write_text(re.sub(r'timeout_commit = "[^"]*"', 'timeout_commit = "500ms"', path.read_text()))
    node = subprocess.Popen(
        [GO, "start", "--home", str(HOME), "--pruning", "nothing", "--rpc.laddr",
         "tcp://127.0.0.1:48657", "--p2p.laddr", "tcp://127.0.0.1:48656", "--grpc.address",
         "127.0.0.1:48090", "--grpc-web.enable=false", "--json-rpc.enable",
         "--json-rpc.address", "127.0.0.1:48545", "--json-rpc.ws-address", "127.0.0.1:48546",
         "--log_level", "error"],
        stdout=open(WORK / "log", "w"), stderr=subprocess.STDOUT, start_new_session=True)
    wait("the first block", lambda: int(rpc("/status")["sync_info"]["latest_block_height"]) > 2)
    return node, address


def compare(address):
    alice, bob, safe = address["alice"], address["bob"], address["safe"]
    # Each client's own transactions succeed on the chain.
    code = "1"
    for binary in (GO, RUST):
        send(binary, "tx", "bank", "send", "alice", bob, "5unibi,1uusdc")
        send(binary, "tx", "wasm", "store", WASM)
        listing = go("q", "wasm", "list-code", "--output", "json")
        code = json.loads(listing)["code_infos"][-1]["code_id"]
        send(binary, "tx", "wasm", "instantiate", code, '{"count": 7}', "--label", "a8 counter",
             "--admin", alice)
    contract = json.loads(go("q", "wasm", "list-contract-by-code", code, "--output", "json"))["contracts"][0]
    send(RUST, "tx", "bank", "multi-send", "alice", bob, address["carol"], "4unibi")
    send(RUST, "tx", "wasm", "execute", contract, '{"increment": {}}', "--amount", "3unibi")
    send(RUST, "tx", "wasm", "instantiate2", code, '{"count": 1}', "74657374", "--label", "two", "--no-admin")
    send(RUST, "tx", "wasm", "set-contract-label", contract, "renamed")
    send(RUST, "tx", "wasm", "update-instantiate-config", code, "--instantiate-anyof-addresses", bob)
    # The chain refuses these, after it has read them.
    same(f"tx wasm grant contract {bob} execution {contract} --allow-all-messages --max-calls 2 "
         "--no-token-transfer --expiration 4000000000 --from alice --gas auto")
    send(RUST, "tx", "wasm", "set-contract-admin", contract, bob)
    send(RUST, "tx", "wasm", "clear-contract-admin", contract, sender="bob")
    funtoken = send(RUST, "tx", "evm", "create-funtoken", "--bank-denom", "uusdc")
    send(RUST, "tx", "evm", "convert-coin-to-evm", ETH_ADDRESS, "2uusdc")
    mapping = json.loads(go("q", "evm", "funtoken", "uusdc", "--output", "json"))["fun_token"]
    erc20 = mapping["erc20_addr"]
    to_alice = json.loads(go("q", "evm", "account", alice, "--output", "json"))["eth_address"]
    send(RUST, "tx", "evm", "convert-coin-to-evm", to_alice, "9uusdc")
    send(RUST, "tx", "evm", "convert-evm-to-coin", erc20, "4", bob)

    # A multisig transaction, all steps by this client.
    unsigned, parts = WORK / "safe.json", []
    unsigned.write_text(run(RUST, ["tx", "bank", "send", safe, bob, "5unibi", "--generate-only"]).stdout)
    for name in ("alice", "carol"):
        same(f"tx sign {unsigned} --from {name} --multisig {safe}")
        path = WORK / f"by-{name}.json"
        path.write_text(run(RUST, ["tx", "sign", unsigned, "--from", name, "--multisig", safe]).stdout)
        parts.append(str(path))
    signed = same(f"tx multi-sign {unsigned} safe {' '.join(parts)}")
    (WORK / "signed.json").write_text(signed)
    same(f"tx validate-signatures {WORK}/signed.json")
    sent = json.loads(run(RUST, ["tx", "broadcast", f"{WORK}/signed.json", "--output", "json"]).stdout)
    assert sent["code"] == 0, sent
    wait("the multisig", lambda: rpc(f"/tx?hash=0x{sent['txhash']}"))
    # The same transaction again fails in the same way.
    same(f"tx broadcast {WORK}/signed.json --output json")
    same(f"tx broadcast {WORK}/signed.json")

    # Ethereum.
    done = subprocess.run(
        ["cast", "send", bob_eth(bob), "--value", "1000000000000", "--private-key", ETH_KEY,
         "--rpc-url", "http://127.0.0.1:48545", "--async"], capture_output=True, text=True)
    if done.returncode:
        raise SystemExit(f"cast: {done}")
    eth_hash = re.search("0x[0-9a-f]{64}", done.stdout)[0]
    # The node can have no receipt for a moment, at which `cast` gives up.
    wait("the Ethereum receipt", lambda: eth_rpc("eth_getTransactionReceipt", eth_hash))

    at = int(rpc("/status")["sync_info"]["latest_block_height"]) - 1
    for output in ("text", "json"):
        same_at = lambda line, *more: same(f"{line} --height {at} --output {output}", *more)
        same_at(f"q bank balances {alice}")
        same_at(f"q bank balances {alice} --denom unibi")
        same_at(f"q bank balances {alice} --limit 1 --count-total")
        same_at(f"q bank balances {alice} --page 2 --limit 1")
        same_at(f"q bank spendable-balances {alice}")
        same_at(f"q bank spendable-balances {alice} --denom uusdc")
        same_at("q bank total")
        same_at("q bank total --denom unibi")
        same_at("q bank denom-metadata")
        same_at("q bank denom-metadata --denom uusdc")
        same_at("q bank denom-metadata --denom nothing")
        same_at("q bank send-enabled")
        same_at("q bank send-enabled unibi")
        same_at("q wasm list-code")
        same_at("q wasm list-code --limit 1 --reverse")
        same_at(f"q wasm list-contract-by-code {code}")
        same_at(f"q wasm code-info {code}")
        same_at("q wasm code-info 9999")
        same_at(f"q wasm contract {contract}")
        same_at(f"q wasm contract {alice}")
        same_at(f"q wasm contract-history {contract}")
        same_at(f"q wasm contract-state all {contract}")
        same_at(f"q wasm contract-state raw {contract} state --ascii")
        same_at(f"q wasm contract-state raw {contract} 7374617465")
        same_at(f"q wasm contract-state smart {contract}", '{"count": {}}')
        same_at(f"q wasm contract-state smart {contract}", '{"wrong": {}}')
        same_at(f"q wasm contract-state smart {contract}", "{")
        same_at("q wasm pinned")
        same_at("q wasm params")
        same_at(f"q wasm list-contracts-by-creator {alice}")
        same_at("q evm funtoken uusdc")
        same_at("q evm funtoken nothing")
        same_at(f"q evm account {alice}")
        same_at(f"q evm balance {alice} uusdc")
        same_at(f"q evm balance {ETH_ADDRESS} {erc20}")
        same_at(f"q evm balance {ETH_ADDRESS} unibi")
        same_at(f"q account {alice}")
        same_at(f"q account {safe}")
        same(f"q tendermint-validator-set {at} --output {output}")
    fresh = go("keys", "parse", "00" * 19 + "05", "--output", "json")
    same(f"q account {json.loads(fresh)['formats'][0]}")
    for binary, file in ((GO, "a.wasm"), (RUST, "b.wasm")):
        run(binary, ["q", "wasm", "code", code, WORK / file])
    report("q wasm code", (WORK / "a.wasm").read_bytes()[:100], (WORK / "b.wasm").read_bytes()[:100])
    same(f"q block {at}")
    same(f"q tx {funtoken}")
    same(f"q tx {funtoken} --details")
    same(f"q tx {eth_hash}")
    same(f"q tx {eth_hash} --details")
    same(f"q tx {eth_hash} --evm --evm-rpc http://127.0.0.1:48545")
    same(f"q tx {funtoken} --evm")
    same("q tx 12")
    # Go's HTTP client adds its own words before the node's.
    own_words = ("error in json rpc client, with http response metadata: "
                 "(Status: 200 OK, Protocol HTTP/1.1). RPC error -32603 - Internal error: ")
    same(f"q tx {'AB' * 32}", clean=lambda s: s.replace(own_words, ""))
    same(f"q tx 0x{'ab' * 32} --evm-rpc http://127.0.0.1:48545")
    number = json.loads(go("q", "account", bob, "--output", "json"))["sequence"]
    same(f"q tx --type acc_seq {bob}/{int(number) - 1} --output json")
    same(f"q tx --type acc_seq {bob}/999")
    # Times and heights move between two calls.
    still = lambda s: re.sub(r'"(latest|earliest)_[^,]*,', "", s)
    same("status", clean=still)

    # Transactions that are not sent.
    same(f"tx bank send alice {bob} 5unibi --generate-only")
    same(f"tx bank send alice {bob} 5unibi --generate-only --gas auto", stderr=True)
    same(f"tx bank send {alice} {bob} 5unibi --dry-run", stderr=True)
    same(f"tx bank send {safe} {bob} 5unibi --gas auto --generate-only", stderr=True)
    same(f"tx wasm execute {contract} --from alice --gas auto --generate-only", '{"increment": {}}', stderr=True)
    same(f"tx wasm execute {contract} --from alice --gas auto", '{"wrong": {}}', stderr=True)
    same(f"tx bank send alice {bob} 5unibi", stdin="n\n", stderr=True)
    (WORK / "send.json").write_text(go("tx", "bank", "send", "alice", bob, "5unibi", "--generate-only"))
    same(f"tx sign {WORK}/send.json --from alice")
    same(f"tx sign {WORK}/send.json --from alice --sign-mode amino-json")
    (WORK / "one.json").write_text(go("tx", "sign", WORK / "send.json", "--from", "alice"))
    same(f"tx validate-signatures {WORK}/one.json")
    # The node refuses a wrong sequence.
    (WORK / "late.json").write_text(go("tx", "sign", WORK / "send.json", "--from", "alice", "--offline",
                                       "--account-number", "0", "--sequence", "99999"))
    same(f"tx broadcast {WORK}/late.json --output json")

    # Go reads the keys that this client writes.
    password = "throwaway-password\n"
    done = run(RUST, ["keys", "add", "rusty", "--output", "json"])
    made = json.loads(done.stdout or done.stderr)
    report("Go reads a new key", made["address"], go("keys", "show", "rusty", "-a").strip())
    armor = run(RUST, ["keys", "export", "rusty"], password).stdout
    (WORK / "rusty.armor").write_text(armor)
    plain = go("keys", "export", "rusty", "--unarmored-hex", "--unsafe", stdin="y\n")
    go("keys", "delete", "rusty", "-y")
    go("keys", "import", "rusty", WORK / "rusty.armor", stdin=password)
    report("Go imports an exported key", plain,
           go("keys", "export", "rusty", "--unarmored-hex", "--unsafe", stdin="y\n"))
    (WORK / "go.armor").write_text(go("keys", "export", "bob", stdin=password))
    go("keys", "delete", "bob", "-y")
    done = run(RUST, ["keys", "import", "bob", WORK / "go.armor"], password)
    report("this client imports Go's export", (0, bob),
           (done.returncode, run(GO, ["keys", "show", "bob", "-a"]).stdout.strip()))
    done = run(RUST, ["keys", "add", "locked", "--keyring-backend", "file"], password * 2)
    report("a new file keyring", 0, done.returncode)
    shown = [run(b, ["keys", "show", "locked", "-a", "--keyring-backend", "file"], password).stdout
             for b in (GO, RUST)]
    report("Go opens the file keyring", True, shown[0] == shown[1] and shown[0].startswith("nibi1"))


def bob_eth(bob):
    return json.loads(go("q", "evm", "account", bob, "--offline", "--output", "json"))["eth_address"]


node = None
try:
    node, address = start()
    compare(address)
finally:
    if node:
        node.terminate()
        node.wait()
    shutil.rmtree(WORK)
print(f"{checks} checks, {len(failures)} differ")
sys.exit(bool(failures))
