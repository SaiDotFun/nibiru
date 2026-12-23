//! Epochs and the mint contract that they drive. Go logs a failure of these
//! contracts and continues with the block.

use std::time::{Duration, UNIX_EPOCH};

use nibiru_node_fees::{
    check_recipient, module_address, parse_bech32_address, Accounts, Bank, Coin,
    GasKv, NativeBank, DENOM_UNIBI, FEE_COLLECTOR, U256,
};
use nibiru_node_types::{BlockCtx, Event, GasMeter, KvRead, KvWrite};
use nibiru_node_wasm_host::{
    self as wasm, encode_address, keys, sdk, Ctx, WasmHost,
};
use nibiru_std::proto::nibiru::sudo::Sudoers;
use prost::Message;
use serde::Deserialize;
use serde_json::{json, value::RawValue, Value};

use crate::modules::{coins_json, sudo_key, Modules};
use crate::steps::{distribution_events, sudo, Block};
use crate::{Error, Result};

pub(crate) const MINT: &str = "x/mint";
pub(crate) const EPOCHS: &str = "x/epochs";
/// Go gives each of these calls its own meter with this limit.
const CALL_GAS: u64 = 3_000_000;
const HARVEST_INTERVAL: u64 = 3_600;
const DAY: &str = "day";

/// The text of a failure that Go logs before it goes on with the block. A
/// fault of this node is returned as an error instead, because the other nodes
/// did not have it.
pub(crate) fn tolerate(error: wasm::Error) -> Result<String> {
    // shortcut: the Wasm host reports a missing or damaged code file like a
    // failure of the contract, so this compares texts. Use an error kind once
    // the host has one.
    const VM: &str = "Error calling the VM: ";
    const OF_THE_CONTRACT: [&str; 3] =
        ["Aborted: ", "Error executing Wasm: ", "Ran out of gas"];
    let text = error.to_string();
    let is_fault = match &error {
        wasm::Error::Store(_) | wasm::Error::Panic(_) => true,
        wasm::Error::OutOfGas => false,
        wasm::Error::Abci { .. } => {
            text.contains("Caught panic")
                || text.split(VM).skip(1).any(|cause| {
                    !OF_THE_CONTRACT.iter().any(|own| cause.starts_with(own))
                })
        }
    };
    if is_fault {
        return Err(Error::Node(text));
    }
    Ok(text)
}

/// Starts the epochs that are due. Each one that ends runs the mint callback
/// between its end event and the start event of the next.
pub(crate) fn begin_epochs(
    modules: &Modules,
    state: &mut dyn KvWrite,
    block: &Block,
    contract: &[u8],
) -> Result<Vec<Event>> {
    #[derive(Deserialize)]
    struct Transitions {
        transitions: Vec<Transition>,
    }
    #[derive(Deserialize)]
    struct Transition {
        identifier: String,
        ended_epoch: Option<String>,
        started_epoch: String,
    }
    // Without a valid deadline the contract is due, and writes a new one.
    let deadline = state.get(&record_key(contract, b"next_due_v1"))?;
    let deadline = deadline.and_then(|b| <[u8; 8]>::try_from(b).ok());
    if deadline.map(i64::from_be_bytes) > Some(block.ctx.time_unix_nanos) {
        return Ok(vec![]);
    }
    let gas = &mut nibiru_node_fees::TxGas::finite(CALL_GAS);
    let msg = json!({ "begin_block": {} });
    let data = match sudo(&modules.wasm, state, block.ctx, contract, gas, &msg) {
        Ok((data, _)) => data.unwrap_or_default(),
        Err(error) => {
            eprintln!("epochs begin block failed: {}", tolerate(error)?);
            return Ok(vec![]);
        }
    };
    let answer: Transitions = match serde_json::from_slice(&data) {
        Ok(answer) => answer,
        Err(error) => {
            eprintln!("epochs begin block: unreadable answer: {error}");
            return Ok(vec![]);
        }
    };
    let mut events = vec![];
    for t in answer.transitions {
        if let Some(ended) = t.ended_epoch {
            events.push(event(
                "nibiru.epochs.v1.EventEpochEnd",
                &[("epoch_number", format!("\"{ended}\""))],
            ));
            if t.identifier == DAY {
                let msg = json!({ "after_epoch_end": {
                    "epoch_identifier": DAY, "epoch_number": ended,
                } });
                events.extend(call_mint(modules, state, block.ctx, &msg)?);
            }
        }
        let time = json_time(block.ctx.time_unix_nanos)?;
        events.push(event(
            "nibiru.epochs.v1.EventEpochStart",
            &[
                ("epoch_number", format!("\"{}\"", t.started_epoch)),
                ("epoch_start_time", format!("\"{time}\"")),
            ],
        ));
    }
    Ok(events)
}

/// Pays part of the running day's inflation at regular heights.
pub(crate) fn begin_mint(
    modules: &Modules,
    state: &mut dyn KvWrite,
    block: &Block,
    _: &[u8],
) -> Result<Vec<Event>> {
    if block.ctx.height % HARVEST_INTERVAL != 0 {
        return Ok(vec![]);
    }
    let Some(epochs) = state.get(&keys::x_contract(EPOCHS))? else {
        return Ok(vec![]);
    };
    let day = state.get(&record_key(&epochs, b"\0\x06epochsday"))?;
    match harvest_message(day.as_deref(), block.ctx.time_unix_nanos)? {
        Some(msg) => call_mint(modules, state, block.ctx, &msg),
        None => Ok(vec![]),
    }
}

/// `None` unless the day has started and is not over.
fn harvest_message(day: Option<&[u8]>, now: i64) -> Result<Option<Value>> {
    #[derive(Deserialize)]
    struct Epoch {
        duration_ns: String,
        current_epoch: String,
        current_epoch_start_time_ns: String,
        epoch_counting_started: bool,
    }
    let Some(day) = day else {
        eprintln!("mint harvest: no day epoch");
        return Ok(None);
    };
    let corrupt = |e: &dyn std::fmt::Display| {
        Error::Node(format!("corrupt day epoch: {e}"))
    };
    let day: Epoch = serde_json::from_slice(day).map_err(|e| corrupt(&e))?;
    let number = |text: &str| text.parse::<i128>().map_err(|e| corrupt(&e));
    let duration = number(&day.duration_ns)?;
    let elapsed = i128::from(now) - number(&day.current_epoch_start_time_ns)?;
    if !day.epoch_counting_started || elapsed <= 0 || elapsed >= duration {
        return Ok(None);
    }
    Ok(Some(json!({ "harvest": {
        "epoch_number": day.current_epoch,
        "elapsed_nanos": elapsed.to_string(),
        "duration_nanos": duration.to_string(),
    } })))
}

/// Runs a callback of the mint contract. Its writes and events count only if
/// all of it succeeds.
fn call_mint(
    modules: &Modules,
    state: &mut dyn KvWrite,
    ctx: &BlockCtx,
    msg: &Value,
) -> Result<Vec<Event>> {
    if state.get(&keys::x_contract(MINT))?.is_none() {
        return Ok(vec![]);
    }
    let (_, result) = modules.wasm.execute_callback(
        &Ctx::new(ctx),
        state,
        MINT,
        &module_address("x-mint-adapter"),
        msg.to_string().as_bytes(),
        CALL_GAS,
    );
    result.or_else(|error| {
        eprintln!("mint callback failed: {}", tolerate(error)?);
        Ok(vec![])
    })
}

/// What the mint contract may ask of the node. The node fixes the accounts and
/// the denom.
#[derive(Deserialize)]
#[serde(rename_all = "snake_case")]
enum MintMessage {
    MintModule {
        amount: String,
    },
    FundStaking {
        amount: String,
    },
    FundCommunity {
        amount: String,
    },
    FundReserve {
        amount: String,
    },
    InflationEvent {
        epoch_number: String,
        provision: String,
        amount: String,
        staking_rewards: String,
        community_pool: String,
        strategic_reserve: String,
    },
}

pub(crate) fn apply_mint_message(
    host: &WasmHost,
    ctx: &BlockCtx,
    store: &mut dyn KvWrite,
    gas: &mut dyn GasMeter,
    events: &mut Vec<Event>,
    msg: &RawValue,
) -> wasm::Result<()> {
    let msg: MintMessage = serde_json::from_str(msg.get())
        .map_err(|e| sdk::INVALID_REQUEST.wrap(format!("mint message: {e}")))?;
    let mint = module_account(store, "inflation")?;
    let bank = &mut GasKv::new(&mut *store, &mut *gas);
    match msg {
        MintMessage::MintModule { amount } => {
            events.extend(NativeBank.mint(bank, &mint, &unibi(&amount)?)?);
        }
        MintMessage::FundStaking { amount } => {
            let to = module_address(FEE_COLLECTOR);
            events.extend(NativeBank.send(
                bank,
                &mint,
                &to,
                &unibi(&amount)?,
            )?);
        }
        MintMessage::FundReserve { amount } => {
            let sudoers = bank.get(&sudo_key(1))?.unwrap_or_default();
            let sudoers = Sudoers::decode(&sudoers[..]).map_err(|e| {
                wasm::Error::Store(format!("corrupt sudoers: {e}"))
            })?;
            let root = parse_bech32_address(&sudoers.root)?;
            check_recipient(&root, &sudoers.root)?;
            events.extend(NativeBank.send(
                bank,
                &mint,
                &root,
                &unibi(&amount)?,
            )?);
        }
        MintMessage::FundCommunity { amount } => {
            let coins = unibi(&amount)?;
            let to = module_address("distribution");
            events.extend(NativeBank.send(bank, &mint, &to, &coins)?);
            let contract = store.get(&keys::x_contract("x/distribution"))?;
            match contract {
                Some(contract) => {
                    let msg = json!({ "community_pool_funded": {
                        "amount": coins_json(&coins),
                    } });
                    let (_, own) = sudo(host, store, ctx, &contract, gas, &msg)?;
                    events.extend(distribution_events(own));
                }
                None if coins.is_empty() => {}
                // Go records the coins in its own module, which this node does
                // not have.
                None => {
                    return Err(wasm::Error::Store(
                        "mint pays the community pool, and no contract is registered for x/distribution".into(),
                    ))
                }
            }
        }
        MintMessage::InflationEvent {
            epoch_number,
            provision,
            amount,
            staking_rewards,
            community_pool,
            strategic_reserve,
        } => {
            let parts = [&staking_rewards, &community_pool, &strategic_reserve];
            for part in parts {
                unibi(part)?;
            }
            if !provision.contains(|c: char| ('1'..='9').contains(&c))
                || provision.starts_with('-')
            {
                return Err(sdk::INVALID_REQUEST.wrap("invalid provision"));
            }
            let coin = |amount: &str| {
                format!(r#"{{"denom":"{DENOM_UNIBI}","amount":"{amount}"}}"#)
            };
            if !unibi(&amount)?.is_empty() {
                events.push(event(
                    "nibiru.inflation.v1.EventInflationDistribution",
                    &[
                        ("community_pool", coin(&community_pool)),
                        ("staking_rewards", coin(&staking_rewards)),
                        ("strategic_reserve", coin(&strategic_reserve)),
                    ],
                ));
            }
            events.push(event(
                "inflation",
                &[
                    ("epoch_number", epoch_number),
                    ("epoch_provisions", provision),
                    ("amount", amount),
                ],
            ));
        }
    }
    Ok(())
}

/// The address of a module account that must exist. Go would create it with
/// its permissions, and a transfer here would create an ordinary one.
pub(crate) fn module_account(
    store: &dyn KvRead,
    name: &str,
) -> wasm::Result<[u8; 20]> {
    let address = module_address(name);
    if !Accounts::has(store, &address)? {
        let text = encode_address(&address);
        return Err(wasm::Error::Store(format!(
            "no module account {name} ({text})"
        )));
    }
    Ok(address)
}

/// A coin list never holds a zero, as in Go.
fn unibi(amount: &str) -> wasm::Result<Vec<Coin>> {
    let amount: U256 = amount
        .parse()
        .map_err(|_| sdk::INVALID_REQUEST.wrap("invalid unibi amount"))?;
    if amount.is_zero() {
        return Ok(vec![]);
    }
    Ok(vec![Coin::new(DENOM_UNIBI, amount)])
}

fn record_key(contract: &[u8], key: &[u8]) -> Vec<u8> {
    [&keys::contract_store(contract), key].concat()
}

fn event(kind: &str, attributes: &[(&str, String)]) -> Event {
    let attributes = attributes.iter();
    Event {
        kind: kind.into(),
        attributes: attributes
            .map(|(key, value)| (key.to_string(), value.clone()))
            .collect(),
    }
}

/// A time in protobuf JSON, which has 0, 3, 6 or 9 decimals.
fn json_time(unix_nanos: i64) -> Result<String> {
    let nanos = u64::try_from(unix_nanos)
        .map_err(|_| Error::Node(format!("block time {unix_nanos}")))?;
    let time = UNIX_EPOCH + Duration::from_nanos(nanos);
    let text = humantime::format_rfc3339_nanos(time).to_string();
    let mut text = text.trim_end_matches('Z');
    for zeros in ["000", "000", ".000"] {
        text = text.strip_suffix(zeros).unwrap_or(text);
    }
    Ok(format!("{text}Z"))
}

#[cfg(test)]
#[path = "mint_test.rs"]
mod tests;
