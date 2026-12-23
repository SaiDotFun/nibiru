//! The governance contract at the end of a block.

use nibiru_node_fees::{module_address, GasKv};
use nibiru_node_store::{apply, Overlay};
use nibiru_node_types::{AnyMsg, Event, GasMeter, KvRead, KvWrite};
use nibiru_node_wasm_host::{self as wasm, keys, sdk, Ctx, State, WasmHost};
use nibiru_std::proto::cosmos::gov::v1::MsgSubmitProposal;
use prost::Message;
use serde::Deserialize;
use serde_json::value::RawValue;

use crate::messages_gov::apply_gov_operation;
use crate::mint::tolerate;
use crate::modules::{run_module, unknown_message, Modules, WASM_PREFIX};
use crate::steps::Block;
use crate::Result;

/// The role of the governance contract.
pub(crate) const GOV: &str = "x/gov";

/// The only account that may end a block in the contract.
const ADAPTER: &str = "x-gov-adapter";

/// More than the contract's own limit for a proposal's messages.
const END_BLOCK_GAS: u64 = 1_000_000_000;

#[derive(Deserialize)]
#[serde(rename_all = "snake_case")]
enum GovMessage {
    ExecuteProposal { proposal_id: u64 },
}

/// Closes the proposals whose time is over, one per call.
pub(crate) fn end_gov(
    modules: &Modules,
    state: &mut dyn KvWrite,
    block: &Block,
    contract: &[u8],
) -> Result<Vec<Event>> {
    let mut events = vec![];
    // Most blocks need no call.
    while proposal_due(&*state, contract, block.ctx.time_unix_nanos)? {
        let (_, result) = modules.wasm.execute_callback(
            &Ctx::new(block.ctx),
            state,
            GOV,
            &module_address(ADAPTER),
            br#"{"end_block":{}}"#,
            END_BLOCK_GAS,
        );
        match result {
            Ok(own) => events.extend(own),
            // The failed step left no changes. The next block tries it again.
            Err(error) => {
                eprintln!("x-gov end block failed: {}", tolerate(error)?);
                break;
            }
        }
    }
    Ok(events)
}

/// Whether the contract is closing a proposal, or has one whose time is over.
fn proposal_due(state: &dyn KvRead, contract: &[u8], now: i64) -> Result<bool> {
    let store = keys::contract_store(contract);
    if state.get(&[&store[..], b"closing"].concat())?.is_some() {
        return Ok(true);
    }
    // A queue key holds the time in nanoseconds, then the proposal's id.
    let after = (now as u64).saturating_add(1).to_be_bytes();
    for queue in [
        &b"\0\x0einactive_queue\0\x08"[..],
        b"\0\x0cactive_queue\0\x08",
    ] {
        let start = [&store[..], queue].concat();
        let end = [&start[..], &after].concat();
        if let Some(first) = state.range(Some(&start), Some(&end), false)?.next()
        {
            first?;
            return Ok(true);
        }
    }
    Ok(false)
}

/// Applies a native operation of the governance contract.
pub(crate) fn apply_gov_message(
    host: &WasmHost,
    ctx: &Ctx,
    store: &mut dyn KvWrite,
    gas: &mut dyn GasMeter,
    events: &mut Vec<Event>,
    msg: &RawValue,
) -> wasm::Result<()> {
    if let Ok(GovMessage::ExecuteProposal { proposal_id }) =
        serde_json::from_str(msg.get())
    {
        return execute_proposal(host, ctx, store, gas, events, proposal_id);
    }
    let sender = ctx.callback_sender().unwrap_or_default();
    apply_gov_operation(store, gas, events, sender, msg)
}

/// Runs the messages of a passed proposal as the gov account. The Wasm host
/// drops their writes after an error, and here their events.
fn execute_proposal(
    host: &WasmHost,
    ctx: &Ctx,
    store: &mut dyn KvWrite,
    gas: &mut dyn GasMeter,
    events: &mut Vec<Event>,
    id: u64,
) -> wasm::Result<()> {
    if ctx.callback_sender() != Some(&module_address(ADAPTER)) {
        return Err(
            sdk::UNAUTHORIZED.wrap("only the end blocker executes proposals")
        );
    }
    let mut own = vec![];
    for msg in proposal_messages(store, gas, id)? {
        run_as_gov(host, ctx, store, gas, &mut own, &msg).map_err(|error| {
            match error {
                // Go turns a panic of a message into an ordinary error.
                wasm::Error::Panic(text) => wasm::Error::undefined(format!(
                    "proposal {id} message panicked: {text}"
                )),
                error => error,
            }
        })?;
    }
    events.extend(own);
    Ok(())
}

fn run_as_gov(
    host: &WasmHost,
    ctx: &Ctx,
    store: &mut dyn KvWrite,
    gas: &mut dyn GasMeter,
    events: &mut Vec<Event>,
    msg: &AnyMsg,
) -> wasm::Result<()> {
    let gov = module_address("gov");
    if msg.type_url.starts_with(WASM_PREFIX) {
        let mut branch = Overlay::new(&*store);
        let state = &mut State {
            store: &mut branch,
            gas,
            events,
        };
        host.run_message_as(ctx, state, &gov, msg)?;
        apply(branch.into_batch(), store)?;
        return Ok(());
    }
    let result =
        run_module(host, ctx, store, gas, &gov, msg).map_err(|error| {
            // Go has a handler for every message that a proposal can hold, so
            // failing the proposal would be a different result.
            if error.to_string() == unknown_message(msg).to_string() {
                return wasm::Error::Store(format!("proposal: {error}"));
            }
            error
        })?;
    events.extend(result.events);
    Ok(())
}

/// Joins the chunks in which the contract stores a proposal's messages. As in
/// Go, only the chunks cost gas, not the search for the contract.
pub(crate) fn proposal_messages(
    store: &mut dyn KvWrite,
    gas: &mut dyn GasMeter,
    id: u64,
) -> wasm::Result<Vec<AnyMsg>> {
    let contract = store.get(&keys::x_contract(GOV))?.unwrap_or_default();
    let store = GasKv::new(store, gas);
    let prefix = [
        &keys::contract_store(&contract)[..],
        b"\0\x08messages\0\x08",
        &id.to_be_bytes(),
    ]
    .concat();
    let mut bytes = vec![];
    for index in 0u32.. {
        let key = [&prefix[..], &index.to_be_bytes()].concat();
        match store.get(&key)? {
            Some(chunk) => bytes.extend(chunk),
            None => break,
        }
    }
    // The contract stores `repeated Any messages = 1`, a prefix of this type.
    let stored = MsgSubmitProposal::decode(&bytes[..])
        .map_err(|e| wasm::Error::undefined(e.to_string()))?;
    let any = |msg: prost_types::Any| AnyMsg {
        type_url: msg.type_url,
        value: msg.value,
    };
    Ok(stored.messages.into_iter().map(any).collect())
}

#[cfg(test)]
mod tests {
    use nibiru_node_fees::TxGas;
    use nibiru_node_types::MemStore;

    use super::*;

    #[test]
    fn a_proposal_is_due_when_its_time_is_over() {
        let due = |key: &[u8], now| {
            let mut state = MemStore::default();
            let key = [&keys::contract_store(&[1; 32]), key].concat();
            state.set(&key, b"{}").unwrap();
            proposal_due(&state, &[1; 32], now).unwrap()
        };
        assert!(due(b"closing", 0));
        assert!(!due(b"params", i64::MAX));
        for name in ["inactive_queue", "active_queue"] {
            let length = [0, name.len() as u8];
            let (time, id) = (100u64.to_be_bytes(), 7u64.to_be_bytes());
            let key = [&length, name.as_bytes(), &[0, 8], &time, &id].concat();
            assert!(!due(&key, 99));
            assert!(due(&key, 100) && due(&key, 101));
        }
    }

    #[test]
    fn a_proposal_is_joined_from_its_chunks() {
        let mut state = MemStore::default();
        let contract = [1; 32];
        state.set(&keys::x_contract(GOV), &contract).unwrap();
        let msg = |n: u8| prost_types::Any {
            type_url: format!("/test.Msg{n}"),
            value: vec![n; 50],
        };
        let stored = MsgSubmitProposal {
            messages: vec![msg(1), msg(2)],
            ..Default::default()
        };
        for (index, chunk) in stored.encode_to_vec().chunks(30).enumerate() {
            let key = [
                &keys::contract_store(&contract)[..],
                b"\0\x08messages\0\x08\0\0\0\0\0\0\0\x07",
                &(index as u32).to_be_bytes(),
            ]
            .concat();
            state.set(&key, chunk).unwrap();
        }
        let gas = &mut TxGas::unbounded(u64::MAX);
        let messages = proposal_messages(&mut state, gas, 7).unwrap();
        assert_eq!(messages.len(), 2);
        assert_eq!(messages[1].type_url, "/test.Msg2");
        assert_eq!(messages[1].value, [2; 50]);
        assert!(proposal_messages(&mut state, gas, 8).unwrap().is_empty());
    }
}
