"""A contract that lists calls for the start and end of each block.

A call that runs out of gas is not here: its meter has no limit. A sub-message
with a gas limit that runs out is.
"""

from common import next_block

TESTER = "x/wasm/testdata/wasm_block_hooks_tester.wasm"
REFLECT = "lib/wasmvm/testdata/reflect.wasm"


def scenario(c):
    node0 = c.address()

    def attribute(result, key):
        return next(x["value"] for e in result["events"] for x in e["attributes"] if x["key"] == key)

    def store(path):
        found = c.result(c.broadcast(c.sign("wasm", "store", str(c.checkout / path), key="node0")))
        assert found["tx_result"]["code"] == 0, found["tx_result"]["log"]
        return attribute(found["tx_result"], "code_id")

    def instantiate(code):
        return attribute(
            c.do(
                "instantiate",
                {
                    "@type": "/cosmwasm.wasm.v1.MsgInstantiateContract",
                    "sender": node0,
                    "admin": "",
                    "code_id": code,
                    "label": "x",
                    "msg": {},
                    "funds": [],
                },
            ),
            "_contract_address",
        )

    def execute(what, contract, msg):
        c.do(
            what,
            {
                "@type": "/cosmwasm.wasm.v1.MsgExecuteContract",
                "sender": node0,
                "contract": contract,
                "msg": msg,
                "funds": [],
            },
        )

    def config(what, blocks=3, **fields):
        execute(what, registry, {"config": {"count": None, "query_error": None, "wasm_sudo_msg_calls": None, **fields}})
        for _ in range(blocks):
            next_block()

    def hooks(what, contract):
        c.do(
            what,
            {
                "@type": "/nibiru.sudo.v1.MsgEditSudoers",
                "sender": node0,
                "action": "edit_wasm_block_hooks_contract",
                "contracts": [contract],
            },
        )

    def call(contract, **msg):
        return {"contract_addr": contract, "msg": msg}

    tester = store(TESTER)
    registry, target = instantiate(tester), instantiate(tester)
    hooks("hooks contract, no calls", registry)
    next_block()
    add = call(target, increment={"by": 3})
    config("one call", wasm_sudo_msg_calls=[add])
    config(
        "calls that work and fail",
        wasm_sudo_msg_calls=[
            add,
            call(target, fail_before_write={}),
            call(target, fail_after_write={"by": 100}),
            call(target, no={}),
            call("nibi1x", set={"count": 1}),
            call(node0, set={"count": 1}),
            call(registry, increment={"by": 1}),
            {"contract_addr": target, "msg": [1]},
            add,
        ],
    )
    config("the plan fails", query_error=True)
    config("33 calls, one too many", query_error=False, wasm_sudo_msg_calls=[add] * 33)
    config("it sets the count", wasm_sudo_msg_calls=[call(target, set={"count": 7}), add])
    hooks("no hooks contract", "")
    next_block()

    reflect = instantiate(store(REFLECT))
    pay = {"bank": {"send": {"to_address": node0, "amount": [{"denom": "unibi", "amount": "1"}]}}}
    for limit in (1, 5_000):
        execute(
            f"sub-message with {limit} gas",
            reflect,
            {"reflect_sub_msg": {"msgs": [{"id": 1, "msg": pay, "gas_limit": limit, "reply_on": "always"}]}},
        )
