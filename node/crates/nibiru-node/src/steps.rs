//! What a block does before and after its transactions, in the order of the Go
//! node (`orderedModuleNames` in `app/app_config.go`). Modules that are gone
//! when this node takes over have no step.

use std::collections::BTreeSet;
use std::sync::Mutex;

use base64::{engine::general_purpose::STANDARD, Engine};
use bech32::{Bech32, Hrp};
use nibiru_bft_proto::types::{BlockIdFlag, EvidenceParams, Header};
use nibiru_node_abci::abci::{
    Misbehavior, MisbehaviorType, ValidatorUpdate, VoteInfo,
};
use nibiru_node_fees::{Bank, Coin, NativeBank, TxGas, FEE_COLLECTOR};
use nibiru_node_store::{apply, store_key, Overlay};
use nibiru_node_types::{BlockCtx, Event, GasMeter, KvRead, KvWrite};
use nibiru_node_wasm_host::{
    self as wasm, encode_address, keys, Ctx, State, WasmHost,
};
use nibiru_std::proto::cosmos::upgrade::v1beta1::Plan;
use prost::Message;
use serde::{de::DeserializeOwned, Deserialize, Serialize};
use serde_json::{json, Value};

use crate::block::{consensus_params, track_header, STAKING, VALIDATORS};
use crate::consensus::refresh_consensus;
use crate::gov::{end_gov, GOV};
use crate::hooks::{begin_hooks, end_hooks};
use crate::messages::{DISTRIBUTION, SLASHING};
use crate::mint::{begin_epochs, begin_mint, module_account, EPOCHS, MINT};
use crate::modules::{all_balances, coins_json, upgrade_contract_key, Modules};
use crate::sudo::hooks_contract;
use crate::tx::go_json;
use crate::{Error, Result};

type ContractStep =
    fn(&Modules, &mut dyn KvWrite, &Block, &[u8]) -> Result<Vec<Event>>;

enum Step {
    Native(fn(&Modules, &mut dyn KvWrite, &Block) -> Result<Vec<Event>>),
    /// Belongs to the contract that is registered for this role. The function
    /// calls it, and is absent while this node cannot.
    Contract(&'static str, Option<ContractStep>),
    /// Belongs to the staking contract, which returns the validator updates.
    Staking,
    /// Belongs to the contract that x/sudo names.
    HooksContract(ContractStep),
}

const BEGIN_BLOCK: [Step; 7] = [
    Step::Native(upgrade),
    Step::Contract(DISTRIBUTION, Some(begin_distribution)),
    Step::Native(|_, state, block| {
        track_header(state, block.header)?;
        Ok(vec![])
    }),
    // Its contract also handles x/evidence.
    Step::Contract(SLASHING, Some(begin_slashing)),
    // Its transitions call the x/mint contract.
    Step::Contract(EPOCHS, Some(begin_epochs)),
    Step::Contract(MINT, Some(begin_mint)),
    Step::HooksContract(begin_hooks),
];

const END_BLOCK: [Step; 2] = [Step::Staking, Step::Contract(GOV, Some(end_gov))];

/// What follows the end of the EVM's block.
const LAST: [Step; 2] = [
    Step::HooksContract(end_hooks),
    Step::Native(refresh_consensus),
];

/// The block that the steps belong to.
pub(crate) struct Block<'a> {
    pub ctx: &'a BlockCtx,
    pub header: &'a Header,
    /// The votes of the last commit.
    pub votes: &'a [VoteInfo],
    pub misbehavior: &'a [Misbehavior],
}

/// Calls a contract as the node itself and returns its answer and events. An
/// error leaves the state as it was.
pub(crate) fn sudo(
    host: &WasmHost,
    state: &mut dyn KvWrite,
    ctx: &Ctx,
    contract: &[u8],
    gas: &mut dyn GasMeter,
    msg: &Value,
) -> wasm::Result<(Option<Vec<u8>>, Vec<Event>)> {
    sudo_text(host, state, ctx, contract, gas, &msg.to_string())
}

/// [`sudo`] with a message that must keep its text.
pub(crate) fn sudo_text(
    host: &WasmHost,
    state: &mut dyn KvWrite,
    ctx: &Ctx,
    contract: &[u8],
    gas: &mut dyn GasMeter,
    msg: &str,
) -> wasm::Result<(Option<Vec<u8>>, Vec<Event>)> {
    let mut events = vec![];
    let mut branch = Overlay::new(&*state);
    let run = &mut State {
        store: &mut branch,
        gas,
        events: &mut events,
    };
    let data = host.sudo(ctx, run, contract, msg.as_bytes())?;
    apply(branch.into_batch(), state)?;
    Ok((data, events))
}

/// Whether the contract itself returned this error. Go stops at any other
/// failure of the call.
fn is_refusal(error: &wasm::Error) -> bool {
    // shortcut: the VM's failures have the same code, so this compares their
    // texts. Use an error kind once the host has one for them.
    const HOST_FAILURES: [&str; 4] = [
        "Error calling the VM",
        "Caught panic",
        "Out of gas",
        "insufficient gas left",
    ];
    let failed = &wasm::wasm::EXECUTE_FAILED;
    matches!(error, wasm::Error::Abci { codespace, code, message, .. }
        if codespace == failed.codespace
            && *code == failed.code
            && !HOST_FAILURES.iter().any(|text| message.starts_with(text)))
}

/// The attribute that the Wasm host adds to every event of a contract.
const CONTRACT_ADDRESS: &str = "_contract_address";

/// Gas for one query to the x-upgrade contract, as in Go.
const UPGRADE_QUERY_GAS: u64 = 1_000_000;
/// Go's `SelectionGasLimit`.
const SELECTION_GAS: u64 = 1_000_000;

/// Go's `selectionFailureKey`.
pub(crate) const SELECTION_FAILURE: &[u8] = &[5];

fn upgrade_number(text: &str) -> wasm::Result<u64> {
    text.parse().map_err(|e| {
        wasm::Error::undefined(format!("x-upgrade number {text}: {e}"))
    })
}

fn ask_upgrade<T: DeserializeOwned>(
    host: &WasmHost,
    state: &dyn KvRead,
    ctx: &Ctx,
    contract: &[u8],
    query: &str,
) -> wasm::Result<Option<T>> {
    let run = &mut State {
        store: &mut Overlay::new(state),
        gas: &mut TxGas::finite(UPGRADE_QUERY_GAS),
        events: &mut vec![],
    };
    let answer = host.query_smart(ctx, run, contract, query.as_bytes())?;
    serde_json::from_slice(&answer)
        .map_err(|e| wasm::Error::undefined(format!("x-upgrade answer: {e}")))
}

pub(crate) struct UpgradePlan {
    pub name: String,
    pub height: u64,
    pub info: String,
}

/// The plan that x-upgrade holds, once it has a height.
/// The query runs on a gas meter of its own.
pub(crate) fn current_plan(
    host: &WasmHost,
    state: &dyn KvRead,
    ctx: &Ctx,
    contract: &[u8],
) -> wasm::Result<Option<UpgradePlan>> {
    #[derive(Deserialize)]
    struct ContractPlan {
        name: String,
        block_height: String,
        info: String,
    }
    let query = r#"{"current_plan":{}}"#;
    let plan: Option<ContractPlan> =
        ask_upgrade(host, state, ctx, contract, query)?;
    let Some(plan) = plan else { return Ok(None) };
    Ok(Some(UpgradePlan {
        name: plan.name,
        height: upgrade_number(&plan.block_height)?,
        info: plan.info,
    }))
}

/// Lets the x-upgrade contract choose the height of an upgrade whose time has
/// come. A refusal is recorded, and that request is not tried again.
fn select_upgrade_height(
    modules: &Modules,
    state: &mut dyn KvWrite,
    ctx: &BlockCtx,
    contract: &[u8],
) -> Result<Vec<Event>> {
    #[derive(Deserialize)]
    struct TimeTarget {
        id: String,
        name: String,
        target_time_unix_nanos: String,
    }
    /// Go's record, with its order of fields.
    #[derive(Serialize, Deserialize)]
    struct SelectionFailure {
        request_id: String,
        name: String,
        height: String,
        category: String,
    }
    let query = r#"{"time_target":{}}"#;
    let host = &modules.wasm;
    let Some(target) = ask_upgrade::<TimeTarget>(
        host,
        &*state,
        &Ctx::new(ctx),
        contract,
        query,
    )?
    else {
        return Ok(vec![]);
    };
    let failure_key = store_key("upgrade", SELECTION_FAILURE);
    if let Some(bytes) = state.get(&failure_key)? {
        let failure: SelectionFailure =
            serde_json::from_slice(&bytes).map_err(|e| {
                Error::Node(format!("corrupt upgrade selection failure: {e}"))
            })?;
        if failure.request_id == target.id {
            return Ok(vec![]);
        }
    }
    let time = upgrade_number(&target.target_time_unix_nanos)?;
    if u64::try_from(ctx.time_unix_nanos).map_or(true, |now| now < time) {
        return Ok(vec![]);
    }

    let gas = &mut TxGas::finite(SELECTION_GAS);
    let msg = json!({ "select_execution_height": {} });
    let result = sudo(&modules.wasm, state, &Ctx::new(ctx), contract, gas, &msg);
    let (category, error) = match result {
        Ok((_, events)) => return Ok(events),
        Err(e @ wasm::Error::OutOfGas) => ("out_of_gas", e),
        Err(e) if is_refusal(&e) => ("contract_error", e),
        Err(e) => return Err(e.into()),
    };
    eprintln!(
        "upgrade {:?}: selecting the height failed: {error}",
        target.name
    );
    let failure = SelectionFailure {
        request_id: target.id,
        name: target.name,
        height: ctx.height.to_string(),
        category: category.into(),
    };
    state.set(&failure_key, go_json(&failure).as_bytes())?;
    Ok(vec![Event {
        kind: "upgrade_selection_failed".into(),
        attributes: vec![
            ("request_id".into(), failure.request_id),
            ("upgrade".into(), failure.name),
            ("height".into(), failure.height),
            ("reason_code".into(), failure.category),
        ],
    }])
}

/// Fails the block when an upgrade is due. This node has no upgrade handlers,
/// so going on would skip what the other nodes do at this height.
fn upgrade(
    modules: &Modules,
    state: &mut dyn KvWrite,
    block: &Block,
) -> Result<Vec<Event>> {
    let mut events = vec![];
    // The marker that Go calls `contractAddressKey`.
    let contract = state.get(&upgrade_contract_key())?;
    let plan = if let Some(contract) = contract {
        events = select_upgrade_height(modules, state, block.ctx, &contract)?;
        let ctx = &Ctx::new(block.ctx);
        match current_plan(&modules.wasm, &*state, ctx, &contract)? {
            Some(plan) => plan,
            None => return Ok(events),
        }
    } else {
        let plan = state.get(&store_key("upgrade", &[0]))?.unwrap_or_default();
        let plan = Plan::decode(&plan[..])
            .map_err(|e| Error::Node(format!("corrupt upgrade plan: {e}")))?;
        UpgradePlan {
            name: plan.name,
            height: u64::try_from(plan.height).unwrap_or(0),
            info: plan.info,
        }
    };
    let UpgradePlan { name, height, info } = plan;
    if height > 0 && height <= block.ctx.height {
        return Err(Error::Node(format!(
            "UPGRADE \"{name}\" NEEDED at height: {height}: {info}"
        )));
    }
    Ok(events)
}

/// Shares the fees of the previous block among its voters.
fn begin_distribution(
    modules: &Modules,
    state: &mut dyn KvWrite,
    block: &Block,
    contract: &[u8],
) -> Result<Vec<Event>> {
    if block.ctx.height <= 1 {
        return Ok(vec![]);
    }
    let (fees, mut events) = move_fees(state)?;
    let msg = distribution_message(&fees, block.votes)?;
    let gas = &mut TxGas::unbounded(u64::MAX);
    let (_, own) = sudo(
        &modules.wasm,
        state,
        &Ctx::new(block.ctx),
        contract,
        gas,
        &msg,
    )?;
    events.extend(distribution_events(own));
    Ok(events)
}

/// Moves everything that the fee collector holds to the distribution account.
fn move_fees(state: &mut dyn KvWrite) -> Result<(Vec<Coin>, Vec<Event>)> {
    let from = module_account(&*state, FEE_COLLECTOR)?;
    let to = module_account(&*state, "distribution")?;
    let fees = all_balances(&*state, &from)?;
    let events = NativeBank.send(state, &from, &to, &fees)?;
    Ok((fees, events))
}

fn distribution_message(fees: &[Coin], votes: &[VoteInfo]) -> Result<Value> {
    let hrp = Hrp::parse_unchecked("nibivalcons");
    let vote = |info: &VoteInfo| {
        let validator = info.validator.clone().unwrap_or_default();
        let address = bech32::encode::<Bech32>(hrp, &validator.address)
            .map_err(|e| Error::Node(format!("validator address: {e}")))?;
        Ok(json!({ "validator": address, "power": validator.power }))
    };
    let votes = votes.iter().map(vote).collect::<Result<Vec<_>>>()?;
    Ok(json!({ "begin_block": {
        "fees": coins_json(fees),
        "votes": votes,
    } }))
}

/// The sender, if `events[i]` ends a bank send. Bank emits `transfer`, then
/// `wei_change` when unibi moves, then a `message` that names the sender. Wasm
/// drops that message from a contract's sends.
fn send_end(events: &[Event], i: usize) -> Option<String> {
    let is_wei = |event: &Event| event.kind == "wei_change";
    let transfer = if is_wei(&events[i]) {
        events.get(i.checked_sub(1)?)?
    } else if events.get(i + 1).is_some_and(is_wei) {
        return None;
    } else {
        &events[i]
    };
    let sender = transfer.attributes.iter().find(|(key, _)| key == "sender");
    let sender = sender.filter(|_| transfer.kind == "transfer")?;
    Some(sender.1.clone())
}

/// Gives the contract's events the names and attributes of the module it
/// replaces, after the bank's events. Each bank send gets back the message
/// event that Wasm drops.
pub(crate) fn distribution_events(events: Vec<Event>) -> Vec<Event> {
    let (mut other, mut own) = (vec![], vec![]);
    let senders: Vec<_> =
        (0..events.len()).map(|i| send_end(&events, i)).collect();
    for (event, sender) in events.into_iter().zip(senders) {
        let Some(name) = event.kind.strip_prefix("wasm-") else {
            let host = ["wasm", "execute", "sudo", "reply"];
            if !host.contains(&event.kind.as_str()) {
                other.push(event);
            }
            other.extend(sender.map(|sender| Event {
                kind: "message".into(),
                attributes: vec![("sender".into(), sender)],
            }));
            continue;
        };
        let mut attributes = event.attributes;
        // A contract cannot send an empty value, so it leaves out the amount
        // of an event without coins.
        if name != "set_withdraw_address"
            && !attributes.iter().any(|(key, _)| key == "amount")
        {
            attributes.insert(0, ("amount".into(), String::new()));
        }
        attributes.retain(|(key, _)| key != CONTRACT_ADDRESS);
        own.push(Event {
            kind: name.into(),
            attributes,
        });
    }
    other.extend(own);
    other
}

/// Counts the votes of the last commit and punishes misbehavior.
fn begin_slashing(
    modules: &Modules,
    state: &mut dyn KvWrite,
    block: &Block,
    contract: &[u8],
) -> Result<Vec<Event>> {
    let evidence = consensus_params(&*state)?.and_then(|p| p.evidence);
    let msg = slashing_message(block, evidence)?;
    let gas = &mut TxGas::unbounded(u64::MAX);
    let (_, events) = sudo(
        &modules.wasm,
        state,
        &Ctx::new(block.ctx),
        contract,
        gas,
        &msg,
    )?;
    Ok(slashing_events(&encode_address(contract), events))
}

fn slashing_message(
    block: &Block,
    params: Option<EvidenceParams>,
) -> Result<Value> {
    let vote = |info: &VoteInfo| {
        let validator = info.validator.clone().unwrap_or_default();
        let signed =
            [BlockIdFlag::Commit, BlockIdFlag::Nil].map(|flag| flag as i32);
        json!({
            "address": STANDARD.encode(validator.address),
            "power": validator.power.to_string(),
            "signed": signed.contains(&info.block_id_flag),
        })
    };
    let mut evidence = vec![];
    for item in block.misbehavior {
        if item.r#type == MisbehaviorType::Unknown as i32
            || MisbehaviorType::try_from(item.r#type).is_err()
        {
            eprintln!("ignored unknown evidence type {}", item.r#type);
            continue;
        }
        let validator = item.validator.clone().unwrap_or_default();
        let time = item
            .time
            .as_ref()
            .ok_or_else(|| Error::Node("evidence without a time".into()))?;
        let nanos =
            i128::from(time.seconds) * 1_000_000_000 + i128::from(time.nanos);
        evidence.push(json!({
            "consensus_address": STANDARD.encode(validator.address),
            "height": item.height.to_string(),
            "time_ns": nanos.to_string(),
            "power": validator.power.to_string(),
        }));
    }
    let max_age = params.map(|params| {
        let age = params.max_age_duration.unwrap_or_default();
        let nanos =
            i128::from(age.seconds) * 1_000_000_000 + i128::from(age.nanos);
        json!({
            "blocks": params.max_age_num_blocks.to_string(),
            "duration_ns": nanos.to_string(),
        })
    });
    Ok(json!({ "begin_block": {
        "votes": block.votes.iter().map(vote).collect::<Vec<_>>(),
        "evidence": evidence,
        "evidence_max_age": max_age,
    } }))
}

/// Gives the contract's own slash and liveness events the names and attributes
/// of the module it replaces.
pub(crate) fn slashing_events(
    contract: &str,
    mut events: Vec<Event>,
) -> Vec<Event> {
    for event in &mut events {
        let name = match event.kind.as_str() {
            "wasm-slash" => "slash",
            "wasm-liveness" => "liveness",
            _ => continue,
        };
        let emitter = event
            .attributes
            .iter()
            .find(|(key, _)| key == CONTRACT_ADDRESS);
        if emitter.is_some_and(|(_, address)| address == contract) {
            event.kind = name.into();
            event.attributes.retain(|(key, _)| key != CONTRACT_ADDRESS);
        }
    }
    events
}

#[derive(Default)]
pub(crate) struct Steps {
    /// The steps without effect that the log already names.
    reported: Mutex<BTreeSet<&'static str>>,
}

/// Closes the staking block. The block gets only the events of the contract's
/// effects.
fn end_staking(
    modules: &Modules,
    state: &mut dyn KvWrite,
    block: &Block,
    contract: &[u8],
) -> Result<(Vec<Event>, Vec<ValidatorUpdate>)> {
    /// `cosmos.staking.v1beta1.ValidatorUpdates`.
    #[derive(Clone, PartialEq, prost::Message)]
    struct ValidatorUpdates {
        #[prost(message, repeated, tag = "1")]
        updates: Vec<ValidatorUpdate>,
    }
    let mut branch = Overlay::new(&*state);
    let run = &mut State {
        store: &mut branch,
        gas: &mut TxGas::unbounded(u64::MAX),
        events: &mut vec![],
    };
    let (data, events) = modules.wasm.call_role(
        &Ctx::new(block.ctx),
        run,
        contract,
        None,
        br#"{"end_block":{}}"#,
    )?;
    apply(branch.into_batch(), state)?;
    let updates = ValidatorUpdates::decode(&data.unwrap_or_default()[..])
        .map_err(|e| Error::Node(format!("validator updates: {e}")))?;
    Ok((events, updates.updates))
}

/// Fails if a module that only a contract runs here still has the state of
/// Go's own module: its block steps would do nothing.
pub(crate) fn check_modules(state: &dyn KvRead) -> Result<()> {
    for (role, store, prefix) in [
        // A chain without the contract has parameters and headers there, and
        // its genesis file names the validators.
        (STAKING, "staking", &[VALIDATORS][..]),
        (SLASHING, "slashing", &[]),
        (DISTRIBUTION, "distribution", &[]),
        (EPOCHS, "epochs", &[]),
        (MINT, "inflation", &[]),
        (GOV, "gov", &[]),
    ] {
        if state.get(&keys::x_contract(role))?.is_some() {
            continue;
        }
        let first = store_key(store, prefix);
        let mut rows = state.range(Some(&first), None, false)?;
        if let Some(row) = rows.next() {
            if row?.0.starts_with(&first) {
                return Err(Error::Node(format!(
                    "the state has records of {store} but no {role} contract, \
                     and this node runs {role} only as a contract"
                )));
            }
        }
    }
    Ok(())
}

impl Steps {
    pub fn begin_block(
        &self,
        modules: &Modules,
        state: &mut dyn KvWrite,
        block: &Block,
    ) -> Result<Vec<Event>> {
        let (events, _) = self.run(&BEGIN_BLOCK, modules, state, block)?;
        Ok(events)
    }

    pub fn end_block(
        &self,
        modules: &Modules,
        state: &mut dyn KvWrite,
        block: &Block,
    ) -> Result<(Vec<Event>, Vec<ValidatorUpdate>)> {
        self.run(&END_BLOCK, modules, state, block)
    }

    /// Runs the steps that come after the EVM's.
    pub fn finish_block(
        &self,
        modules: &Modules,
        state: &mut dyn KvWrite,
        block: &Block,
    ) -> Result<Vec<Event>> {
        let (events, _) = self.run(&LAST, modules, state, block)?;
        Ok(events)
    }

    /// An error means that the block cannot go on, as a panic does in Go.
    fn run(
        &self,
        steps: &[Step],
        modules: &Modules,
        state: &mut dyn KvWrite,
        block: &Block,
    ) -> Result<(Vec<Event>, Vec<ValidatorUpdate>)> {
        let mut events = vec![];
        let mut updates = vec![];
        for step in steps {
            let (name, contract, run) = match step {
                Step::Native(run) => {
                    events.extend(run(modules, state, block)?);
                    continue;
                }
                Step::Contract(role, run) => {
                    (*role, state.get(&keys::x_contract(role))?, *run)
                }
                Step::Staking => {
                    (STAKING, state.get(&keys::x_contract(STAKING))?, None)
                }
                Step::HooksContract(run) => {
                    ("x/sudo hooks", hooks_contract(&*state)?, Some(*run))
                }
            };
            let Some(contract) = contract else {
                self.report(name);
                continue;
            };
            if matches!(step, Step::Staking) {
                let own;
                (own, updates) =
                    end_staking(modules, state, block, &contract)
                        .map_err(|e| e.context(format!("block step {name}")))?;
                events.extend(own);
                continue;
            }
            // Going on without the contract would give another state than the
            // other nodes have.
            let run = run.ok_or_else(|| {
                Error::Node(format!(
                    "block steps: the {name} contract is active, and this node cannot run it yet"
                ))
            })?;
            events.extend(
                run(modules, state, block, &contract)
                    .map_err(|e| e.context(format!("block step {name}")))?,
            );
        }
        Ok((events, updates))
    }

    fn report(&self, name: &'static str) {
        let mut reported =
            self.reported.lock().unwrap_or_else(|e| e.into_inner());
        if reported.insert(name) {
            eprintln!("block step {name} has no contract, so it does nothing");
        }
    }
}

#[cfg(test)]
pub(crate) mod tests {
    use nibiru_bft_proto::abci::Validator;
    use nibiru_node_fees::{module_address, Accounts, U256};
    use nibiru_node_types::{AnyMsg, MemStore};
    use nibiru_node_wasm_host::proto::MsgExecuteContract;
    use prost_types::{Duration, Timestamp};

    use super::*;
    use crate::go_block_test::{code, recorded_state};
    use crate::modules::sudo_key;

    const SECOND: i64 = 1_000_000_000;

    pub(crate) fn modules(dir: &std::path::Path) -> Modules {
        let config = wasm::Config {
            dir: dir.into(),
            memory_cache_mib: 10,
            authority: String::new(),
        };
        Modules::new(config, vec![]).unwrap()
    }

    /// Runs the steps before a block's transactions.
    pub(crate) fn begin(
        modules: &Modules,
        state: &mut MemStore,
        height: u64,
        time_unix_nanos: i64,
    ) -> Result<Vec<Event>> {
        let header = Header {
            height: height as i64,
            ..Default::default()
        };
        let ctx = BlockCtx {
            chain_id: "nibiru-test".into(),
            height,
            time_unix_nanos,
            ..Default::default()
        };
        let block = Block {
            ctx: &ctx,
            header: &header,
            votes: &[],
            misbehavior: &[],
        };
        Steps::default().begin_block(modules, state, &block)
    }

    /// Runs the steps of block 5 on a state that holds only this record.
    fn run(record: Option<(Vec<u8>, Vec<u8>)>) -> Result<Vec<Event>> {
        let dir = tempfile::tempdir().unwrap();
        let modules = modules(dir.path());
        let mut state = MemStore::default();
        if let Some((key, value)) = record {
            state.set(&key, &value).unwrap();
        }
        begin(&modules, &mut state, 5, SECOND)?;
        let (ctx, header) = (BlockCtx::default(), Header::default());
        let block = Block {
            ctx: &ctx,
            header: &header,
            votes: &[],
            misbehavior: &[],
        };
        let steps = Steps::default();
        let (mut events, updates) =
            steps.end_block(&modules, &mut state, &block)?;
        assert!(updates.is_empty());
        events.extend(steps.finish_block(&modules, &mut state, &block)?);
        Ok(events)
    }

    #[test]
    fn a_block_fails_when_a_contract_step_cannot_run() {
        assert!(run(None).unwrap().is_empty());
        for role in ["x/distribution", "x/slashing", "x/staking"] {
            let record = (keys::x_contract(role), vec![1; 32]);
            let error = run(Some(record)).unwrap_err();
            assert!(error.to_string().contains(role), "{error}");
        }
        // The registry's own failure is only an event.
        let registry = encode_address(&[1; 32]);
        let events = run(Some((sudo_key(3), registry.into()))).unwrap();
        assert_eq!(events[0].kind, "wasm_block_hook/end_block_failed");
    }

    #[test]
    fn a_block_fails_when_an_upgrade_is_due() {
        let plan = |height| {
            let plan = Plan {
                name: "v3".into(),
                height,
                ..Default::default()
            };
            Some((store_key("upgrade", &[0]), plan.encode_to_vec()))
        };
        assert!(run(plan(6)).is_ok());
        // Go also stops above the height.
        for height in [4, 5] {
            let error = run(plan(height)).unwrap_err().to_string();
            assert!(error.contains("UPGRADE \"v3\" NEEDED"), "{error}");
        }
        // The contract is there, but its code is not.
        assert!(run(Some((upgrade_contract_key(), vec![1; 32]))).is_err());
    }

    /// The x-upgrade contract as a Go node instantiated it, with an upgrade
    /// that governance scheduled for `TARGET`.
    struct Scheduled {
        _dir: tempfile::TempDir,
        modules: Modules,
        state: MemStore,
        contract: Vec<u8>,
    }

    const TARGET: i64 = 2_000_000_000 * SECOND;

    impl Scheduled {
        fn new() -> Self {
            let dir = tempfile::tempdir().unwrap();
            let modules = modules(dir.path());
            modules.wasm.restore_code(&code("upgrade")).unwrap();
            let mut state = MemStore::default();
            for (key, value) in recorded_state() {
                state.set(&key, &value).unwrap();
            }
            let contract = state.get(&upgrade_contract_key()).unwrap().unwrap();
            let mut new = Self {
                _dir: dir,
                modules,
                state,
                contract,
            };
            new.schedule("v3");
            new
        }

        fn config_key(&self) -> Vec<u8> {
            [keys::contract_store(&self.contract), b"config".to_vec()].concat()
        }

        fn schedule(&mut self, name: &str) {
            let config = self.state.get(&self.config_key()).unwrap().unwrap();
            let config: Value = serde_json::from_slice(&config).unwrap();
            let sender = config["gov_authority"].as_str().unwrap();
            let msg = json!({ "schedule": { "plan": {
                "name": name, "block_height": "0", "info": "",
                "target_time_unix_nanos": TARGET.to_string(),
            } } });
            let msg = MsgExecuteContract {
                sender: sender.into(),
                contract: encode_address(&self.contract),
                msg: msg.to_string().into_bytes(),
                funds: vec![],
            };
            let msg = AnyMsg {
                type_url: "/cosmwasm.wasm.v1.MsgExecuteContract".into(),
                value: msg.encode_to_vec(),
            };
            let ctx = BlockCtx {
                chain_id: "nibiru-test".into(),
                height: 9,
                time_unix_nanos: TARGET - 5 * SECOND,
                ..Default::default()
            };
            let mut branch = Overlay::new(&self.state);
            let run = &mut State {
                store: &mut branch,
                gas: &mut TxGas::finite(10_000_000),
                events: &mut vec![],
            };
            let signer = wasm::decode_address(sender).unwrap();
            self.modules
                .wasm
                .run_message_as(&Ctx::new(&ctx), run, &signer, &msg)
                .unwrap();
            let batch = branch.into_batch();
            apply(batch, &mut self.state).unwrap();
        }

        fn begin(&mut self, height: u64, time: i64) -> Result<Vec<Event>> {
            begin(&self.modules, &mut self.state, height, time)
        }

        fn failure(&self) -> Option<String> {
            let bytes = self.state.get(&store_key("upgrade", &[5])).unwrap();
            bytes.map(|b| String::from_utf8(b).unwrap())
        }
    }

    #[test]
    fn a_time_target_selects_a_later_height() {
        let mut chain = Scheduled::new();
        assert!(chain.begin(10, TARGET - 1).unwrap().is_empty());

        // The recorded contract waits 1000 blocks after the target time.
        let events = chain.begin(11, TARGET).unwrap();
        let kinds: Vec<_> = events.iter().map(|e| e.kind.as_str()).collect();
        assert_eq!(kinds, ["sudo", "wasm-upgrade_execution_height_selected"]);
        let height = ("height".to_string(), "1011".to_string());
        assert!(events[1].attributes.contains(&height), "{events:?}");

        assert!(chain.begin(1010, TARGET + SECOND).unwrap().is_empty());
        let error = chain.begin(1011, TARGET + SECOND).unwrap_err();
        assert!(error.to_string().contains("NEEDED at height: 1011"));
        assert_eq!(chain.failure(), None);
    }

    #[test]
    fn a_refused_time_target_is_recorded_and_not_tried_again() {
        let mut chain = Scheduled::new();
        // The contract refuses to select a height with this delay.
        let key = chain.config_key();
        let config = chain.state.get(&key).unwrap().unwrap();
        let config = String::from_utf8(config).unwrap();
        let broken = config.replace("\"1000\"", "\"1\"");
        assert_ne!(broken, config);
        chain.state.set(&key, broken.as_bytes()).unwrap();

        // The contract counts its requests from 2.
        let events = chain.begin(11, TARGET).unwrap();
        let attribute = |k: &str, v: &str| (k.to_string(), v.to_string());
        assert_eq!(
            events,
            [Event {
                kind: "upgrade_selection_failed".into(),
                attributes: vec![
                    attribute("request_id", "2"),
                    attribute("upgrade", "v3"),
                    attribute("height", "11"),
                    attribute("reason_code", "contract_error"),
                ],
            }]
        );
        let record = r#"{"request_id":"2","name":"v3","height":"11","category":"contract_error"}"#;
        assert_eq!(chain.failure().unwrap(), record);
        assert!(chain.begin(12, TARGET + SECOND).unwrap().is_empty());

        // A new request has another id, so the node tries it.
        chain.schedule("v4");
        assert_eq!(chain.begin(13, TARGET + SECOND).unwrap().len(), 1);
        assert!(chain.failure().unwrap().contains("v4"));
    }

    #[test]
    fn a_fault_of_this_node_is_not_a_refusal() {
        // The code is not on this node's disk, so the VM cannot start.
        let mut chain = Scheduled::new();
        let dir = tempfile::tempdir().unwrap();
        chain.modules = modules(dir.path());
        let gas = &mut TxGas::finite(SELECTION_GAS);
        let msg = json!({ "select_execution_height": {} });
        let ctx = BlockCtx {
            height: 11,
            time_unix_nanos: TARGET,
            ..Default::default()
        };
        let error = sudo(
            &chain.modules.wasm,
            &mut chain.state,
            &Ctx::new(&ctx),
            &chain.contract,
            gas,
            &msg,
        )
        .unwrap_err();
        assert!(!is_refusal(&error), "{error}");
        assert!(chain.begin(11, TARGET).is_err());
        assert_eq!(chain.failure(), None);
    }

    /// The message of m10's Go adapter, from its `testdata/host.json`.
    #[test]
    fn slashing_gets_the_message_of_the_go_node() {
        let validator = |byte, power| {
            Some(Validator {
                address: vec![byte; 20].into(),
                power,
            })
        };
        let vote = |byte, power, flag| VoteInfo {
            validator: validator(byte, power),
            block_id_flag: flag as i32,
        };
        let evidence = |kind| Misbehavior {
            r#type: kind,
            validator: validator(1, 10),
            height: 99,
            time: Some(Timestamp {
                seconds: 1_790_000_000,
                nanos: 5,
            }),
            total_voting_power: 60,
        };
        let block = Block {
            ctx: &BlockCtx::default(),
            header: &Header::default(),
            votes: &[
                vote(1, 10, BlockIdFlag::Commit),
                vote(2, 20, BlockIdFlag::Nil),
                vote(3, 30, BlockIdFlag::Absent),
            ],
            misbehavior: &[
                evidence(MisbehaviorType::DuplicateVote as i32),
                evidence(MisbehaviorType::Unknown as i32),
                evidence(7),
            ],
        };
        let params = EvidenceParams {
            max_age_num_blocks: 15,
            max_age_duration: Some(Duration {
                seconds: 30,
                nanos: 0,
            }),
            ..Default::default()
        };
        let want = json!({ "begin_block": {
            "votes": [
                { "address": "AQEBAQEBAQEBAQEBAQEBAQEBAQE=", "power": "10", "signed": true },
                { "address": "AgICAgICAgICAgICAgICAgICAgI=", "power": "20", "signed": true },
                { "address": "AwMDAwMDAwMDAwMDAwMDAwMDAwM=", "power": "30", "signed": false },
            ],
            "evidence": [{
                "consensus_address": "AQEBAQEBAQEBAQEBAQEBAQEBAQE=",
                "height": "99", "time_ns": "1790000000000000005", "power": "10",
            }],
            "evidence_max_age": { "blocks": "15", "duration_ns": "30000000000" },
        } });
        assert_eq!(slashing_message(&block, Some(params)).unwrap(), want);
        let without = slashing_message(&block, None).unwrap();
        assert!(without["begin_block"]["evidence_max_age"].is_null());
    }

    fn event(kind: &str, attributes: &[(&str, &str)]) -> Event {
        let text = |(k, v): &(&str, &str)| (k.to_string(), v.to_string());
        Event {
            kind: kind.into(),
            attributes: attributes.iter().map(text).collect(),
        }
    }

    #[test]
    fn the_fees_of_a_block_go_to_the_distribution_account() {
        let [from, to] = [FEE_COLLECTOR, "distribution"].map(module_address);
        let mut state = MemStore::default();
        let missing = move_fees(&mut state).unwrap_err().to_string();
        assert!(missing.contains("no module account"), "{missing}");
        for address in [from, to] {
            Accounts::create(&mut state, &address).unwrap();
        }

        // Go sends an empty list too, and its events count.
        let kinds = |events: &[Event]| {
            let kinds = events.iter().map(|e| e.kind.clone());
            kinds.collect::<Vec<_>>()
        };
        let (fees, events) = move_fees(&mut state).unwrap();
        assert!(fees.is_empty());
        assert_eq!(
            kinds(&events),
            ["coin_spent", "coin_received", "transfer", "message"]
        );
        let empty = ("amount".to_string(), String::new());
        for event in &events[..3] {
            assert!(event.attributes.contains(&empty), "{event:?}");
        }

        let coins = [
            Coin::new("abc", U256::from(7)),
            Coin::new("unibi", U256::from(12)),
        ];
        NativeBank.mint(&mut state, &from, &coins).unwrap();
        let (fees, events) = move_fees(&mut state).unwrap();
        assert_eq!(fees, coins);
        assert_eq!(kinds(&events)[3], "wei_change");
        assert_eq!(all_balances(&state, &from).unwrap(), []);
        assert_eq!(all_balances(&state, &to).unwrap(), coins);
    }

    /// The shapes of m11's Go adapter (`keeper/contract.go`).
    #[test]
    fn distribution_gets_the_message_of_the_go_node() {
        let vote = VoteInfo {
            validator: Some(Validator {
                address: (1..=20).collect::<Vec<u8>>().into(),
                power: 10,
            }),
            ..Default::default()
        };
        let fees = [Coin::new("unibi", U256::from(12))];
        let want = json!({ "begin_block": {
            "fees": [{ "denom": "unibi", "amount": "12" }],
            "votes": [{
                "validator": "nibivalcons1qypqxpq9qcrsszg2pvxq6rs0zqg3yyc5404qhn",
                "power": 10,
            }],
        } });
        assert_eq!(distribution_message(&fees, &[vote]).unwrap(), want);
    }

    #[test]
    fn distribution_events_keep_the_names_of_the_module() {
        let own = (CONTRACT_ADDRESS, "a");
        let events = vec![
            event("sudo", &[own]),
            event("wasm-commission", &[own, ("validator", "v")]),
            event("transfer", &[("amount", "1unibi")]),
            event("wasm-rewards", &[own, ("amount", "2"), ("validator", "v")]),
            event("wasm-set_withdraw_address", &[own]),
        ];
        let want = [
            event("transfer", &[("amount", "1unibi")]),
            event("commission", &[("amount", ""), ("validator", "v")]),
            event("rewards", &[("amount", "2"), ("validator", "v")]),
            event("set_withdraw_address", &[]),
        ];
        assert_eq!(distribution_events(events), want);
    }

    #[test]
    fn a_send_of_distribution_names_its_sender() {
        let transfer = |from| event("transfer", &[("sender", from)]);
        let message = |from| event("message", &[("sender", from)]);
        let wei = event("wei_change", &[]);
        let events = vec![
            transfer("a"),
            wei.clone(),
            transfer("b"),
            event("burn", &[]),
        ];
        let want = [
            transfer("a"),
            wei,
            message("a"),
            transfer("b"),
            message("b"),
            event("burn", &[]),
        ];
        assert_eq!(distribution_events(events), want);
    }

    #[test]
    fn slashing_events_keep_the_names_of_the_module() {
        let (own, other) =
            (("_contract_address", "a"), ("_contract_address", "b"));
        let events = vec![
            event("sudo", &[own]),
            event("wasm-liveness", &[own, ("height", "5")]),
            event("wasm-slash", &[other]),
        ];
        let want = [
            event("sudo", &[own]),
            event("liveness", &[("height", "5")]),
            event("wasm-slash", &[other]),
        ];
        assert_eq!(slashing_events("a", events), want);
    }
}
