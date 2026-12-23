//! Runs EVM messages: `ApplyEvmMsg` in `evm/evmstate/msg_server.go` and the
//! call rules of `core/vm/evm.go` in our geth fork.
//!
//! revm's interpreter runs the bytecode. The frame loop is ours because three
//! rules live between frames: which calls create an auth account, whose
//! account a precompile may act for (`true_caller`), and contract calls made
//! from inside a precompile, which continue the same transaction.

use crate::failure::{describe, unpaid_write, Step};
use crate::hook::{Enter, Exit, Hook};
use crate::journal::{BlockHashes, Read, Sdb, StateError, EVM_MODULE};
use crate::precompile::{self, Precompile, PrecompileCall, PrecompileOutput};
use nibiru_node_fees::{Bank, TxGas};
use nibiru_node_store::Overlay;
use nibiru_node_types::{
    Batch, BlockCtx, Error, Event, GasMeter, KvRead, Result,
};
use revm::bytecode::{opcode as op, Bytecode};
use revm::context::{BlockEnv, CfgEnv, Context, LocalContext, TxEnv};
use revm::context_interface::context::ContextError;
use revm::context_interface::{
    ContextTr, CreateScheme, JournalTr, LocalContextTr,
};
use revm::handler::instructions::EthInstructions;
use revm::handler::{
    CallFrame, CreateFrame, EthFrame, FrameData, FrameResult, ItemOrResult,
};
use revm::interpreter::interpreter::{EthInterpreter, ExtBytecode, InputsImpl};
use revm::interpreter::interpreter_action::FrameInit;
use revm::interpreter::interpreter_types::{LoopControl, RuntimeFlag};
use revm::interpreter::{
    CallInput, CallInputs, CallOutcome, CallScheme, CallValue, CreateInputs,
    CreateOutcome, FrameInput, Gas, InstructionResult, InterpreterAction,
    InterpreterResult, SharedMemory,
};
use revm::primitives::{
    constants::CALL_STACK_LIMIT, hardfork::SpecId, keccak256, Address, Bytes,
    Log, B256, KECCAK_EMPTY, U256,
};
use std::collections::HashMap;
use std::time::Instant;

pub(crate) const SPEC: SpecId = SpecId::SHANGHAI;
/// Steps between two looks at the clock, when there is a deadline.
const STEPS_PER_CHECK: u32 = 1_024;

pub(crate) type Ctx<'a> =
    Context<BlockEnv, TxEnv, CfgEnv, BlockHashes<'a>, Sdb<'a>, (), LocalContext>;

/// Go hashes the block's time and the hash of the last commit.
pub(crate) fn prevrandao(block: &BlockCtx) -> B256 {
    let time = block.time_unix_nanos.to_be_bytes();
    keccak256([&time[..], &block.last_commit_hash].concat())
}

/// Everything a block fixes for its transactions.
pub struct BlockConfig<'a> {
    pub ctx: BlockCtx,
    pub evm_chain_id: u64,
    /// Operator address of the proposer.
    pub coinbase: Address,
    pub gas_limit: u64,
    pub base_fee_wei: u64,
    pub block_hash: &'a dyn Fn(u64) -> B256,
    pub bank: &'a dyn Bank,
    /// Precompiles beyond the standard set and P-256.
    pub precompiles: &'a [&'a dyn Precompile],
    /// Whether the per-transaction log limits are active.
    pub limit_logs: bool,
    /// Whether precompiles bound the work of decoding their input.
    pub limit_abi: bool,
}

/// A message after signature, nonce, and fee checks.
#[derive(Clone, Debug, Default)]
pub struct Message {
    pub from: Address,
    /// `None` deploys `data` as init code.
    pub to: Option<Address>,
    pub nonce: u64,
    pub value: U256,
    pub gas_limit: u64,
    pub gas_price: u128,
    pub data: Bytes,
    pub access_list: Vec<(Address, Vec<U256>)>,
}

/// The result of one message. A failed one still pays for its gas.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Receipt {
    pub gas_used: u64,
    /// geth's text for the failure; empty on success.
    pub vm_error: String,
    pub output: Bytes,
}

#[derive(Debug, thiserror::Error)]
pub enum MessageError {
    #[error(
        "ApplyEvmMsg: out of gas: intrinsic gas too low: provided msg.Gas ({limit}) is less than intrinsic gas cost ({cost})"
    )]
    IntrinsicGas { limit: u64, cost: u64 },
    #[error("gas consumption failed: gasConsumed={0}, gasRemaining=0, {{CallContract}}")]
    InnerGas(u64),
    /// Only with a deadline, so never while a block runs.
    #[error("execution timeout")]
    Deadline,
    #[error(transparent)]
    Node(#[from] Error),
}

/// What a finished transaction leaves behind.
#[derive(Debug)]
pub struct TxOutcome {
    pub receipt: Receipt,
    pub logs: Vec<Log>,
    pub events: Vec<Event>,
    /// Net writes in the flat key space, for the block's branch.
    pub writes: Batch,
}

/// Runs one message on top of `state` without changing it.
///
/// `last_error` starts empty in every block. It holds the last message that a
/// precompile could not start, and later failures in the block mention it.
pub fn transact(
    state: &dyn KvRead,
    block: &BlockConfig<'_>,
    msg: &Message,
    last_error: &mut Option<String>,
) -> std::result::Result<TxOutcome, MessageError> {
    transact_with(state, block, msg, last_error, None, None)
}

/// [`transact`] for queries: gives up with [`MessageError::Deadline`] soon
/// after `deadline`. A block must not use it, as nodes would disagree.
pub fn transact_until(
    state: &dyn KvRead,
    block: &BlockConfig<'_>,
    msg: &Message,
    last_error: &mut Option<String>,
    deadline: Instant,
) -> std::result::Result<TxOutcome, MessageError> {
    transact_with(state, block, msg, last_error, None, Some(deadline))
}

pub(crate) fn transact_with<'a>(
    state: &'a dyn KvRead,
    block: &'a BlockConfig<'_>,
    msg: &Message,
    last_error: &mut Option<String>,
    hook: Option<&'a mut (dyn Hook + 'a)>,
    deadline: Option<Instant>,
) -> std::result::Result<TxOutcome, MessageError> {
    let mut evm = Evm::new(state, block, msg)?;
    evm.hook = hook;
    evm.deadline = deadline;
    evm.last_error = last_error.take();
    let result = evm.finish(msg);
    *last_error = evm.last_error.take();
    if evm.late {
        return Err(MessageError::Deadline);
    }
    let (receipt, logs, events) = result?;
    Ok(TxOutcome {
        receipt,
        logs,
        events,
        writes: evm.into_store().into_batch(),
    })
}

struct Frame {
    eth: EthFrame<EthInterpreter>,
    /// The address whose account a mutable precompile may act for.
    true_caller: Address,
}

/// What a message inherits from the frames that wait for it. For the outermost
/// message that is nothing; for a call made by a precompile it is the state of
/// the contract that called the precompile.
struct Outer {
    depth: usize,
    /// Shared with every frame, because call inputs point into it.
    memory: SharedMemory,
    is_static: bool,
    /// The transaction's refund counter so far.
    refunds: u64,
}

/// One transaction in progress. Precompiles receive it to reach state and to
/// call contracts.
pub struct Evm<'a> {
    pub(crate) ctx: Ctx<'a>,
    /// Block time and height for bank and Wasm calls.
    pub block: &'a BlockCtx,
    /// True inside calls the evm module makes. Precompiles then refuse to
    /// change state.
    pub module_is_caller: bool,
    pub(crate) limit_abi: bool,
    /// Gas of the calls precompiles make. The caller does not pay for it, but
    /// together it may not exceed the transaction's limit. A message with a
    /// meter in `Sdb` counts it there instead.
    inner_gas: TxGas,
    /// See [`transact`].
    pub(crate) last_error: Option<String>,
    instructions: EthInstructions<EthInterpreter, Ctx<'a>>,
    custom: HashMap<Address, &'a dyn Precompile>,
    outer: Outer,
    /// Why the outermost frame halted, when only the frame can tell. With a
    /// hook, also why an inner one did, until `exit` reports it.
    halt: Option<String>,
    pub(crate) hook: Option<&'a mut (dyn Hook + 'a)>,
    deadline: Option<Instant>,
    /// Whether the deadline ended the run.
    late: bool,
}

impl<'a> Evm<'a> {
    pub fn new(
        state: &'a dyn KvRead,
        block: &'a BlockConfig<'_>,
        msg: &Message,
    ) -> Result<Self> {
        let mut sdb = Sdb::open(state, block.bank, block.block_hash)?;
        sdb.limit_logs = block.limit_logs;
        let mut cfg = CfgEnv::new_with_spec(SPEC);
        cfg.chain_id = block.evm_chain_id;
        let ctx = Context {
            block: BlockEnv {
                number: U256::from(block.ctx.height),
                beneficiary: block.coinbase,
                timestamp: U256::from(
                    block.ctx.time_unix_nanos.div_euclid(1_000_000_000).max(0),
                ),
                gas_limit: block.gas_limit,
                basefee: block.base_fee_wei,
                prevrandao: Some(prevrandao(&block.ctx)),
                ..Default::default()
            },
            // The interpreter reads only the origin and gas price from here.
            tx: TxEnv {
                caller: msg.from,
                gas_price: msg.gas_price,
                ..Default::default()
            },
            cfg,
            journaled_state: sdb,
            chain: (),
            local: LocalContext::default(),
            error: Ok(()),
        };
        let memory = SharedMemory::new_with_buffer(
            ctx.local.shared_memory_buffer().clone(),
        );
        Ok(Self {
            ctx,
            block: &block.ctx,
            module_is_caller: false,
            limit_abi: block.limit_abi,
            inner_gas: TxGas::finite(msg.gas_limit),
            last_error: None,
            instructions: EthInstructions::new_mainnet_with_spec(SPEC),
            custom: block
                .precompiles
                .iter()
                .map(|p| (p.address(), *p))
                .collect(),
            outer: Outer {
                depth: 0,
                memory,
                is_static: false,
                refunds: 0,
            },
            halt: None,
            hook: None,
            deadline: None,
            late: false,
        })
    }

    /// Runs the transaction's own message, then removes destroyed accounts.
    pub(crate) fn finish(
        &mut self,
        msg: &Message,
    ) -> std::result::Result<(Receipt, Vec<Log>, Vec<Event>), MessageError> {
        let receipt = self.apply(msg)?;
        let sdb = self.state();
        sdb.remove_destroyed()?;
        sdb.take_fault()?;
        Ok((receipt, sdb.take_logs(), std::mem::take(&mut sdb.events)))
    }

    pub(crate) fn into_store(self) -> Overlay<&'a dyn KvRead> {
        self.ctx.journaled_state.store
    }

    pub fn state(&mut self) -> &mut Sdb<'a> {
        &mut self.ctx.journaled_state
    }

    /// Calls `to` from inside a precompile, with the nonce rules of a
    /// top-level message. The caller of the precompile does not pay for it.
    pub fn call(
        &mut self,
        from: Address,
        to: Address,
        data: Bytes,
        gas_limit: u64,
    ) -> std::result::Result<Receipt, MessageError> {
        self.call_contract(
            Message {
                from,
                to: Some(to),
                gas_limit,
                data,
                ..Default::default()
            },
            false,
        )
    }

    /// `CallContract`, which sets the nonce of `msg` itself.
    pub(crate) fn call_contract(
        &mut self,
        mut msg: Message,
        commit: bool,
    ) -> std::result::Result<Receipt, MessageError> {
        let was = self.module_is_caller;
        self.module_is_caller |= msg.from == EVM_MODULE;
        self.state().charge(&[Read::Nonce(msg.from)])?;
        msg.nonce = self.state().nonce(msg.from)?;
        let receipt = self.apply(&msg);
        self.module_is_caller = was;
        let mut receipt = receipt?;
        if commit {
            self.state().commit()?;
        }
        let meter: &mut dyn GasMeter = match &mut self.ctx.journaled_state.meter
        {
            Some(meter) => &mut **meter,
            None => &mut self.inner_gas,
        };
        if meter.consume(receipt.gas_used).is_err() {
            return Err(MessageError::InnerGas(meter.used()));
        }
        if let (false, Some(last)) =
            (receipt.vm_error.is_empty(), &self.last_error)
        {
            receipt.vm_error = format!("{}: {last}", receipt.vm_error);
        }
        Ok(receipt)
    }

    fn apply(
        &mut self,
        msg: &Message,
    ) -> std::result::Result<Receipt, MessageError> {
        if let Some(hook) = &mut self.hook {
            hook.tx_start(msg.gas_limit);
        }
        let receipt = self.apply_message(msg);
        if let Some(hook) = &mut self.hook {
            hook.tx_end(receipt.as_ref().ok().map(|r| r.gas_used));
        }
        receipt
    }

    /// `ApplyEvmMsg` without the commit.
    fn apply_message(
        &mut self,
        msg: &Message,
    ) -> std::result::Result<Receipt, MessageError> {
        let cost = intrinsic_gas(msg);
        let Some(gas) = msg.gas_limit.checked_sub(cost) else {
            let e = MessageError::IntrinsicGas {
                limit: msg.gas_limit,
                cost,
            };
            self.last_error = Some(e.to_string());
            return Err(e);
        };

        self.warm(msg);
        let sdb = self.state();
        sdb.set_nonce(msg.from, msg.nonce)?;
        let checkpoint = sdb.checkpoint();
        let refunds = self.outer.refunds;

        let result = self.run(msg, gas)?;
        let mut left = result.gas().remaining();
        let outcome = result.interpreter_result();
        let ok = outcome.result.is_ok();
        if outcome.result.is_halt() {
            left = 0;
        }
        let mut output = outcome.output.clone();
        let mut vm_error = if ok {
            String::new()
        } else {
            self.halt
                .take()
                .unwrap_or_else(|| describe(outcome.result).into())
        };
        if ok {
            // Refunds outlive the call: they join the transaction's counter.
            self.outer.refunds =
                refunds.saturating_add_signed(result.gas().refunded());
        }

        let limit_error = self.state().log_limit.clone();
        if let Some(e) = limit_error {
            self.state().checkpoint_revert(checkpoint);
            self.outer.refunds = refunds;
            (left, output, vm_error) = (0, Bytes::new(), e);
        } else {
            self.state().checkpoint_commit();
            let used = msg.gas_limit - left;
            // The counter covers the whole transaction, even for a call made
            // by a precompile.
            left += self.outer.refunds.min(used / 5);
        }
        let sdb = self.state();
        sdb.set_nonce(msg.from, msg.nonce + 1)?;
        sdb.take_fault()?;
        // geth returns the deployed code of a successful creation, and no
        // address.
        Ok(Receipt {
            gas_used: msg.gas_limit - left,
            vm_error,
            output,
        })
    }

    /// EIP-2929, EIP-2930 and EIP-3651.
    fn warm(&mut self, msg: &Message) {
        let coinbase = self.ctx.block.beneficiary;
        let sdb = &mut self.ctx.journaled_state;
        sdb.warm_address(msg.from);
        if let Some(to) = msg.to {
            sdb.warm_address(to);
        }
        // Fixed by `PRECOMPILE_ADDRS`, whether or not one is installed.
        for addr in precompile::ALL {
            sdb.warm_address(addr);
        }
        for (addr, slots) in &msg.access_list {
            sdb.warm_address(*addr);
            for slot in slots {
                sdb.warm_slot(*addr, *slot);
            }
        }
        sdb.warm_address(coinbase);
    }

    fn run(&mut self, msg: &Message, gas_limit: u64) -> Result<FrameResult> {
        let frame_input = match msg.to {
            Some(to) => FrameInput::Call(Box::new(CallInputs {
                input: CallInput::Bytes(msg.data.clone()),
                return_memory_offset: 0..0,
                gas_limit,
                bytecode_address: to,
                known_bytecode: self.code_at(to)?,
                target_address: to,
                caller: msg.from,
                value: CallValue::Transfer(msg.value),
                scheme: CallScheme::Call,
                is_static: self.outer.is_static,
                reservoir: 0,
                charged_new_account_state_gas: false,
            })),
            None => FrameInput::Create(Box::new(CreateInputs::new(
                msg.from,
                CreateScheme::Create,
                msg.value,
                msg.data.clone(),
                gas_limit,
                0,
            ))),
        };
        let memory = self.outer.memory.new_child_context();
        let result = self.run_frames(FrameInit {
            depth: self.outer.depth,
            memory,
            frame_input,
        });
        self.outer.memory.free_child_context();
        result
    }

    fn code_at(&mut self, addr: Address) -> Result<(B256, Bytecode)> {
        let sdb = self.state();
        let hash = match sdb.account(addr)? {
            Some(a) => crate::layout::code_hash(&a),
            None => KECCAK_EMPTY,
        };
        Ok((hash, sdb.code(hash)?))
    }

    fn run_frames(&mut self, first: FrameInit) -> Result<FrameResult> {
        self.halt = None;
        let mut step = Step::default();
        let mut stack: Vec<Frame> = match self.init_frame(first, None)? {
            ItemOrResult::Item(frame) => vec![frame],
            ItemOrResult::Result(result) => return Ok(result),
        };
        loop {
            let bottom = stack.len() == 1;
            let hooked = self.hook.is_some();
            let refunds = if hooked {
                refunds_of(&stack[..stack.len() - 1])
            } else {
                0
            };
            let top = stack
                .last_mut()
                .expect("the loop returns with the last frame");
            let (table, gas_table) = (
                self.instructions.instruction_table(),
                self.instructions.gas_table(),
            );
            let action = if hooked || self.deadline.is_some() {
                self.run_watched(&mut top.eth, bottom, refunds)?
            } else if bottom {
                // Only this frame's failure reaches the receipt.
                let (halted, failure) = loop {
                    let sdb = &self.ctx.journaled_state;
                    step.record(&top.eth, sdb);
                    let failure = unpaid_write(&top.eth, sdb)?;
                    if let Err(e) =
                        top.eth.interpreter.step(table, gas_table, &mut self.ctx)
                    {
                        break (e, failure);
                    }
                };
                if halted.is_halt() {
                    self.halt =
                        Some(failure.unwrap_or_else(|| step.explain(halted)));
                }
                if top.eth.interpreter.bytecode.action().is_none() {
                    top.eth.interpreter.halt(halted);
                }
                top.eth.interpreter.take_next_action()
            } else {
                top.eth
                    .interpreter
                    .run_plain(table, gas_table, &mut self.ctx)
            };
            self.check()?;
            let depth = top.eth.depth;
            let returned = matches!(&action, InterpreterAction::Return(r) if r.result.is_ok());
            let next =
                top.eth.process_next_action::<_, ContextError<StateError>>(
                    &mut self.ctx,
                    action,
                );
            let result = match next.map_err(node_error)? {
                ItemOrResult::Item(init) => {
                    match self.init_frame(init, Some(&stack))? {
                        ItemOrResult::Item(frame) => {
                            stack.push(frame);
                            continue;
                        }
                        ItemOrResult::Result(result) => result,
                    }
                }
                ItemOrResult::Result(result) => {
                    if (bottom || hooked)
                        && returned
                        && result.interpreter_result().result
                            == InstructionResult::OutOfGas
                    {
                        self.halt = Some(
                            "contract creation code storage out of gas".into(),
                        );
                    }
                    stack.pop();
                    self.exit(depth, &result);
                    result
                }
            };
            self.check()?;
            let Some(caller) = stack.last_mut() else {
                return Ok(result);
            };
            caller
                .eth
                .return_result::<_, ContextError<StateError>>(
                    &mut self.ctx,
                    result,
                )
                .map_err(node_error)?;
        }
    }

    /// Runs a frame step by step, for the hook and the deadline.
    fn run_watched(
        &mut self,
        frame: &mut EthFrame<EthInterpreter>,
        bottom: bool,
        refunds: i64,
    ) -> Result<InterpreterAction> {
        let mut step = Step::default();
        let mut steps = 0u32;
        let (halted, failure) = loop {
            steps = steps.wrapping_add(1);
            if steps.is_multiple_of(STEPS_PER_CHECK) {
                self.check_time()?;
            }
            let sdb = &mut self.ctx.journaled_state;
            step.record(frame, sdb);
            let mut failure = unpaid_write(frame, sdb)?;
            if let Some(hook) = &mut self.hook {
                let refunds = self.outer.refunds.saturating_add_signed(
                    refunds + frame.interpreter.gas.refunded(),
                );
                failure = hook.before(frame, sdb, refunds)?.or(failure);
            }
            let result = frame.interpreter.step(
                self.instructions.instruction_table(),
                self.instructions.gas_table(),
                &mut self.ctx,
            );
            if let Some(hook) = &mut self.hook {
                hook.after(frame, &mut self.ctx.journaled_state, result)?;
            }
            if let Err(e) = result {
                break (e, failure);
            }
        };
        if halted.is_halt() && (bottom || self.hook.is_some()) {
            self.halt = Some(failure.unwrap_or_else(|| step.explain(halted)));
        }
        if frame.interpreter.bytecode.action().is_none() {
            frame.interpreter.halt(halted);
        }
        Ok(frame.interpreter.take_next_action())
    }

    fn check_time(&mut self) -> Result<()> {
        if self.deadline.is_some_and(|d| Instant::now() >= d) {
            self.late = true;
            return Err(Error::Invalid("execution timeout".into()));
        }
        Ok(())
    }

    /// Tells the hook that a call or creation ended.
    fn exit(&mut self, depth: usize, result: &FrameResult) {
        let Some(hook) = &mut self.hook else {
            return;
        };
        let (gas, result) = (result.gas(), result.interpreter_result());
        let error = (!result.result.is_ok()).then(|| {
            self.halt
                .clone()
                .unwrap_or_else(|| describe(result.result).into())
        });
        let left = if result.result.is_ok_or_revert() {
            gas.remaining()
        } else {
            0
        };
        hook.exit(Exit {
            depth,
            output: &result.output,
            gas_used: gas.limit() - left,
            error: error.as_deref(),
            reverted: result.result == InstructionResult::Revert,
        });
        // The receipt still needs the reason of the outermost frame.
        if depth != self.outer.depth {
            self.halt = None;
        }
    }

    /// Surfaces a store failure instead of letting the transaction see it.
    fn check(&mut self) -> Result<()> {
        std::mem::replace(self.ctx.error(), Ok(())).map_err(node_error)?;
        self.state().take_fault()
    }

    fn init_frame(
        &mut self,
        init: FrameInit,
        callers: Option<&[Frame]>,
    ) -> Result<ItemOrResult<Frame, FrameResult>> {
        self.check_time()?;
        if self.hook.is_none() {
            return self.start_frame(init, callers);
        }
        let depth = init.depth;
        let created = match &init.frame_input {
            FrameInput::Call(inputs) => {
                self.enter_call(depth, inputs);
                None
            }
            FrameInput::Create(inputs) => Some(inputs.clone()),
            FrameInput::Empty => None,
        };
        let started = self.start_frame(init, callers)?;
        // Only now is the address known. A creation that failed has none.
        if let (Some(inputs), Some(hook)) = (created, &mut self.hook) {
            hook.enter(Enter {
                depth,
                kind: match inputs.scheme() {
                    CreateScheme::Create2 { .. } => op::CREATE2,
                    _ => op::CREATE,
                },
                from: inputs.caller(),
                to: match &started {
                    ItemOrResult::Item(frame) => frame.true_caller,
                    ItemOrResult::Result(_) => Address::ZERO,
                },
                input: inputs.init_code(),
                gas: inputs.gas_limit(),
                value: Some(inputs.value()),
            });
        }
        if let ItemOrResult::Result(result) = &started {
            self.exit(depth, result);
        }
        Ok(started)
    }

    fn enter_call(&mut self, depth: usize, inputs: &CallInputs) {
        let Some(hook) = &mut self.hook else {
            return;
        };
        let (kind, value) = match inputs.scheme {
            CallScheme::Call => (op::CALL, Some(inputs.value.get())),
            CallScheme::CallCode => (op::CALLCODE, Some(inputs.value.get())),
            CallScheme::DelegateCall => {
                (op::DELEGATECALL, Some(inputs.value.get()))
            }
            CallScheme::StaticCall => (op::STATICCALL, None),
        };
        hook.enter(Enter {
            depth,
            kind,
            // geth names the contract that runs the DELEGATECALL.
            from: if inputs.scheme == CallScheme::DelegateCall {
                inputs.target_address
            } else {
                inputs.caller
            },
            to: inputs.bytecode_address,
            input: &inputs.input.bytes_local(&self.ctx.local),
            gas: inputs.gas_limit,
            value,
        });
    }

    fn start_frame(
        &mut self,
        init: FrameInit,
        callers: Option<&[Frame]>,
    ) -> Result<ItemOrResult<Frame, FrameResult>> {
        let FrameInit {
            depth,
            memory,
            frame_input,
        } = init;
        match frame_input {
            FrameInput::Call(inputs) => {
                self.init_call(depth, memory, inputs, callers)
            }
            FrameInput::Create(inputs) => {
                self.init_create(depth, memory, inputs)
            }
            FrameInput::Empty => Err(Error::Invalid("empty frame input".into())),
        }
    }

    fn init_call(
        &mut self,
        depth: usize,
        memory: SharedMemory,
        inputs: Box<CallInputs>,
        callers: Option<&[Frame]>,
    ) -> Result<ItemOrResult<Frame, FrameResult>> {
        let done = |result, gas, output| {
            Ok(ItemOrResult::Result(FrameResult::Call(CallOutcome::new(
                InterpreterResult {
                    result,
                    gas,
                    output,
                },
                inputs.return_memory_offset.clone(),
            ))))
        };
        let end =
            |result| done(result, Gas::new(inputs.gas_limit), Bytes::new());

        if depth > CALL_STACK_LIMIT as usize {
            return end(InstructionResult::CallTooDeep);
        }
        let value = inputs.value.transfer().unwrap_or_default();
        let custom = self.custom.get(&inputs.bytecode_address).copied();
        let is_precompile = custom.is_some()
            || precompile::is_standard(&inputs.bytecode_address);
        let sdb = &mut self.ctx.journaled_state;
        if !value.is_zero() || inputs.scheme == CallScheme::CallCode {
            sdb.charge(&[Read::Balance(inputs.caller)])?;
        }
        if !value.is_zero() && sdb.balance(inputs.caller)? < value {
            return end(InstructionResult::OutOfFunds);
        }

        let checkpoint = sdb.checkpoint();
        if inputs.scheme == CallScheme::Call {
            let to = inputs.target_address;
            sdb.charge(&[Read::Account(to)])?;
            if !sdb.exists(to)? {
                if !is_precompile && value.is_zero() {
                    sdb.checkpoint_commit();
                    return end(InstructionResult::Stop);
                }
                sdb.create_account(to)?;
            }
            sdb.move_balance(inputs.caller, to, value)?;
        } else if inputs.scheme == CallScheme::StaticCall {
            sdb.add_balance(inputs.target_address, U256::ZERO)?;
        }

        let caller = callers.and_then(|c| c.last());
        let true_caller = match inputs.scheme {
            CallScheme::DelegateCall => {
                caller.map_or(inputs.caller, |f| f.true_caller)
            }
            CallScheme::Call if depth == 0 => inputs.caller,
            _ => inputs.target_address,
        };

        if is_precompile {
            let input = inputs.input.bytes_local(&self.ctx.local);
            let mut gas = Gas::new(inputs.gas_limit);
            let out = match custom {
                None => precompile::run_standard(
                    &inputs.bytecode_address,
                    &input,
                    inputs.gas_limit,
                )?,
                Some(p) => {
                    let delegated = inputs.scheme == CallScheme::DelegateCall;
                    let call = PrecompileCall {
                        true_caller: if delegated {
                            true_caller
                        } else {
                            inputs.caller
                        },
                        value: if delegated { U256::ZERO } else { value },
                        input,
                        gas_limit: inputs.gas_limit,
                        read_only: inputs.scheme == CallScheme::StaticCall,
                    };
                    let waiting = callers.unwrap_or_default();
                    let refunds = self
                        .outer
                        .refunds
                        .saturating_add_signed(refunds_of(waiting));
                    let inner = Outer {
                        depth,
                        memory,
                        is_static: caller.is_some_and(|f| {
                            f.eth.interpreter.runtime_flag.is_static()
                        }) || (caller.is_none()
                            && self.outer.is_static),
                        refunds,
                    };
                    let outer = std::mem::replace(&mut self.outer, inner);
                    let out = p.run(self, &call);
                    let inner = std::mem::replace(&mut self.outer, outer);
                    // A call from the precompile can also lower the counter.
                    let refunded = inner.refunds.wrapping_sub(refunds) as i64;
                    gas.record_refund(refunded);
                    out?
                }
            };
            let sdb = self.state();
            let PrecompileOutput {
                output,
                gas_used,
                error,
            } = out;
            if error.is_none() && gas.record_regular_cost(gas_used) {
                sdb.checkpoint_commit();
                return done(InstructionResult::Return, gas, output);
            }
            sdb.checkpoint_revert(checkpoint);
            if callers.is_none() || self.hook.is_some() {
                self.halt = Some(error.unwrap_or_else(|| "out of gas".into()));
            }
            // Every failure takes all the gas, yet its output stays readable
            // as return data.
            return done(
                InstructionResult::PrecompileError,
                Gas::new(inputs.gas_limit),
                output,
            );
        }

        let (hash, code) = inputs.known_bytecode.clone();
        let at = inputs.bytecode_address;
        if inputs.scheme != CallScheme::Call {
            sdb.charge(&[Read::Account(at), Read::Code(at)])?;
        } else {
            sdb.charge(&[Read::Code(at)])?;
            if !code.is_empty() {
                sdb.charge(&[Read::Account(at)])?;
            }
        }
        if code.is_empty() {
            sdb.checkpoint_commit();
            return end(InstructionResult::Stop);
        }
        let mut eth = EthFrame::invalid();
        let input = InputsImpl {
            target_address: inputs.target_address,
            caller_address: inputs.caller,
            bytecode_address: Some(inputs.bytecode_address),
            input: inputs.input.clone(),
            call_value: inputs.value.get(),
            depth,
        };
        let (is_static, gas_limit) = (inputs.is_static, inputs.gas_limit);
        eth.clear(
            FrameData::Call(CallFrame {
                return_memory_range: inputs.return_memory_offset.clone(),
            }),
            FrameInput::Call(inputs),
            depth,
            memory,
            ExtBytecode::new_with_hash(code, hash),
            input,
            is_static,
            SPEC,
            gas_limit,
            0,
            checkpoint,
        );
        Ok(ItemOrResult::Item(Frame { eth, true_caller }))
    }

    fn init_create(
        &mut self,
        depth: usize,
        memory: SharedMemory,
        inputs: Box<CreateInputs>,
    ) -> Result<ItemOrResult<Frame, FrameResult>> {
        let end = |result| {
            Ok(ItemOrResult::Result(FrameResult::Create(
                CreateOutcome::new(
                    InterpreterResult {
                        result,
                        gas: Gas::new(inputs.gas_limit()),
                        output: Bytes::new(),
                    },
                    None,
                ),
            )))
        };
        let (caller, value) = (inputs.caller(), inputs.value());
        let sdb = &mut self.ctx.journaled_state;
        if inputs.scheme() == CreateScheme::Create {
            // For the address.
            sdb.charge(&[Read::Nonce(caller)])?;
        }
        if depth > CALL_STACK_LIMIT as usize {
            return end(InstructionResult::CallTooDeep);
        }
        sdb.charge(&[Read::Balance(caller)])?;
        if sdb.balance(caller)? < value {
            return end(InstructionResult::OutOfFunds);
        }
        sdb.charge(&[Read::Nonce(caller)])?;
        let nonce = sdb.nonce(caller)?;
        let Some(next) = nonce.checked_add(1) else {
            return end(InstructionResult::Return);
        };
        sdb.set_nonce(caller, next)?;
        let address = inputs.created_address(nonce);
        // Stays warm even if the creation reverts.
        sdb.warm_address(address);
        sdb.charge(&[Read::Account(address), Read::Nonce(address)])?;
        let checkpoint =
            match sdb.create_account_checkpoint(caller, address, value, SPEC) {
                Ok(c) => c,
                Err(e) => return end(e.into()),
            };
        sdb.take_fault()?;

        let hash = matches!(inputs.scheme(), CreateScheme::Create2 { .. })
            .then(|| inputs.init_code_hash());
        let code = Bytecode::new_legacy(inputs.init_code().clone());
        let gas_limit = inputs.gas_limit();
        let mut eth = EthFrame::invalid();
        eth.clear(
            FrameData::Create(CreateFrame {
                created_address: address,
            }),
            FrameInput::Create(inputs),
            depth,
            memory,
            ExtBytecode::new_with_optional_hash(code, hash),
            InputsImpl {
                target_address: address,
                caller_address: caller,
                bytecode_address: None,
                input: CallInput::default(),
                call_value: value,
                depth,
            },
            false,
            SPEC,
            gas_limit,
            0,
            checkpoint,
        );
        Ok(ItemOrResult::Item(Frame {
            eth,
            true_caller: address,
        }))
    }
}

/// What these frames add to the transaction's refund counter.
fn refunds_of(frames: &[Frame]) -> i64 {
    frames
        .iter()
        .map(|f| f.eth.interpreter.gas.refunded())
        .sum()
}

fn node_error(e: ContextError<StateError>) -> Error {
    match e {
        ContextError::Db(e) => e.0,
        ContextError::Custom(e) => Error::Store(e),
    }
}

/// `core.IntrinsicGas` as the Go node calls it, without the price for init
/// code that Shanghai added.
pub fn intrinsic_gas(msg: &Message) -> u64 {
    let zeros = msg.data.iter().filter(|b| **b == 0).count() as u64;
    let len = msg.data.len() as u64;
    let slots: u64 = msg.access_list.iter().map(|(_, s)| s.len() as u64).sum();
    let base = match msg.to {
        Some(_) => 21_000,
        None => 53_000,
    };
    base + zeros * 4
        + (len - zeros) * 16
        + msg.access_list.len() as u64 * 2_400
        + slots * 1_900
}
