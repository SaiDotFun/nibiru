"""Token factory, evidence, governance's parameters of auth and bank, sudo and
inflation."""

import json
import re

from common import height, next_block, wait


def coins(amount, denom="unibi"):
    return [{"denom": denom, "amount": str(amount)}]


def before(c):
    for key in ("a", "b"):
        c.run("keys", "add", key, "--keyring-backend", "test")
        c.tx("bank", "send", c.address(), c.address(key=key), "2000000000unibi")
    # The upgrade moves these into the contract.
    c.tx("tokenfactory", "create-denom", "gold")
    c.tx("tokenfactory", "mint", f"1000000tf/{c.address()}/gold", "--mint-to", c.address())


def scenario(c):
    node0, a, b = c.address(), c.address(key="a"), c.address(key="b")

    def module(name):
        return re.search(r"nibi1[0-9a-z]+", json.dumps(c.query("auth", "module-account", name))).group()

    gov, collector = module("gov"), module("fee_collector")

    def do(what, message, key="a", **options):
        c.do(what, message, key, **options)

    def native(module, name, **fields):
        return {"@type": f"/nibiru.{module}.v1.{name}", **fields}

    def tf(name, sender, **fields):
        return native("tokenfactory", name, sender=sender, **fields)

    def send(sender, to, amount):
        return {"@type": "/cosmos.bank.v1beta1.MsgSend", "from_address": sender, "to_address": to, "amount": amount}

    gold, silver = f"tf/{node0}/gold", f"tf/{node0}/silver"

    def metadata(denom, name="Silver & <co>", **more):
        return {
            "description": "",
            "base": denom,
            "display": "SLV",
            "name": name,
            "symbol": "SLV",
            "uri": "",
            "uri_hash": "",
            "denom_units": [
                {"denom": denom, "exponent": 0, "aliases": []},
                {"denom": "SLV", "exponent": 6, "aliases": ["silver"]},
            ],
            **more,
        }

    # Only the root or a tf_oper may create a denom.
    create = tf("MsgCreateDenom", node0, subdenom="silver")
    do("create denom", create, "node0")
    do("create denom again", create, "node0", ok=False)
    do("create denom, not allowed", tf("MsgCreateDenom", a, subdenom="x"), ok=False)
    do("create denom, out of gas", tf("MsgCreateDenom", node0, subdenom="y"), "node0", ok=None, gas=150_000)

    def mint(sender, amount, denom=silver, to=""):
        return tf("MsgMint", sender, coin=coins(amount, denom)[0], mint_to=to)

    def burn(sender, amount, denom=silver, of=""):
        return tf("MsgBurn", sender, coin=coins(amount, denom)[0], burn_from=of)

    do("mint to b", mint(node0, 500, to=b), "node0")
    do("mint to oneself", mint(node0, 70), "node0")
    do("mint gold", mint(node0, 70, gold, a), "node0")
    do("mint by another", mint(b, 5), "b", ok=False)
    do("mint an unknown denom", mint(node0, 5, f"tf/{node0}/no"), "node0", ok=False)
    do("mint to a module", mint(node0, 5, to=collector), "node0", ok=False)
    do("mint to gov", mint(node0, 5, to=gov), "node0", ok=False)
    do("mint, little gas", mint(node0, 5), "node0", ok=None, gas=90_000)
    do("burn from b", burn(node0, 100, of=b), "node0")
    do("burn one's own", burn(node0, 20), "node0")
    do("burn too much", burn(node0, 10**9, of=b), "node0", ok=False)
    do("burn from a module", burn(node0, 1, of=collector), "node0", ok=False)
    do("burn by another", burn(a, 1, of=b), ok=False)
    do("burn unibi", tf("MsgBurnNative", a, coin=coins(9)[0]))
    do("burn unibi, too much", tf("MsgBurnNative", a, coin=coins(10**15)[0]), ok=False)
    do("burn silver as native", tf("MsgBurnNative", b, coin=coins(9, silver)[0]), "b")
    do("metadata", tf("MsgSetDenomMetadata", node0, metadata=metadata(silver)), "node0")
    do("metadata by another", tf("MsgSetDenomMetadata", a, metadata=metadata(silver)), ok=False)
    do("metadata by the root", tf("MsgSudoSetDenomMetadata", node0, metadata=metadata(gold, "Gold")), "node0")
    do(
        "metadata by the root of unibi",
        tf("MsgSudoSetDenomMetadata", node0, metadata=metadata("unibi", "Nibi")),
        "node0",
    )
    do("root's metadata by another", tf("MsgSudoSetDenomMetadata", a, metadata=metadata(gold)), ok=False)
    do("new admin", tf("MsgChangeAdmin", node0, denom=silver, new_admin=b), "node0")
    do("new admin by the old one", tf("MsgChangeAdmin", node0, denom=silver, new_admin=node0), "node0", ok=False)
    do("new admin, unknown denom", tf("MsgChangeAdmin", node0, denom=f"tf/{node0}/no", new_admin=b), "node0", ok=False)
    do("mint by the new admin", mint(b, 11, to=a), "b")
    # An account that does not exist yet.
    do(
        "mint to a new account",
        mint(b, 11, to=c.run("debug", "addr", "33" * 20).split("nibi1")[1].split()[0].join(["nibi1", ""])),
        "b",
    )
    do(
        "factory parameters by a user",
        {
            "@type": "/nibiru.tokenfactory.v1.MsgUpdateModuleParams",
            "authority": a,
            "params": {"denom_creation_gas_consume": "5"},
        },
        ok=False,
    )

    evidence = {
        "@type": "/cosmos.evidence.v1beta1.Equivocation",
        "height": "5",
        "time": "2026-01-01T00:00:00Z",
        "power": "1",
        "consensus_address": "nibivalcons1x",
    }
    do(
        "submit evidence",
        {"@type": "/cosmos.evidence.v1beta1.MsgSubmitEvidence", "submitter": a, "evidence": evidence},
        ok=False,
    )

    proposals = 1

    def propose(title, messages, want="PASSED"):
        nonlocal proposals
        do(
            f"propose: {title}",
            {
                "@type": "/cosmos.gov.v1.MsgSubmitProposal",
                "messages": messages,
                "initial_deposit": coins(10_000_000),
                "proposer": node0,
                "metadata": "",
                "title": title,
                "summary": title,
            },
            "node0",
        )
        proposals += 1
        c.tx("gov", "vote", str(proposals), "yes")

        def found():
            p = c.query("gov", "proposal", str(proposals))
            return p.get("proposal", p)["status"] == f"PROPOSAL_STATUS_{want}"

        wait(f"proposal {proposals} {want}", found)
        print(f"height {height()}: {title}: {want}", flush=True)

    def by_gov(name, **fields):
        return {"@type": f"/{name}", "authority": gov, **fields}

    auth = {
        "max_memo_characters": "300",
        "tx_sig_limit": "7",
        "tx_size_cost_per_byte": "11",
        "sig_verify_cost_ed25519": "590",
        "sig_verify_cost_secp256k1": "1001",
    }
    propose(
        "parameters",
        [
            by_gov("cosmos.auth.v1beta1.MsgUpdateParams", params=auth),
            by_gov("cosmos.bank.v1beta1.MsgUpdateParams", params={"send_enabled": [], "default_send_enabled": True}),
            by_gov(
                "cosmos.bank.v1beta1.MsgSetSendEnabled",
                use_default_for=[],
                send_enabled=[{"denom": gold, "enabled": False}, {"denom": silver, "enabled": True}],
            ),
            by_gov("nibiru.tokenfactory.v1.MsgUpdateModuleParams", params={"denom_creation_gas_consume": "3000000"}),
        ],
    )
    do("send gold", send(a, b, coins(1, gold)), ok=False)
    do("send silver", send(a, b, coins(1, silver)))
    do("create denom at the new price", tf("MsgCreateDenom", node0, subdenom="bronze"), "node0")
    propose(
        "gold again", [by_gov("cosmos.bank.v1beta1.MsgSetSendEnabled", send_enabled=[], use_default_for=[gold, "abc"])]
    )
    do("send gold again", send(a, b, coins(1, gold)))
    do(
        "auth parameters by a user",
        {"@type": "/cosmos.auth.v1beta1.MsgUpdateParams", "authority": a, "params": auth},
        ok=False,
    )

    def sudo(name, sender, **fields):
        return native("sudo", name, sender=sender, **fields)

    do(
        "role members",
        sudo("MsgUpdateRoleMembers", node0, role="tf_oper", add=[a, "0x" + "0a" * 20], remove=[]),
        "node0",
    )
    do("role members by another", sudo("MsgUpdateRoleMembers", b, role="tf_oper", add=[b], remove=[]), "b", ok=False)
    do("create denom by a tf_oper", tf("MsgCreateDenom", a, subdenom="x"))
    do("remove a member", sudo("MsgUpdateRoleMembers", node0, role="tf_oper", add=[], remove=[a]), "node0")
    do("chain_params", sudo("MsgUpdateRoleMembers", node0, role="chain_params", add=[a], remove=[]), "node0")
    do("inflation on", native("inflation", "MsgToggleInflation", sender=a, enable=True))
    do("inflation by another", native("inflation", "MsgToggleInflation", sender=b, enable=False), "b", ok=False)
    do(
        "inflation parameters",
        native(
            "inflation",
            "MsgEditInflationParams",
            sender=a,
            inflation_enabled=False,
            polynomial_factors=[],
            inflation_distribution=None,
            epochs_per_period="31",
        ),
    )
    split = {"staking_rewards": "0.3", "community_pool": "0.5", "strategic_reserves": "0.2"}
    do(
        "inflation split",
        native(
            "inflation",
            "MsgEditInflationParams",
            sender=a,
            inflation_enabled=False,
            polynomial_factors=["1.5", "0", "0", "0", "0", "-2"],
            inflation_distribution=split,
        ),
    )
    actors = {"senders": [b], "contracts": [], "always_zero_gas_contracts": ["0x" + "0a" * 20]}
    do("zero gas actors", sudo("MsgEditZeroGasActors", a, actors=actors))
    do("zero gas actors by another", sudo("MsgEditZeroGasActors", b, actors=actors), "b", ok=False)
    # Any contract will do. Each block asks it for hooks while it is set.
    contract = c.query("wasm", "list-contract-by-code", "1")["contracts"][0]
    hooks = {"action": "edit_wasm_block_hooks_contract", "contracts": [contract]}
    do("hooks contract by another", sudo("MsgEditSudoers", b, **hooks), "b", ok=False)
    do("hooks contract", sudo("MsgEditSudoers", node0, **hooks), "node0")
    for _ in range(3):
        next_block()
    do(
        "no hooks contract",
        sudo("MsgEditSudoers", node0, action="edit_wasm_block_hooks_contract", contracts=[""]),
        "node0",
    )
    do("new root by another", sudo("MsgChangeRoot", b, new_root=b), "b", ok=False)
    do("new root", sudo("MsgChangeRoot", node0, new_root=b), "node0")
    do("the old root", sudo("MsgChangeRoot", node0, new_root=node0), "node0", ok=False)
    next_block()
