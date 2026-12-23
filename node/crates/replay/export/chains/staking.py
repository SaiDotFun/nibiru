"""Staking, slashing, distribution and gov, with transfers and a contract in the
same blocks. The second validator has no node, so it misses blocks and is jailed."""

import base64
import json
import re

from common import height, next_block, rpc, wait
from hooks import REFLECT

USERS = ("a", "b", "new")


def coins(amount):
    return [{"denom": "unibi", "amount": str(amount)}]


def genesis(app):
    app["slashing"]["params"].update(signed_blocks_window="10", downtime_jail_duration="4s")
    app["staking"]["params"]["unbonding_time"] = "8s"


def before(c):
    for key in USERS:
        c.run("keys", "add", key, "--keyring-backend", "test")
        c.tx("bank", "send", c.address(), c.address(key), "2000000000unibi")


def attribute(result, key):
    return next(x["value"] for e in result["events"] for x in e["attributes"] if x["key"] == key)


def scenario(c):
    at = {key: c.address(key) for key in ("node0", *USERS)}
    vals = {
        key: c.run("keys", "show", key, "-a", "--bech", "val", "--keyring-backend", "test").strip()
        for key in ("node0", "new")
    }
    gov = re.search(r"nibi1[0-9a-z]+", json.dumps(c.query("auth", "module-account", "gov"))).group()

    def together(*sent):
        """Sends (key, whether it works, messages...) of different accounts at once."""
        signed = [(key, ok, c.sign_messages(list(messages), key)) for key, ok, *messages in sent]
        next_block()
        results = []
        for key, ok, tx_hash in [(key, ok, c.broadcast(tx)) for key, ok, tx in signed]:
            found = c.result(tx_hash)
            result = found["tx_result"]
            print(f"height {found['height']}: {key}: {result['codespace']} {result['code']}", flush=True)
            assert (result["code"] == 0) == ok, result["log"]
            results.append(found)
        return results

    def staking(name, key, amount, **fields):
        message = {"@type": f"/cosmos.staking.v1beta1.{name}", "delegator_address": at[key], **fields}
        return message | {"amount": coins(amount)[0]}

    def delegate(key, to, amount):
        return staking("MsgDelegate", key, amount, validator_address=vals[to])

    def undelegate(key, source, amount):
        return staking("MsgUndelegate", key, amount, validator_address=vals[source])

    def redelegate(key, source, to, amount):
        path = {"validator_src_address": vals[source], "validator_dst_address": vals[to]}
        return staking("MsgBeginRedelegate", key, amount, **path)

    def rewards(key, source):
        name = "/cosmos.distribution.v1beta1.MsgWithdrawDelegatorReward"
        return {"@type": name, "delegator_address": at[key], "validator_address": vals[source]}

    def commission(key):
        name = "/cosmos.distribution.v1beta1.MsgWithdrawValidatorCommission"
        return {"@type": name, "validator_address": vals[key]}

    def send(key, to, amount):
        name = "/cosmos.bank.v1beta1.MsgSend"
        return {"@type": name, "from_address": at[key], "to_address": at[to], "amount": coins(amount)}

    def edit(key, moniker, rate=None):
        text = dict.fromkeys(("identity", "website", "security_contact", "details"), "[do-not-modify]")
        return {
            "@type": "/cosmos.staking.v1beta1.MsgEditValidator",
            "description": {"moniker": moniker, **text},
            "validator_address": vals[key],
            "commission_rate": rate,
            "min_self_delegation": None,
        }

    create = {
        "@type": "/cosmos.staking.v1beta1.MsgCreateValidator",
        "description": {"moniker": "new", "identity": "", "website": "", "security_contact": "", "details": ""},
        "commission": {"rate": "0.05", "max_rate": "0.2", "max_change_rate": "0.01"},
        "min_self_delegation": "1",
        "delegator_address": at["new"],
        "validator_address": vals["new"],
        "pubkey": {"@type": "/cosmos.crypto.ed25519.PubKey", "key": base64.b64encode(b"\x07" * 32).decode()},
        "value": coins(3_000_000)[0],
    }

    def validators(count):
        wait(f"{count} validators", lambda: len(rpc("validators")["validators"]) == count)
        print(f"height {height()}: {count} validators", flush=True)

    # A contract that sends the messages its owner gives it.
    stored = c.result(c.broadcast(c.sign("wasm", "store", str(c.checkout / REFLECT))))["tx_result"]
    made = c.do(
        "instantiate",
        {
            "@type": "/cosmwasm.wasm.v1.MsgInstantiateContract",
            "sender": at["node0"],
            "admin": "",
            "code_id": attribute(stored, "code_id"),
            "label": "x",
            "msg": {},
            "funds": coins(20_000_000),
        },
    )
    contract = attribute(made, "_contract_address")

    def reflected(*messages):
        return {
            "@type": "/cosmwasm.wasm.v1.MsgExecuteContract",
            "sender": at["node0"],
            "contract": contract,
            "msg": {"reflect_msg": {"msgs": list(messages)}},
            "funds": [],
        }

    # Powers change, and a validator joins.
    together(
        ("a", True, delegate("a", "node0", 40_000_000), send("a", "b", 5)),
        ("b", True, delegate("b", "node0", 7_000_001)),
        ("new", True, create),
    )
    validators(2)
    pay = {"bank": {"send": {"to_address": at["b"], "amount": coins(9)}}}
    stake = {"staking": {"delegate": {"validator": vals["node0"], "amount": coins(5_000_000)[0]}}}
    together(
        ("a", True, redelegate("a", "node0", "new", 6_000_000)),
        ("b", False, undelegate("b", "node0", 900_000_000)),
        ("new", False, create),
        ("node0", True, reflected(pay, stake)),
    )
    _, undelegated, _, _ = together(
        ("a", False, redelegate("a", "new", "node0", 1_000_000)),  # still on its way
        ("b", True, undelegate("b", "node0", 2_000_000)),
        ("new", True, edit("new", "newer")),
        ("node0", True, commission("node0"), rewards("node0", "node0")),
    )
    cancel = staking(
        "MsgCancelUnbondingDelegation",
        "b",
        500_000,
        validator_address=vals["node0"],
        creation_height=undelegated["height"],
    )
    together(
        ("a", True, rewards("a", "node0"), delegate("a", "node0", 1_000_000)),
        ("b", True, cancel),
        ("new", False, edit("new", "newest", "0.06")),  # once in 24 hours
        ("node0", True, reflected({"distribution": {"withdraw_delegator_reward": {"validator": vals["node0"]}}})),
    )
    together(("b", False, rewards("b", "new")), ("a", True, send("a", "node0", 1)))

    # Its missed blocks jail the validator, and it comes back.
    validators(1)
    next_block()
    unjail = {"@type": "/cosmos.slashing.v1beta1.MsgUnjail", "validator_addr": vals["new"]}
    together(("new", False, unjail), ("a", True, undelegate("a", "new", 1_000_000)))
    c.do(
        "fund",
        {
            "@type": "/cosmos.distribution.v1beta1.MsgFundCommunityPool",
            "depositor": at["a"],
            "amount": coins(7_000_000),
        },
        "a",
    )
    for _ in range(14):  # longer than the jail
        next_block()
    together(("new", True, unjail), ("b", True, delegate("b", "new", 2_000_000)))
    validators(2)

    def propose(*messages):
        return {
            "@type": "/cosmos.gov.v1.MsgSubmitProposal",
            "messages": messages,
            "initial_deposit": coins(10_000_000),
            "proposer": at["node0"],
            "metadata": "",
            "title": "x",
            "summary": "x",
        }

    def vote(key, proposal, **options):
        return {
            "@type": "/cosmos.gov.v1.MsgVoteWeighted",
            "proposal_id": str(proposal),
            "voter": at[key],
            "metadata": "",
            "options": [{"option": f"VOTE_OPTION_{o}", "weight": w} for o, w in options.items()],
        }

    def ends(proposal, want):
        def found():
            p = c.query("gov", "proposal", str(proposal))
            return p.get("proposal", p)["status"] == f"PROPOSAL_STATUS_{want}"

        wait(f"proposal {proposal} {want}", found)
        print(f"height {height()}: proposal {proposal} is {want}", flush=True)

    # The upgrade was proposal 1.
    params = c.query("staking", "params")
    params = params.get("params", params) | {"max_entries": 9}
    spend = {
        "@type": "/cosmos.distribution.v1beta1.MsgCommunityPoolSpend",
        "authority": gov,
        "recipient": at["b"],
        "amount": coins(12_345),
    }
    update = {"@type": "/cosmos.staking.v1beta1.MsgUpdateParams", "authority": gov, "params": params}
    together(("node0", True, propose(spend, update)), ("a", True, send("a", "b", 2)))
    together(("node0", True, vote("node0", 2, YES="0.7", ABSTAIN="0.3")), ("a", True, vote("a", 2, NO="1")))
    ends(2, "PASSED")
    together(("node0", True, propose(spend)))
    together(("node0", True, vote("node0", 3, NO="1")), ("b", True, undelegate("b", "node0", 1_000_000)))
    ends(3, "REJECTED")
