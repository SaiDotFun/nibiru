#!/usr/bin/env python3
"""Records what the Go client prints: record.py NIBID

Writes `home`, a client directory whose keyrings Go made from the test keys
below, and `offline.json`, the commands with Go's output. `cli_test.rs` runs the
same commands. The keys are public. Never send funds to them.
"""
import json, os, shutil, subprocess, sys, tempfile
from pathlib import Path

NIBID = os.path.abspath(sys.argv[1])
HERE = Path(__file__).resolve().parent
WORDS = {
    "alice": "abandon " * 11 + "about",
    "bob": "legal winner thank year wave sausage worth useful legal winner thank yellow",
    "carol": "zoo " * 11 + "wrong",
}
OTHER = "letter advice cage absurd amount doctor acoustic avoid letter advice cage above"
VIEWED = '{"@type":"/cosmos.crypto.secp256k1.PubKey","key":"Anm+Zn753LusVaBilc6HCwcCm/zbLc4o2VnygVsW+BeY"}'
PASSWORD = "throwaway-password"
CONTRACT = "nibi14hj2tavq8fpesdwxxcu44rty3hh90vhujrvcmstl4zr3txmfvw9ssa9gcs"
work = Path(tempfile.mkdtemp())
home = work / "home"
cases = []


def nibid(args, stdin=""):
    args = [a.replace("{dir}", str(work)) for a in args]
    return subprocess.run([NIBID, *args, "--home", str(home)], input=stdin,
                          capture_output=True, text=True)


def setup(line, stdin=""):
    done = nibid(line.split(), stdin)
    if done.returncode:
        sys.exit(f"{line}: {done.stderr}")
    return done.stdout


def case(line, *more, stdin="", save=None):
    """Records a command. `save` keeps its output as a file for later ones."""
    args = line.split() + list(more)
    done = nibid(args, stdin)
    if save:
        (work / save).write_text(done.stdout)
    entry = {"args": args, "code": done.returncode, "out": done.stdout.replace(str(work), "{dir}")}
    if stdin:
        entry["stdin"] = stdin
    if save:
        entry["save"] = save
    if done.returncode:
        # The first line says what is wrong. Go prints the usage after it.
        entry["err"] = done.stderr.replace(str(work), "{dir}").split("\n")[0]
        print("fails:", " ".join(args)[:100], "->", entry["err"][:150])
    cases.append(entry)
    return done.stdout


home.mkdir()
setup("config keyring-backend test")
setup("config chain-id nibiru-localnet-0")
for name, words in WORDS.items():
    setup(f"keys add {name} --recover", words + "\n")
setup("keys add ether --recover --coin-type 60 --account 2 --index 3", WORDS["alice"] + "\n")
setup("keys add safe --multisig alice,bob,carol --multisig-threshold 2")
setup("keys add filed --recover --keyring-backend file", f"{WORDS['bob']}\n{PASSWORD}\n{PASSWORD}\n")
address = {n: setup(f"keys show {n} -a").strip() for n in [*WORDS, "ether", "safe"]}
shutil.rmtree(HERE / "home", ignore_errors=True)
shutil.copytree(home, HERE / "home", ignore=shutil.ignore_patterns("data", "app.toml", "config.toml"))

# Keys.
for output in ["", "--output json"]:
    case(f"keys list {output}")
    for name in address:
        case(f"keys show {name} {output}")
case("keys list --list-names")
case("keys show alice bob --multisig-threshold 2 --output json")
case("keys show alice --address")
case("keys show alice --pubkey")
case("keys show alice --bech val")
case("keys show alice --bech cons --output json")
case(f"keys show {address['alice']}")
case("keys show nobody")
case("keys export alice --unarmored-hex --unsafe", stdin="y\n")
case("keys show filed --keyring-backend file --output json", stdin=PASSWORD + "\n")
case("keys parse", address["alice"])
case("keys parse", "0123456789ABCDEF0123456789ABCDEF01234567", "--output", "json")
case("keys add again --recover --output json", stdin=OTHER + "\n")
case("keys add viewer --output json --pubkey", VIEWED)
case("keys add ethereum --recover --key-type eth_secp256k1", stdin=OTHER + "\n")
case("keys rename again renamed -y")
case("keys delete renamed -y")
case("keys list --output json")

# Unsigned transactions.
OFF = "--offline --generate-only -a 7 -s 3 --chain-id="
SEND = f"tx bank send alice {address['bob']}"
case(f"{SEND} 5unibi {OFF}", save="send.json")
case(f"{SEND} 7unibi,1.9ibc/ABC,3tf/x/y {OFF} --fees 10unibi --note", "a <b> & c", save="rich.json")
case(f"{SEND} 5unibi {OFF} --gas 300001 --gas-prices 0.1unibi --timeout-height 9 "
     f"--fee-payer {address['bob']} --fee-granter {address['carol']}")
case(f"{SEND} 5unibi {OFF} --fees 1unibi --gas-prices 1unibi")
case(f"{SEND} 5 {OFF}")
case(f"{SEND} 0unibi {OFF}")
case(f"tx bank send alice nibi1bad 5unibi {OFF}")
case(f"{SEND} 5unibi --offline --generate-only")
case(f"{SEND} 5unibi {OFF} --note", WORDS["alice"].strip())
case(f"tx bank multi-send alice {address['bob']} {address['carol']} 9unibi {OFF}")
case(f"tx bank multi-send alice {address['bob']} {address['carol']} 9unibi --split {OFF}")

FROM = f"--from alice {OFF}"
case(f"tx wasm execute {CONTRACT}", '{"b": 1.0, "a": "<x>"}', *f"--amount 3unibi {FROM}".split())
case(f"tx wasm execute {CONTRACT}", "{", *FROM.split())
case("tx wasm instantiate 1 {} --label", "my label", *f"--no-admin {FROM}".split())
case(f"tx wasm instantiate 1 {{}} --label x --admin bob --amount 1unibi {FROM}")
case(f"tx wasm instantiate 1 {{}} --label x {FROM}")
case(f"tx wasm instantiate 1 {{}} --no-admin {FROM}")
case(f"tx wasm instantiate2 1 {{}} 74657374 --label x --no-admin --fix-msg {FROM}")
case(f"tx wasm instantiate2 1 {{}} test --ascii --label x --no-admin {FROM}")
case(f"tx wasm migrate {CONTRACT} 2 {{}} {FROM}")
case(f"tx wasm set-contract-admin {CONTRACT} {address['bob']} {FROM}")
case(f"tx wasm set-contract-admin {CONTRACT} {address['alice']} {FROM}")
case(f"tx wasm clear-contract-admin {CONTRACT} {FROM}")
case(f"tx wasm set-contract-label {CONTRACT} new {FROM}")
case(f"tx wasm update-instantiate-config 1 --instantiate-everybody true {FROM}")
case(f"tx wasm update-instantiate-config 1 --instantiate-nobody true {FROM}")
case(f"tx wasm update-instantiate-config 1 --instantiate-anyof-addresses "
     f"{address['bob']},{address['carol']} {FROM}")
GRANT = f"tx wasm grant contract {address['bob']}"
case(f"{GRANT} execution {CONTRACT} --allow-all-messages --max-calls 2 --no-token-transfer "
     f"--expiration 4000000000 {FROM}")
case(f"{GRANT} migration {CONTRACT} --allow-msg-keys a,b --max-calls 2 --max-funds 5unibi "
     f"--expiration 4000000000 {FROM}")
case(f"{GRANT} execution {CONTRACT} --max-funds 5unibi --expiration 4000000000 {FROM} --allow-raw-msgs",
     '"{""a"": 1}","{""b"":{}}"')
case(f"{GRANT} execution {CONTRACT} --max-funds 5unibi --expiration 4000000000 {FROM} --allow-raw-msgs",
     '{"a": 1}')
case(f"tx wasm grant store-code {address['bob']} ab12:everybody cd34:nobody ef56:* "
     f"0123:{address['carol']} --expiration 4000000000 {FROM}")
case("query wasm build-address " + "ab" * 32 + f" {address['alice']} 74657374")
case("query wasm build-address " + "ab" * 32 + f" {address['alice']} 74657374 {{}}")

ERC20 = "0x7d4b7b8ca7e1a24928bb96d59249c7a5bd1dfbe6"
case(f"tx evm create-funtoken --bank-denom ibc/abc {FROM}")
case(f"tx evm create-funtoken --erc20 {ERC20} {FROM}")
case(f"tx evm create-funtoken {FROM}")
case(f"tx evm convert-coin-to-evm {ERC20} 5unibi {FROM}")
case(f"tx evm convert-coin-to-evm {address['bob']} 5unibi {FROM}")
case(f"tx evm convert-coin-to-evm {CONTRACT} 5unibi {FROM}")
case(f"tx evm convert-evm-to-coin {ERC20} 77 {address['bob']} {FROM}")
case(f"tx evm register-wasm-alias {CONTRACT} {FROM}")
case(f"query evm account {address['alice']} --offline --output json")
case(f"query evm account {ERC20} --offline")

# Signatures. secp256k1 signing is deterministic, so the bytes must agree.
SIGN = "--offline -a 7 -s 3 --chain-id nibiru-localnet-0"
for name in ["send", "rich"]:
    for mode in ["direct", "amino-json"]:
        saved = f"{name}-{mode}.json"
        case(f"tx sign {{dir}}/{name}.json --from alice --sign-mode {mode} {SIGN}", save=saved)
        case(f"tx encode {{dir}}/{saved}", save=f"{saved}.b64")
        case("tx decode", (work / f"{saved}.b64").read_text().strip())
case(f"tx sign {{dir}}/send.json --from alice --signature-only {SIGN}")
case(f"tx sign {{dir}}/send.json --from bob {SIGN}")
case("tx sign {dir}/send.json --from alice --offline --chain-id nibiru-localnet-0")
case(f"tx validate-signatures {{dir}}/send-direct.json {SIGN}")
(work / "contract.json").write_text(setup(
    f'tx wasm execute {CONTRACT} {{"b":1,"a":"x"}} --from ether {OFF}'))
cases.append({"file": "contract.json", "text": (work / "contract.json").read_text()})
for mode in ["direct", "amino-json"]:
    case(f"tx sign {{dir}}/contract.json --from ether --sign-mode {mode} {SIGN}")

# A batch.
batch = (work / "send.json").read_text() + (work / "rich.json").read_text()
(work / "batch.json").write_text(batch)
cases.append({"file": "batch.json", "text": batch})
case(f"tx sign-batch {{dir}}/batch.json --from alice {SIGN}")
case(f"tx sign-batch {{dir}}/batch.json --from alice --signature-only {SIGN}")
case(f"tx sign-batch {{dir}}/batch.json --from alice --append {SIGN}")

# Two of three.
case(f"tx bank send {address['safe']} {address['bob']} 5unibi {OFF}", save="safe.json")
for name in ["alice", "carol"]:
    case(f"tx sign {{dir}}/safe.json --from {name} --multisig {address['safe']} {SIGN}",
         save=f"by-{name}.json")
case(f"tx sign {{dir}}/safe.json --from ether --multisig {address['safe']} {SIGN}")
case(f"tx multi-sign {{dir}}/safe.json safe {{dir}}/by-alice.json {{dir}}/by-carol.json {SIGN}",
     save="safe-signed.json")
case(f"tx multi-sign {{dir}}/safe.json safe {{dir}}/by-alice.json {{dir}}/by-carol.json "
     f"--offline -a 7 -s 4 --chain-id nibiru-localnet-0")
case(f"tx multi-sign {{dir}}/safe.json safe {{dir}}/by-alice.json {{dir}}/by-carol.json "
     f"--signature-only {SIGN}")
case("tx encode {dir}/safe-signed.json")
case(f"tx multisign-batch {{dir}}/safe.json safe {{dir}}/by-alice.json {{dir}}/by-carol.json {SIGN}")
case(f"tx bank send bob {address['alice']} 5unibi --aux --offline -a 1 -s 2 "
     "--chain-id nibiru-localnet-0 --tip 3unibi -y")

# Configuration.
case("config")
case("config node")
case("config output json")
case("config output")
case("config broadcast-mode block")
case("config nothing")

with open(HERE / "offline.json", "w") as f:
    f.write("[\n" + ",\n".join(json.dumps(c) for c in cases) + "\n]\n")
shutil.rmtree(work)
print(len(cases), "cases")
