//! The contract calls that the registry named in x/sudo asks for at the start
//! and end of a block, as `x/wasm/keeper/abci_hooks.go` runs them.

use nibiru_node_fees::TxGas;
use nibiru_node_store::Overlay;
use nibiru_node_types::{Event, KvWrite};
use nibiru_node_wasm_host::{self as wasm, Ctx, State};
use serde::{Deserialize, Serialize};
use serde_json::{json, value::RawValue};

use crate::mint::{event, tolerate};
use crate::modules::Modules;
use crate::steps::{sudo_text, Block};
use crate::tx::go_json;
use crate::Result;

const MAX_CALLS: usize = 32;
const MAX_MESSAGE_SIZE: usize = 16 * 1024;

#[derive(Deserialize, Serialize)]
struct Call {
    contract_addr: String,
    msg: Box<RawValue>,
}

#[derive(Serialize)]
struct Failure {
    idx: usize,
    contract_addr: String,
    reason: String,
    wasm_sudo_msg: String,
}

pub(crate) fn begin_hooks(
    modules: &Modules,
    state: &mut dyn KvWrite,
    block: &Block,
    registry: &[u8],
) -> Result<Vec<Event>> {
    run(modules, state, block, registry, "begin_block")
}

pub(crate) fn end_hooks(
    modules: &Modules,
    state: &mut dyn KvWrite,
    block: &Block,
    registry: &[u8],
) -> Result<Vec<Event>> {
    run(modules, state, block, registry, "end_block")
}

/// Runs each call on its own: one that fails leaves only its reason.
fn run(
    modules: &Modules,
    state: &mut dyn KvWrite,
    block: &Block,
    registry: &[u8],
    hook: &str,
) -> Result<Vec<Event>> {
    let calls = match plan(modules, state, block, registry, hook)? {
        Ok(calls) => calls,
        Err(error) => {
            let kind = format!("wasm_block_hook/{hook}_failed");
            let module = ("module", "wasm".into());
            return Ok(vec![event(&kind, &[module, ("error", error)])]);
        }
    };
    let mut events = vec![];
    let mut failures = vec![];
    for (idx, call) in calls.iter().enumerate() {
        let result = match check(idx, call) {
            Ok((contract, msg)) => {
                let gas = &mut TxGas::unbounded(u64::MAX);
                let ctx = &Ctx::new(block.ctx);
                match sudo_text(&modules.wasm, state, ctx, &contract, gas, msg) {
                    Ok((_, own)) => Ok(own),
                    Err(error) => Err(tolerate(error)?),
                }
            }
            Err(reason) => Err(reason),
        };
        match result {
            Ok(own) => events.extend(own),
            Err(reason) => failures.push(Failure {
                idx,
                contract_addr: call.contract_addr.clone(),
                reason,
                wasm_sudo_msg: go_json(call),
            }),
        }
    }
    let mut summary = vec![
        ("module", "wasm".into()),
        ("hook", hook.into()),
        ("total", calls.len().to_string()),
    ];
    if !failures.is_empty() {
        summary.push(("failures", go_json(&failures)));
    }
    events.push(event("wasm_block_hook/summary", &summary));
    Ok(events)
}

/// Asks the registry for its calls. The inner error is the registry's own.
fn plan(
    modules: &Modules,
    state: &mut dyn KvWrite,
    block: &Block,
    registry: &[u8],
    hook: &str,
) -> Result<std::result::Result<Vec<Call>, String>> {
    let run = &mut State {
        store: &mut Overlay::new(&*state),
        gas: &mut TxGas::unbounded(u64::MAX),
        events: &mut vec![],
    };
    let msg = json!({ format!("{hook}_plan"): {} }).to_string();
    let ctx = &Ctx::new(block.ctx);
    let answer = modules.wasm.query_smart(ctx, run, registry, msg.as_bytes());
    let answer = match answer {
        Ok(answer) => answer,
        Err(error) => {
            let text = tolerate(error)?;
            return Ok(Err(format!("query wasm block hook registry: {text}")));
        }
    };
    let calls: Vec<Call> = match serde_json::from_slice(&answer) {
        Ok(calls) => calls,
        Err(error) => {
            return Ok(Err(format!(
                "decode wasm block hook registry response: {error}"
            )))
        }
    };
    if calls.len() > MAX_CALLS {
        return Ok(Err(format!(
            "too many wasm sudo msg calls: got {}, max {MAX_CALLS}",
            calls.len()
        )));
    }
    Ok(Ok(calls))
}

/// The address and message of a call that may run.
fn check(
    idx: usize,
    call: &Call,
) -> std::result::Result<(Vec<u8>, &str), String> {
    let invalid = |text: String| format!("wasm sudo msg {idx} {text}");
    let contract = wasm::decode_address(&call.contract_addr)
        .map_err(|e| invalid(format!("target address: {e}")))?;
    if contract.len() != 32 {
        let len = contract.len();
        return Err(invalid(format!(
            "target address must be 32 bytes, got {len}"
        )));
    }
    let size = call.msg.get().len();
    if size > MAX_MESSAGE_SIZE {
        return Err(invalid(format!(
            "msg too large: got {size} bytes, max {MAX_MESSAGE_SIZE}"
        )));
    }
    if !call.msg.get().starts_with('{') {
        return Err(invalid("msg must be a JSON object".into()));
    }
    Ok((contract, call.msg.get()))
}

#[cfg(test)]
mod tests {
    use nibiru_node_store::apply;
    use nibiru_node_types::{AnyMsg, BlockCtx, KvRead, MemStore};
    use nibiru_node_wasm_host::{encode_address, keys, proto::*};
    use prost::Message;
    use serde_json::Value;

    use super::*;
    use crate::steps::tests::modules;

    /// The tester contract is the registry and the target.
    #[test]
    fn calls_of_the_registry_run_on_their_own() {
        let dir = tempfile::tempdir().unwrap();
        let modules = modules(dir.path());
        let mut state = MemStore::default();
        let ctx = BlockCtx {
            chain_id: "nibiru-test".into(),
            height: 9,
            time_unix_nanos: 1_000_000_000,
            ..Default::default()
        };
        let block = Block {
            ctx: &ctx,
            header: &Default::default(),
            votes: &[],
            misbehavior: &[],
        };
        let send = |state: &mut MemStore, name: &str, value: Vec<u8>| {
            let mut branch = Overlay::new(&*state);
            let run = &mut State {
                store: &mut branch,
                gas: &mut TxGas::finite(u64::MAX),
                events: &mut vec![],
            };
            let type_url = format!("/cosmwasm.wasm.v1.{name}");
            let msg = AnyMsg { type_url, value };
            let ctx = &Ctx::new(&ctx);
            let host = &modules.wasm;
            let data = host.run_message_as(ctx, run, &[1; 20], &msg).unwrap();
            apply(branch.into_batch(), state).unwrap();
            data
        };
        let sender = encode_address(&[1; 20]);
        let everybody = AccessConfig {
            permission: 3,
            ..Default::default()
        };
        let params = Params {
            code_upload_access: everybody.clone(),
            instantiate_default_permission: everybody.permission,
        };
        state.set(&keys::params(), &params.encode_to_vec()).unwrap();
        let wasm = concat!(
            env!("CARGO_MANIFEST_DIR"),
            "/../../../x/wasm/testdata/wasm_block_hooks_tester.wasm"
        );
        let store = MsgStoreCode {
            sender: sender.clone().into(),
            wasm_byte_code: std::fs::read(wasm).unwrap(),
            ..Default::default()
        };
        send(&mut state, "MsgStoreCode", store.encode_to_vec());
        let new = MsgInstantiateContract {
            sender: sender.into(),
            code_id: 1,
            label: "tester".into(),
            msg: b"{}".to_vec(),
            ..Default::default()
        };
        send(&mut state, "MsgInstantiateContract", new.encode_to_vec());
        let contract = keys::classic_address(1, 1);
        let configure = |state: &mut MemStore, config: Value| {
            let msg = json!({ "config": config }).to_string();
            let mut branch = Overlay::new(&*state);
            let run = &mut State {
                store: &mut branch,
                gas: &mut TxGas::finite(50_000_000),
                events: &mut vec![],
            };
            let ctx = &Ctx::new(&ctx);
            let host = &modules.wasm;
            host.execute(ctx, run, &contract, &[1; 20], msg.as_bytes(), &[])
                .unwrap();
            apply(branch.into_batch(), state).unwrap();
        };
        let count = |state: &MemStore| {
            let key = [&keys::contract_store(&contract)[..], b"state"].concat();
            let record = state.get(&key).unwrap().unwrap();
            let record: Value = serde_json::from_slice(&record).unwrap();
            record["count"].clone()
        };

        let own = encode_address(&contract);
        let call = |msg: Value| json!({ "contract_addr": own, "msg": msg });
        configure(
            &mut state,
            json!({ "wasm_sudo_msg_calls": [
                call(json!({ "increment": { "by": 2 } })),
                call(json!({ "fail_after_write": { "by": 40 } })),
                { "contract_addr": "nibi1", "msg": { "set": { "count": 9 } } },
                call(json!({ "increment": { "by": 3 } })),
            ] }),
        );
        let events = begin_hooks(&modules, &mut state, &block, &contract);
        let events = events.unwrap();
        assert_eq!(count(&state), json!(5), "a failed call leaves no write");
        let kinds: Vec<_> = events.iter().map(|e| e.kind.as_str()).collect();
        let want = ["sudo", "wasm", "sudo", "wasm", "wasm_block_hook/summary"];
        assert_eq!(kinds, want);
        let summary = &events[4].attributes;
        let texts: Vec<_> = summary[..3].iter().map(|a| &a.1[..]).collect();
        assert_eq!(texts, ["wasm", "begin_block", "4"]);
        let failures: Value = serde_json::from_str(&summary[3].1).unwrap();
        let reason = |i: usize| failures[i]["reason"].as_str().unwrap();
        assert_eq!(failures.as_array().unwrap().len(), 2);
        assert_eq!(failures[0]["idx"], 1);
        assert!(reason(0).contains("fixture sudo failure after write"));
        assert_eq!(failures[1]["idx"], 2);
        assert!(reason(1).starts_with("wasm sudo msg 2 target address: "));

        configure(&mut state, json!({ "query_error": true }));
        let events = end_hooks(&modules, &mut state, &block, &contract);
        let events = events.unwrap();
        assert_eq!(events.len(), 1);
        assert_eq!(events[0].kind, "wasm_block_hook/end_block_failed");
        let error = &events[0].attributes[1].1;
        assert!(error.contains("fixture registry query error"), "{error}");
    }
}
