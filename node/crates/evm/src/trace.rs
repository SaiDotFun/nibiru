//! `debug_traceTransaction` for one message: geth's struct logger and its
//! `callTracer`, as `TraceEthTxMsg` in `evm/evmstate/grpc_query.go` runs them.
//! The JSON has Go's fields in Go's order.

use crate::exec::{transact_with, BlockConfig, Message, MessageError};
use crate::failure::name;
use crate::hook::{Enter, Exit, Hook};
use crate::journal::Sdb;
use crate::step_cost::Prices;
use crate::text;
use nibiru_node_types::{KvRead, Result};
use revm::bytecode::opcode as op;
use revm::handler::EthFrame;
use revm::interpreter::interpreter_types::{Jumps, ReturnData, RuntimeFlag};
use revm::interpreter::InstructionResult;
use revm::primitives::{hex, Address, B256, U256};
use serde::Serialize;
use std::collections::{BTreeMap, HashMap};
use std::time::Instant;

/// What to record.
#[derive(Clone, Debug)]
pub enum Trace {
    /// `callTracer`, which is also Go's choice for a missing or unknown name.
    /// The Go node's request has no field for its option `withLog`.
    Calls { only_top_call: bool },
    /// The struct logger, named "struct".
    Steps(StepOptions),
}

/// The fields of Go's `TraceConfig` that the struct logger reads.
#[derive(Clone, Debug, Default)]
pub struct StepOptions {
    pub enable_memory: bool,
    pub enable_return_data: bool,
    pub disable_stack: bool,
    pub disable_storage: bool,
    /// The most steps to record; 0 means all.
    pub limit: i32,
}

#[derive(Debug, thiserror::Error)]
pub enum TraceError {
    /// Includes the deadline.
    #[error(transparent)]
    Message(#[from] MessageError),
    /// geth's `callTracer` cannot show a transaction that calls a precompile
    /// which calls a contract.
    #[error("incorrect number of top-level calls {0}")]
    TopLevelCalls(usize),
}

/// Runs a message as [`crate::transact`] does, drops its writes, and returns
/// the trace as JSON.
///
/// The JSON nests as deep as the calls did, up to 1,025 levels, which is more
/// than `serde_json` parses by default.
pub fn trace(
    state: &dyn KvRead,
    block: &BlockConfig<'_>,
    msg: &Message,
    last_error: &mut Option<String>,
    what: &Trace,
    deadline: Option<Instant>,
) -> std::result::Result<String, TraceError> {
    match what {
        Trace::Calls { only_top_call } => {
            let mut t = CallTracer {
                only_top_call: *only_top_call,
                gas_limit: 0,
                stack: vec![],
                destroys: None,
                prices: Prices::new(),
            };
            transact_with(
                state,
                block,
                msg,
                last_error,
                Some(&mut t),
                deadline,
            )?;
            t.finish()
        }
        Trace::Steps(options) => {
            let mut t = StepTracer::new(options.clone());
            transact_with(
                state,
                block,
                msg,
                last_error,
                Some(&mut t),
                deadline,
            )?;
            Ok(t.finish())
        }
    }
}

fn json(value: &impl Serialize) -> String {
    serde_json::to_string(value).expect("plain fields always encode")
}

/// Go writes one U+FFFD into JSON for each byte that is not UTF-8.
fn go_text(bytes: &[u8]) -> String {
    let mut out = String::new();
    for chunk in bytes.utf8_chunks() {
        out.push_str(chunk.valid());
        out.extend(chunk.invalid().iter().map(|_| '\u{fffd}'));
    }
    out
}

#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
struct Call {
    from: String,
    gas: String,
    gas_used: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    to: Option<String>,
    input: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    output: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    error: Option<String>,
    #[serde(skip_serializing_if = "String::is_empty")]
    revert_reason: String,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    calls: Vec<Call>,
    #[serde(skip_serializing_if = "Option::is_none")]
    value: Option<String>,
    #[serde(rename = "type")]
    kind: String,
}

impl Call {
    fn finish(&mut self, exit: &Exit<'_>) {
        let output =
            (!exit.output.is_empty()).then(|| hex::encode_prefixed(exit.output));
        let Some(error) = exit.error else {
            self.output = output;
            return;
        };
        self.error = Some(go_text(&text::to_bytes(error)));
        if self.kind.starts_with("CREATE") {
            self.to = None;
        }
        if exit.reverted {
            self.output = output;
            self.revert_reason = revert_reason(exit.output);
        }
    }
}

/// geth's `callTracer`, with its handling of calls from precompiles: such a
/// call has the depth of the precompile's own call.
struct CallTracer {
    only_top_call: bool,
    gas_limit: u64,
    stack: Vec<Call>,
    /// The contract, target and balance of a SELFDESTRUCT about to run.
    destroys: Option<(Address, Address, U256)>,
    prices: Prices,
}

impl CallTracer {
    fn finish(self) -> std::result::Result<String, TraceError> {
        match self.stack.as_slice() {
            [call] => Ok(json(call)),
            calls => Err(TraceError::TopLevelCalls(calls.len())),
        }
    }
}

impl Hook for CallTracer {
    fn tx_start(&mut self, gas_limit: u64) {
        self.gas_limit = gas_limit;
    }

    fn tx_end(&mut self, gas_used: Option<u64>) {
        if let (Some(first), Some(gas_used)) = (self.stack.first_mut(), gas_used)
        {
            first.gas_used = format!("{gas_used:#x}");
        }
    }

    fn enter(&mut self, e: Enter<'_>) {
        if self.only_top_call && e.depth > 0 {
            return;
        }
        let gas = if e.depth == 0 { self.gas_limit } else { e.gas };
        self.stack.push(Call {
            from: hex::encode_prefixed(e.from),
            gas: format!("{gas:#x}"),
            gas_used: "0x0".into(),
            to: Some(hex::encode_prefixed(e.to)),
            input: hex::encode_prefixed(e.input),
            output: None,
            error: None,
            revert_reason: String::new(),
            calls: vec![],
            value: e.value.map(|v| format!("{v:#x}")),
            kind: name(e.kind).into(),
        });
    }

    fn exit(&mut self, e: Exit<'_>) {
        if e.depth == 0 {
            if let [call] = self.stack.as_mut_slice() {
                call.finish(&e);
            }
            return;
        }
        if self.only_top_call || self.stack.len() <= 1 {
            return;
        }
        if let Some(mut call) = self.stack.pop() {
            call.gas_used = format!("{:#x}", e.gas_used);
            call.finish(&e);
            if let Some(parent) = self.stack.last_mut() {
                parent.calls.push(call);
            }
        }
    }

    fn before(
        &mut self,
        frame: &EthFrame,
        sdb: &mut Sdb<'_>,
        _: u64,
    ) -> Result<Option<String>> {
        let i = &frame.interpreter;
        self.destroys = None;
        if i.bytecode.opcode() == op::SELFDESTRUCT {
            if let Some(to) = i.stack.data().last() {
                let this = i.input.target_address;
                let to = Address::from_word((*to).into());
                self.destroys = Some((this, to, sdb.balance(this)?));
            }
        }
        // geth refuses a write only after it has charged the gas for it.
        if i.runtime_flag.is_static() {
            return Ok(self.prices.of(frame, sdb)?.failure);
        }
        Ok(None)
    }

    fn after(
        &mut self,
        frame: &EthFrame,
        _: &mut Sdb<'_>,
        result: std::result::Result<(), InstructionResult>,
    ) -> Result<()> {
        if let (Err(InstructionResult::SelfDestruct), Some((from, to, value))) =
            (result, self.destroys.take())
        {
            let depth = frame.depth + 1;
            self.enter(Enter {
                depth,
                kind: op::SELFDESTRUCT,
                from,
                to,
                input: &[],
                gas: 0,
                value: Some(value),
            });
            self.exit(Exit {
                depth,
                output: &[],
                gas_used: 0,
                error: None,
                reverted: false,
            });
        }
        Ok(())
    }
}

/// `abi.UnpackRevert`: the text of `Error(string)` or `Panic(uint256)`, or
/// nothing.
fn revert_reason(output: &[u8]) -> String {
    let Some((selector, data)) = output.split_first_chunk::<4>() else {
        return String::new();
    };
    match selector {
        [0x08, 0xc3, 0x79, 0xa0] => abi_string(data).map(go_text),
        [0x4e, 0x48, 0x7b, 0x71] => {
            data.get(..32).map(U256::from_be_slice).map(panic_reason)
        }
        _ => None,
    }
    .unwrap_or_default()
}

fn abi_string(data: &[u8]) -> Option<&[u8]> {
    let size_at = |at: usize| {
        let word = data.get(at..at.checked_add(32)?)?;
        usize::try_from(U256::from_be_slice(word)).ok()
    };
    let start = size_at(0)?.checked_add(32)?;
    let len = size_at(start - 32)?;
    data.get(start..start.checked_add(len)?)
}

fn panic_reason(code: U256) -> String {
    match u64::try_from(code) {
        Ok(0x00) => "generic panic",
        Ok(0x01) => "assert(false)",
        Ok(0x11) => "arithmetic underflow or overflow",
        Ok(0x12) => "division or modulo by zero",
        Ok(0x21) => "enum overflow",
        Ok(0x22) => "invalid encoded storage byte array accessed",
        Ok(0x31) => "out-of-bounds array access; popping on an empty array",
        Ok(0x32) => "out-of-bounds access of an array or bytesN",
        Ok(0x41) => "out of memory",
        Ok(0x51) => "uninitialized function",
        _ => return format!("unknown panic code: {code:#x}"),
    }
    .into()
}

#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
struct StepLog {
    pc: usize,
    op: String,
    gas: u64,
    gas_cost: u64,
    depth: usize,
    #[serde(skip_serializing_if = "Option::is_none")]
    error: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    stack: Option<Vec<String>>,
    #[serde(skip_serializing_if = "Option::is_none")]
    return_data: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    memory: Option<Vec<String>>,
    #[serde(skip_serializing_if = "Option::is_none")]
    storage: Option<BTreeMap<String, String>>,
    #[serde(skip_serializing_if = "is_zero")]
    refund: u64,
}

fn is_zero(n: &u64) -> bool {
    *n == 0
}

struct StepTracer {
    options: StepOptions,
    prices: Prices,
    /// The slots each contract has touched so far. As in geth, a revert does
    /// not remove them.
    storage: HashMap<Address, BTreeMap<String, String>>,
    count: i64,
    /// Encoded at once, which takes less memory than keeping the steps.
    logs: String,
    gas_used: u64,
    failed: bool,
    output: String,
}

impl StepTracer {
    fn new(options: StepOptions) -> Self {
        Self {
            options,
            prices: Prices::new(),
            storage: HashMap::new(),
            count: 0,
            logs: String::new(),
            gas_used: 0,
            failed: false,
            output: String::new(),
        }
    }

    fn finish(self) -> String {
        format!(
            r#"{{"gas":{},"failed":{},"returnValue":"{}","structLogs":[{}]}}"#,
            self.gas_used, self.failed, self.output, self.logs
        )
    }

    fn storage(
        &mut self,
        frame: &EthFrame,
        sdb: &Sdb<'_>,
    ) -> Result<Option<BTreeMap<String, String>>> {
        let i = &frame.interpreter;
        let this = i.input.target_address;
        let (slot, value) =
            match (i.bytecode.opcode(), i.stack.data().as_slice()) {
                (op::SLOAD, [.., slot]) => (*slot, sdb.slot(this, *slot)?.1),
                (op::SSTORE, [.., value, slot]) => (*slot, *value),
                _ => return Ok(None),
            };
        let word = |n: U256| hex::encode(B256::from(n));
        let touched = self.storage.entry(this).or_default();
        touched.insert(word(slot), word(value));
        Ok(Some(touched.clone()))
    }
}

impl Hook for StepTracer {
    fn tx_end(&mut self, gas_used: Option<u64>) {
        self.gas_used = gas_used.unwrap_or(self.gas_used);
    }

    fn exit(&mut self, e: Exit<'_>) {
        if e.depth == 0 {
            self.failed = e.error.is_some();
            // geth means to show the output of a REVERT, but does not.
            self.output = if self.failed {
                String::new()
            } else {
                hex::encode(e.output)
            };
        }
    }

    fn before(
        &mut self,
        frame: &EthFrame,
        sdb: &mut Sdb<'_>,
        refunds: u64,
    ) -> Result<Option<String>> {
        let i = &frame.interpreter;
        // geth does not run a creation without code at all.
        if i.bytecode.original_byte_slice().is_empty() {
            return Ok(None);
        }
        let price = self.prices.of(frame, sdb)?;
        let limit = i64::from(self.options.limit);
        if limit != 0 && limit <= self.count {
            return Ok(price.failure);
        }
        let storage = if self.options.disable_storage {
            None
        } else {
            self.storage(frame, sdb)?
        };
        let returned = i.return_data.buffer();
        let log = StepLog {
            pc: i.bytecode.pc(),
            op: name(i.bytecode.opcode()).into(),
            gas: i.gas.remaining(),
            gas_cost: price.cost,
            depth: frame.depth + 1,
            error: price.failure.clone(),
            stack: (!self.options.disable_stack).then(|| {
                i.stack.data().iter().map(|v| format!("{v:#x}")).collect()
            }),
            return_data: (self.options.enable_return_data
                && !returned.is_empty())
            .then(|| hex::encode_prefixed(returned)),
            memory: self.options.enable_memory.then(|| {
                let memory = i.memory.context_memory();
                memory.chunks_exact(32).map(hex::encode).collect()
            }),
            storage,
            refund: refunds.saturating_add_signed(price.refund),
        };
        if self.count > 0 {
            self.logs.push(',');
        }
        self.logs.push_str(&json(&log));
        self.count += 1;
        Ok(price.failure)
    }
}
