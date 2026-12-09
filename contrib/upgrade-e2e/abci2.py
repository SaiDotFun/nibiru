"""Rehearse a governance-driven ABCI 1.0 to 2.0 upgrade on retained state."""

from __future__ import annotations

import base64
from dataclasses import dataclass
import json
from pathlib import Path
import shutil
from typing import TYPE_CHECKING
import urllib.request

if TYPE_CHECKING:
    from run import Runner

REPO = Path(__file__).resolve().parents[2]
UPGRADE_NAME = "e2e-abci-v2"
REFLECT_WASM = REPO / "x/wasm/testdata/reflect.wasm"
TEST_ERC20 = REPO / "evm/embeds/artifacts/contracts/TestERC20.sol/TestERC20.json"
EVM_RECIPIENT = "0x000000000000000000000000000000000000dEaD"
TRANSFER_TOPIC = "0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef"

SEARCH = """
query Fixture($height: Long!, $hash: String!, $type: String!, $key: String!, $value: String!) {
  txs(where: {
    height: {gte: $height, lte: $height}, hash: $hash
    events: [{type: $type, attributes: [{key: $key, eq: $value}]}]
  }) {
    totalCount
    nodes { hash height code events { type attributes } }
  }
  events(where: {
    height: {gte: $height, lte: $height}, phases: [TX], type: $type
    attributes: [{key: $key, eq: $value}]
  }) {
    coverage { minHeight maxHeight }
    nodes { height phase txIndex txHash eventIndex type attributes }
  }
}
"""


@dataclass(frozen=True)
class Fixture:
    height: int
    tx_hash: str
    event_type: str
    key: str
    value: str

    @classmethod
    def from_receipt(
        cls, receipt: dict, event_type: str, key: str, value: str,
    ) -> Fixture:
        return cls(int(receipt["height"]), receipt["txhash"], event_type, key, value)


def rpc_post(url: str, method: str, params: list | dict):
    payload = {"jsonrpc": "2.0", "id": 1, "method": method, "params": params}
    req = urllib.request.Request(
        url, data=json.dumps(payload).encode(), headers={"Content-Type": "application/json"},
    )
    with urllib.request.urlopen(req, timeout=4) as response:
        result = json.load(response)
    if result.get("error"):
        raise ValueError(f"{method}: {result['error']}")
    return result["result"]


def event_attribute(receipt: dict, event_type: str, key: str) -> str:
    for event in receipt.get("events", []):
        if event["type"] == event_type:
            for attr in event["attributes"]:
                if attr["key"] == key:
                    return attr["value"]
    raise ValueError(f"{receipt['txhash']} did not emit {event_type}.{key}")


def verify_search(raw: dict, graphql: dict, fixture: Fixture) -> tuple[list, dict]:
    """Check transaction identity, exact event payload, and event-index coverage."""
    matches = raw.get("txs") or []
    if len(matches) != 1 or int(raw["total_count"]) != 1:
        raise ValueError(f"Raw search did not return exactly one match for {fixture.tx_hash}")
    tx = matches[0]
    if (tx["hash"].upper(), int(tx["height"]), int(tx["tx_result"].get("code", 0))) != (
        fixture.tx_hash.upper(), fixture.height, 0,
    ):
        raise ValueError(f"Raw search returned the wrong transaction for {fixture.tx_hash}: {tx}")

    txs = graphql.get("txs") or []
    if len(txs) != 1 or graphql.get("txsTotalCount") != 1:
        raise ValueError(f"GraphQL search did not return exactly one match for {fixture.tx_hash}")
    gql_tx = txs[0]
    if (gql_tx["hash"].upper(), gql_tx["height"], gql_tx["code"]) != (
        fixture.tx_hash.upper(), fixture.height, 0,
    ):
        raise ValueError(f"GraphQL search returned the wrong transaction for {fixture.tx_hash}: {gql_tx}")

    # Event-search waits asynchronously for committed results. Once this height
    # is covered, its absence is a parity failure and cannot be ignored.
    coverage = graphql.get("eventsRange") or []
    if not any(row["minHeight"] <= fixture.height <= row["maxHeight"] for row in coverage):
        raise ValueError(f"Event search has not indexed height {fixture.height}")
    events = [
        event for event in (graphql.get("events") or [])
        if (event.get("txHash") or "").upper() == fixture.tx_hash.upper()
    ]
    if not events:
        raise ValueError(f"Missing GraphQL events for {fixture.tx_hash}")
    for event in events:
        if (event["height"], event["phase"], event["type"]) != (fixture.height, "TX", fixture.event_type):
            raise ValueError(f"Wrong event position for {fixture.tx_hash}: {event}")
        if event["attributes"].get(fixture.key) != fixture.value:
            raise ValueError(f"Wrong event payload for {fixture.tx_hash}: {event}")
    # Coverage can expand as the node advances. The fixture's data must stay the same.
    return tx["tx_result"].get("events") or [], {"tx": gql_tx, "events": events}


def capture_search(runner: Runner, binary: Path, label: str, fixture: Fixture) -> tuple[list, dict]:
    def capture():
        # The event and reserved height predicates accompany the hash. Checking
        # only the hash would pass even if a node dropped its event predicates.
        query = (
            f"tx.hash='{fixture.tx_hash}' AND tx.height={fixture.height} "
            f"AND {fixture.event_type}.{fixture.key}='{fixture.value}'"
        )
        raw = rpc_post(runner.rpc, "tx_search", [query, False, "1", "10", "asc"])
        gql = json.loads(runner.cli(
            binary, "query", "search", "--node", runner.rpc, "--gql", SEARCH,
            "--variables", json.dumps({
                "height": fixture.height, "hash": fixture.tx_hash, "type": fixture.event_type,
                "key": fixture.key, "value": fixture.value,
            }),
        ))
        accepted = verify_search(raw, gql, fixture)
        exclude = f"tx.hash='{fixture.tx_hash}' AND tx.height={fixture.height + 1}"
        excluded = rpc_post(runner.rpc, "tx_search", [exclude, False, "1", "10", "asc"])
        if int(excluded["total_count"]) != 0 or excluded.get("txs"):
            raise ValueError(f"Raw search ignored the mismatched height for {fixture.tx_hash}")
        runner.save(f"{label}-search", {"raw": raw, "graphql": gql, "excluded_height": excluded})
        return accepted

    return runner.wait(f"{label} indexed search results", capture, timeout=30)


def transfer_fixtures(
    runner: Runner, binary: Path, phase: str, validator: str, recipient: str, contract: str, amount: str,
) -> list[Fixture]:
    bank = runner.tx(binary, f"{phase}-bank-send", "bank", "send", "validator", recipient, amount + "unibi")
    wasm_call = json.dumps({
        "reflect_msg": {"msgs": [{"bank": {"send": {
            "to_address": recipient, "amount": [{"denom": "unibi", "amount": amount}],
        }}}]},
    })
    wasm = runner.tx(binary, f"{phase}-wasm-execute", "wasm", "execute", contract, wasm_call, "--amount", amount + "unibi")
    if event_attribute(wasm, "wasm", "_contract_address") != contract:
        raise ValueError(f"{phase} reflected transfer emitted a different contract address")
    if event_attribute(wasm, "wasm", "action") != "reflect":
        raise ValueError(f"{phase} reflected transfer did not emit the Wasm action")
    if event_attribute(bank, "transfer", "sender") != validator:
        raise ValueError(f"{phase} bank send emitted a different sender")
    return [
        Fixture.from_receipt(bank, "transfer", "recipient", recipient),
        Fixture.from_receipt(wasm, "wasm", "_contract_address", contract),
    ]


def capture_evm(runner: Runner, url: str, label: str, tx_hash: str, contract: str) -> dict:
    """Verify that both receipt lookup and block-bloom-filtered log search work."""
    def capture():
        receipt = rpc_post(url, "eth_getTransactionReceipt", [tx_hash])
        if not receipt:
            return None
        if int(receipt["status"], 16) != 1 or receipt["transactionHash"].lower() != tx_hash.lower():
            raise ValueError(f"{label}: invalid EVM receipt for {tx_hash}")
        if len(receipt["logs"]) != 1 or receipt["logs"][0]["address"].lower() != contract.lower():
            raise ValueError(f"{label}: expected one ERC-20 log from {contract}")
        if not receipt["logs"][0]["topics"] or receipt["logs"][0]["topics"][0].lower() != TRANSFER_TOPIC:
            raise ValueError(f"{label}: expected the ERC-20 Transfer event")
        filter_args = {
            "fromBlock": receipt["blockNumber"], "toBlock": receipt["blockNumber"],
            "address": contract, "topics": [TRANSFER_TOPIC],
        }
        logs = rpc_post(url, "eth_getLogs", [filter_args])
        if logs != receipt["logs"]:
            raise ValueError(f"{label}: eth_getLogs disagrees with the receipt for {tx_hash}")
        block = rpc_post(url, "eth_getBlockByNumber", [receipt["blockNumber"], False])
        if int(block["logsBloom"], 16) == 0:
            raise ValueError(f"{label}: block bloom is empty for an ERC-20 transfer")
        runner.save(f"{label}-evm", {"receipt": receipt, "logs": logs, "block": block})
        return receipt

    return runner.wait(f"{label} EVM receipt and logs", capture, timeout=30)


def run_abci2(runner: Runner) -> None:
    runner.start()
    validator = runner.cli(runner.baseline, "keys", "show", "validator", "-a", "--keyring-backend", "test").strip()
    runner.cli(runner.baseline, "keys", "add", "receiver", "--keyring-backend", "test", "--output", "json")
    recipient = runner.cli(runner.baseline, "keys", "show", "receiver", "-a", "--keyring-backend", "test").strip()
    code = runner.tx(runner.baseline, "wasm-store", "wasm", "store", str(REFLECT_WASM), gas="5000000")
    code_id = event_attribute(code, "store_code", "code_id")
    instance = runner.tx(
        runner.baseline, "wasm-instantiate", "wasm", "instantiate", code_id, "{}",
        "--label", "abci2 retained-state reflector", "--no-admin",
    )
    wasm_address = event_attribute(instance, "instantiate", "_contract_address")

    evm_url = f"http://127.0.0.1:{runner.args.port_base + 9}"
    runner.wait("EVM RPC", lambda: rpc_post(evm_url, "eth_chainId", []), timeout=30)
    # Use a new wallet under the isolated run directory. Cast takes the
    # keystore path and the fixture password, so evidence never logs its key.
    keydir = runner.root / "evm-fixtures"
    keydir.mkdir(mode=0o700)
    wallet = json.loads(runner.command(["cast", "wallet", "new", "--json", "--unsafe-password", "", str(keydir), "sender"]))[0]
    sender = runner.query(runner.baseline, "evm", "account", wallet["address"])["bech32_address"]
    runner.tx(runner.baseline, "evm-fund", "bank", "send", "validator", sender, "10000000unibi")

    cast = [
        "cast", "send", "--json", "--rpc-url", evm_url, "--keystore", str(keydir / "sender"),
        "--password", "", "--legacy", "--gas-price", "1000000000000", "--gas-limit", "900000",
    ]
    bytecode = json.loads(TEST_ERC20.read_text())["bytecode"]
    deployed = json.loads(runner.command([*cast, "--create", bytecode]))
    evm_contract = deployed["contractAddress"]
    if not evm_contract or int(str(deployed["status"]), 0) != 1:
        raise ValueError("ERC-20 fixture deployment failed")

    def evm_transfer(phase: str, amount: str) -> tuple[str, dict]:
        result = json.loads(runner.command([
            *cast, evm_contract, "transfer(address,uint256)", EVM_RECIPIENT, amount,
        ]))
        hash_ = result["transactionHash"]
        return hash_, capture_evm(runner, evm_url, phase, hash_, evm_contract)

    def verify_balances(binary: Path, label: str, expected_bank: int, expected_erc20: int) -> None:
        bank = runner.query(binary, "bank", "balance", recipient, "unibi")
        calldata = "0x70a08231" + EVM_RECIPIENT[2:].rjust(64, "0")
        erc20 = runner.wait(
            f"{label} ERC-20 balance",
            lambda: rpc_post(evm_url, "eth_call", [{"to": evm_contract, "data": calldata}, "latest"]),
            timeout=45,
        )
        bank_amount, erc20_amount = int(bank["amount"]), int(erc20, 16)
        runner.save(f"{label}-balances", {"bank_unibi": bank_amount, "erc20": erc20_amount})
        if (bank_amount, erc20_amount) != (expected_bank, expected_erc20):
            raise ValueError(f"{label}: unexpected bank and ERC-20 balances: {bank_amount}, {erc20_amount}")

    before = transfer_fixtures(runner, runner.baseline, "before", validator, recipient, wasm_address, "27")
    old_search = [capture_search(runner, runner.baseline, f"before-{f.event_type}", f) for f in before]
    old_evm_hash, old_evm = evm_transfer("before", "7")
    verify_balances(runner.baseline, "before", 54, 7)
    old_block = runner.rpc_query("block", height=before[0].height)
    v1_results = runner.rpc_query("block_results", height=before[0].height)
    if not {"begin_block_events", "end_block_events"}.issubset(v1_results):
        raise ValueError("Baseline did not expose ABCI v1 block results")
    runner.save("abci1-block-results", v1_results)

    # Leave enough blocks for the native governance voting period and for its
    # passing status to be saved before the baseline halts.
    upgrade_height = runner.height() + 100
    authority = runner.governance_authority()
    proposal_id = runner.proposal(
        runner.baseline, UPGRADE_NAME, runner.plan_message(authority, UPGRADE_NAME, height=upgrade_height),
    )
    runner.wait("the ABCI v2 upgrade and subsequent blocks", lambda: runner.height() >= upgrade_height + 5)
    current = runner.home / "cosmovisor/current"
    expected = runner.home / "cosmovisor/upgrades" / UPGRADE_NAME
    if current.resolve() != expected.resolve():
        raise ValueError(f"Cosmovisor did not select {UPGRADE_NAME}: {current.resolve()}")
    applied = runner.query(runner.candidate, "upgrade", "applied", UPGRADE_NAME)
    if int(applied.get("height") or applied.get("header", {}).get("height", 0)) != upgrade_height:
        raise ValueError(f"Unexpected applied upgrade result: {applied}")
    runner.save("abci2-applied", applied)
    shutil.copy2(runner.home / "data/upgrade-info.json", runner.evidence / "abci2-upgrade-info.json")
    runner.capture_blocks("abci2-cutover", upgrade_height)
    v2_results = runner.rpc_query("block_results", height=upgrade_height + 1)
    header = runner.rpc_query("block", height=upgrade_height + 2)["block"]["header"]
    if "finalize_block_events" not in v2_results or not v2_results.get("app_hash"):
        raise ValueError("Candidate did not expose native FinalizeBlock results")
    if base64.b64decode(v2_results["app_hash"]) != bytes.fromhex(header["app_hash"]):
        raise ValueError("FinalizeBlock app hash disagrees with the next committed header")
    if runner.rpc_query("block", height=before[0].height)["block_id"] != old_block["block_id"]:
        raise ValueError("The pre-upgrade block ID changed across the switch")
    verify_balances(runner.candidate, "after-cutover", 54, 7)

    after = transfer_fixtures(runner, runner.candidate, "after", validator, recipient, wasm_address, "31")
    new_search = [capture_search(runner, runner.candidate, f"after-{f.event_type}", f) for f in after]
    new_evm_hash, new_evm = evm_transfer("after", "11")
    verify_balances(runner.candidate, "after-transfers", 116, 18)

    def verify_retained(label: str) -> None:
        for fixture, expected_search in zip(before + after, old_search + new_search, strict=True):
            observed = capture_search(runner, runner.candidate, f"{label}-{fixture.height}-{fixture.event_type}", fixture)
            if observed != expected_search:
                raise ValueError(f"{label}: historical search changed at height {fixture.height}")
        for tx_hash, expected_receipt in ((old_evm_hash, old_evm), (new_evm_hash, new_evm)):
            if capture_evm(runner, evm_url, f"{label}-{tx_hash}", tx_hash, evm_contract) != expected_receipt:
                raise ValueError(f"{label}: historical EVM receipt changed for {tx_hash}")

    verify_retained("after-cutover")
    restart_height = runner.height()
    runner.stop()
    runner.start()
    runner.wait("continued blocks after ABCI v2 restart", lambda: runner.height() >= restart_height + 3)
    if current.resolve() != expected.resolve():
        raise ValueError("Restart did not keep the candidate binary")
    verify_retained("after-restart")
    verify_balances(runner.candidate, "after-restart", 116, 18)
    runner.save("result", {
        "passed": True, "mode": "abci2", "proposal_id": proposal_id,
        "upgrade_height": upgrade_height, "restart_height": restart_height,
        "final_height": runner.height(), "run_dir": str(runner.root),
    })
