//! Ethereum transactions in blocks and in the mempool: the parts of
//! `evm/evmante`, `MsgServer.EthereumTx` and the EVM's end block that connect
//! the checks, the EVM and the block.

use std::cell::RefCell;
use std::sync::{MutexGuard, PoisonError};

use nibiru_bft_proto::types::Header;
use nibiru_bft_types::{self as bft, merkle::sha256};
use nibiru_node_ante::{
    self as ante, check_evm_tx, eth_chain_id, Admitted, AnteCtx, EvmMempool,
    Mode, Outcome,
};
use nibiru_node_evm::{
    end_block, execute_ethereum_tx, BlockConfig, BlockProgress, EthereumTx,
    EthereumTxError, FunToken, Instantiate, Message, MessageError,
    OraclePrecompile, Precompile, PrecompileCall, PrecompileOutput,
    WasmContracts, WasmError, WasmState,
};
use nibiru_node_fees::{
    effective_gas_price, sdk, Coin, NativeBank, TxGas, BASE_FEE_WEI, U256,
};
use nibiru_node_store::{store_key, Overlay};
use nibiru_node_tx::{DecodedTx, EthTx, EthTxKind, GasKind};
use nibiru_node_types::{
    self as types, AnyMsg, BlockCtx, Event, ExecResult, GasMeter, KvRead,
    KvWrite,
};
use nibiru_node_wasm_host::{self as wasm, Ctx, State, WasmHost};
use nibiru_std::proto::eth::evm::Params;
use nibiru_std::proto::nibiru::sudo::ZeroGasActors;
use prost::Message as _;
use revm::primitives::{address, Address, B256};

use crate::block::{header, staking_records, Env};
use crate::evm_query::hex_address;
use crate::modules::Modules;
use crate::{Error, Result};

pub(crate) const MSG_ETHEREUM_TX: &str = "/eth.evm.v1.MsgEthereumTx";
/// What a transaction pays when it fails before its own cost is known.
const TX_GAS: u64 = 21_000;
/// Precompiles of the Go node that this node does not have yet. A block that
/// calls one gives another result here, so a comparison should name it.
// shortcut: empty this once the Wasm adapter is in.
pub const UNPORTED_PRECOMPILES: [Address; 1] =
    [address!("0000000000000000000000000000000000000802")];

/// The EVM's part of a block.
#[derive(Clone, Debug, Default)]
pub(crate) struct EvmBlock {
    /// The running block. Without it, the header that the state remembers.
    pub header: Option<Header>,
    pub progress: BlockProgress,
    /// Where the block stands if the running transaction is accepted.
    next: Option<BlockProgress>,
}

impl EvmBlock {
    /// Ends the running transaction. A rejected one leaves only its error text,
    /// which is not state.
    pub fn finish(&mut self, accepted: bool) {
        let Some(next) = self.next.take() else { return };
        if accepted {
            self.progress = next;
        } else {
            self.progress.last_error = next.last_error;
        }
    }
}

/// A precompile that this node does not have yet. A call to it fails, which is
/// another result than the Go node gives.
struct Unported(Address);

impl Precompile for Unported {
    fn address(&self) -> Address {
        self.0
    }

    fn run(
        &self,
        _: &mut nibiru_node_evm::Evm<'_>,
        _: &PrecompileCall,
    ) -> types::Result<PrecompileOutput> {
        Ok(PrecompileOutput {
            error: Some(format!("no precompile {} in this node", self.0)),
            ..Default::default()
        })
    }
}

/// Whether the rules that an upgrade turned on apply in this block
/// (`MessageValidationActive` in x/upgrade).
fn new_limits_apply(state: &dyn KvRead, ctx: &BlockCtx) -> types::Result<bool> {
    let key = store_key("upgrade", b"messageValidationUpgradeHeight");
    let Some(bytes) = state.get(&key)? else {
        return Ok(false);
    };
    let height = bytes.try_into().map_err(|_| {
        types::Error::Store("corrupt height of an upgrade".into())
    })?;
    Ok(ctx.height > u64::from_be_bytes(height))
}

pub(crate) fn params_key() -> Vec<u8> {
    store_key("evm", &[&[3][..], &[0; 8]].concat())
}

/// Go adds the operations of these EIPs to the interpreter, which this node
/// cannot. The list is empty unless governance changes it.
fn check_extra_eips(state: &dyn KvRead) -> types::Result<()> {
    let bytes = state.get(&params_key())?.unwrap_or_default();
    let params = Params::decode(&bytes[..]).map_err(|e| {
        types::Error::Store(format!("corrupt EVM parameters: {e}"))
    })?;
    if params.extra_eips.is_empty() {
        return Ok(());
    }
    Err(types::Error::Store(format!(
        "this node cannot run the EVM with extra_eips {:?}",
        params.extra_eips
    )))
}

/// Who the sudo module or its contract exempts from fees, without gas.
pub(crate) fn zero_gas_actors(
    state: &dyn KvRead,
) -> types::Result<ZeroGasActors> {
    let contract = ante::sudo_contract(state)?;
    Ok(ante::zero_gas_actors(state, contract.as_deref())?)
}

/// Whether calls to this contract cost nothing.
pub(crate) fn is_zero_gas(
    state: &dyn KvRead,
    to: Option<Address>,
) -> types::Result<bool> {
    let Some(to) = to else { return Ok(false) };
    let contracts = zero_gas_actors(state)?.always_zero_gas_contracts;
    Ok(contracts.iter().any(|text| hex_address(text) == Some(to)))
}

/// Zero for a header that consensus would refuse, as in Go.
fn header_hash(header: &Header) -> B256 {
    bft::Header::try_from(header.clone())
        .map_or(B256::ZERO, |h| B256::left_padding_from(&h.hash()))
}

/// The account of the validator with a consensus address, or none.
pub(crate) fn validator_account(
    state: &dyn KvRead,
    consensus_address: &[u8],
) -> types::Result<Option<Vec<u8>>> {
    let records = staking_records(state)?;
    let record = |prefix: u8, address: &[u8]| {
        let length = address.len() as u8;
        state.get(&[&records, &[prefix, length][..], address].concat())
    };
    let Some(operator) = record(0x22, consensus_address)? else {
        return Ok(None);
    };
    Ok(record(0x21, &operator)?.map(|_| operator))
}

/// The account of the block's proposer, or zero.
fn coinbase(state: &dyn KvRead, ctx: &BlockCtx) -> types::Result<Address> {
    let operator = validator_account(state, &ctx.proposer)?.unwrap_or_default();
    // Like geth's BytesToAddress: the last 20 bytes, padded on the left.
    let last = &operator[operator.len().saturating_sub(20)..];
    Ok(Address::left_padding_from(last))
}

/// The Wasm module for the oracle precompile, which only asks contracts. An
/// Ethereum transaction or call starts at the top, so the query has a new
/// `Ctx`. No message or query of a contract reaches the EVM; one that does must
/// bring its `Ctx` here. Go gives these transactions no index in the block.
// shortcut: the rest is for the Wasm precompile. Fill it in when that leaves
// `UNPORTED_PRECOMPILES`; until then nothing calls it.
struct Contracts<'a>(&'a WasmHost);

const NOT_PORTED: &str = "this node cannot call Wasm from the EVM yet";

impl WasmContracts for Contracts<'_> {
    fn query(
        &self,
        state: WasmState<'_>,
        contract: &[u8],
        msg: &[u8],
    ) -> std::result::Result<Vec<u8>, WasmError> {
        let mut store = Overlay::new(&*state.store as &dyn KvRead);
        let run = &mut State {
            store: &mut store,
            gas: state.gas,
            events: state.events,
        };
        self.0
            .query_smart(&Ctx::new(state.block), run, contract, msg)
            .map_err(|e| match e {
                wasm::Error::OutOfGas => WasmError::OutOfGas,
                e @ wasm::Error::Abci { .. } => WasmError::Failed(e.to_string()),
                wasm::Error::Panic(text) => WasmError::Panicked(text),
                wasm::Error::Store(e) => WasmError::Node(types::Error::Store(e)),
            })
    }

    fn check_json(&self, _: &[u8]) -> std::result::Result<(), String> {
        Err(NOT_PORTED.into())
    }

    fn check_instantiate(
        &self,
        _: &Instantiate<'_>,
    ) -> std::result::Result<(), String> {
        Err(NOT_PORTED.into())
    }

    fn execute(
        &self,
        _: WasmState<'_>,
        _: &[u8],
        _: &[u8],
        _: &[u8],
        _: &[Coin],
    ) -> std::result::Result<Vec<u8>, WasmError> {
        Err(WasmError::Failed(NOT_PORTED.into()))
    }

    fn instantiate(
        &self,
        _: WasmState<'_>,
        _: &Instantiate<'_>,
    ) -> std::result::Result<(Vec<u8>, Vec<u8>), WasmError> {
        Err(WasmError::Failed(NOT_PORTED.into()))
    }
}

/// Calls `run` with what a block fixes for its Ethereum transactions
/// (`Keeper.NewEVM`). `gas_limit` is the block's.
pub(crate) fn with_block<T>(
    host: &WasmHost,
    state: &dyn KvRead,
    ctx: &BlockCtx,
    running: Option<&Header>,
    gas_limit: u64,
    run: impl FnOnce(&BlockConfig<'_>) -> T,
) -> Result<T> {
    let stored;
    let current = match running {
        Some(header) => Some(header),
        None => {
            stored = header(state, ctx.height)?;
            stored.as_ref()
        }
    };
    check_extra_eips(state)?;
    let coinbase = coinbase(state, ctx)?;

    // The EVM cannot report a failed read, so it is kept for after the run.
    let fault = RefCell::new(None);
    let block_hash = |height: u64| {
        let found = match current {
            Some(current) if height == ctx.height => Some(current.clone()),
            _ if height >= ctx.height => None,
            _ => header(state, height).unwrap_or_else(|e| {
                fault.replace(Some(e));
                None
            }),
        };
        found.map_or(B256::ZERO, |h| header_hash(&h))
    };
    let limits = new_limits_apply(state, ctx)?;
    let oracle = OraclePrecompile {
        contracts: &Contracts(host),
    };
    let unported = UNPORTED_PRECOMPILES.map(Unported);
    let mut precompiles: Vec<&dyn Precompile> = vec![&FunToken, &oracle];
    precompiles.extend(unported.iter().map(|p| p as &dyn Precompile));
    let result = run(&BlockConfig {
        ctx: ctx.clone(),
        evm_chain_id: eth_chain_id(&ctx.chain_id),
        coinbase,
        gas_limit,
        base_fee_wei: BASE_FEE_WEI.to::<u64>(),
        block_hash: &block_hash,
        bank: &NativeBank,
        precompiles: &precompiles,
        limit_logs: limits,
        limit_abi: limits,
    });
    match fault.take() {
        Some(e) => Err(e.into()),
        None => Ok(result),
    }
}

/// The message without a gas price, which depends on who pays.
fn message(tx: &EthTx, from: [u8; 20]) -> Message {
    let slots = |keys: &[[u8; 32]]| {
        keys.iter().map(|k| U256::from_be_bytes(*k)).collect()
    };
    Message {
        from: from.into(),
        to: tx.to.map(Address::from),
        nonce: tx.nonce,
        value: tx.value,
        gas_limit: tx.gas_limit,
        gas_price: 0,
        data: tx.data.clone().into(),
        access_list: tx
            .access_list
            .iter()
            .map(|(address, keys)| (Address::from(*address), slots(keys)))
            .collect(),
    }
}

/// `MsgEthereumTx.ValidateBasic`, wherever the message comes from.
pub(crate) fn validate(msg: &AnyMsg) -> nibiru_node_tx::Result<()> {
    // shortcut: the tx crate decodes this message only in a transaction. Call
    // `MsgEthereumTx::decode` once it is public.
    let mut alone = nibiru_node_tx::decode(&[])?;
    alone.messages = vec![msg.clone()];
    alone.eth_msg()?.validate(GasKind::Default).map(drop)
}

impl Modules {
    /// The checks before an Ethereum transaction runs. In `Check` mode an
    /// accepted one takes its nonce slot in the mempool.
    pub(crate) fn check_ethereum(
        &self,
        ante: &AnteCtx,
        store: &mut dyn KvWrite,
        tx: &DecodedTx,
        tx_index: u64,
    ) -> Outcome {
        let failed = |e| Outcome {
            gas: TxGas::spent(TX_GAS),
            result: Err(e),
        };
        let eth = match tx.eth_msg().and_then(|m| m.tx()) {
            Ok(eth) => eth,
            Err(e) => return failed(e.into()),
        };
        let mut pool = self.pool();
        let mut outcome =
            check_evm_tx(ante, &NativeBank, store, &pool, &eth, tx_index);
        if ante.mode == Mode::Check && outcome.result.is_ok() {
            let chain_id = U256::from(eth_chain_id(&ante.block.chain_id));
            let key = sha256(ante.tx_bytes);
            let taken = eth
                .sender(chain_id)
                .map_err(Into::into)
                .and_then(|sender| pool.insert(key, sender, eth.nonce));
            if let Err(e) = taken {
                outcome.result = Err(e);
            }
        }
        outcome
    }

    /// Frees the nonce slot of a transaction that left the mempool.
    pub(crate) fn forget_ethereum(&self, bytes: &[u8]) {
        self.pool().remove(&sha256(bytes));
    }

    /// A transaction whose checks panicked did not change the pool, so the lock
    /// stays usable after it.
    fn pool(&self) -> MutexGuard<'_, EvmMempool> {
        self.evm_mempool
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
    }

    /// Runs the message of an accepted Ethereum transaction.
    pub(crate) fn run_ethereum(
        &self,
        env: &mut Env,
        store: &mut dyn KvWrite,
        gas: &mut TxGas,
        tx: &DecodedTx,
        admitted: &Admitted,
        bytes: &[u8],
    ) -> Result<ExecResult> {
        let eth = tx.eth_msg()?.tx()?;
        let chain_id = U256::from(eth_chain_id(&env.ctx.chain_id));
        let mut msg = message(&eth, eth.sender(chain_id)?);
        let price =
            effective_gas_price(eth.gas_fee_cap, eth.gas_tip_cap, BASE_FEE_WEI);
        let paid_per_gas = (!admitted.zero_gas).then_some(price);
        if paid_per_gas.is_some() {
            msg.gas_price = u128::try_from(price)
                .map_err(|_| sdk::internal("gas price is over 128 bits"))?;
        }

        let state: &dyn KvRead = &*store;
        let mut progress = env.evm.progress.clone();
        let running = env.evm.header.as_ref();
        let outcome = with_block(
            &self.wasm,
            state,
            &env.ctx,
            running,
            env.gas.limit(),
            |block| {
                let tx = EthereumTx {
                    msg,
                    hash: eth.hash.into(),
                    tx_type: match eth.kind {
                        EthTxKind::Legacy => 0,
                        EthTxKind::AccessList => 1,
                        EthTxKind::DynamicFee => 2,
                    },
                    paid_per_gas,
                    cosmos_hash: sha256(bytes),
                    block_hash: (block.block_hash)(block.ctx.height),
                    ante_events: admitted.events.len(),
                };
                execute_ethereum_tx(state, block, &mut progress, &tx)
            },
        );
        env.evm.next = Some(progress);
        let outcome = outcome?.map_err(|e| {
            failure(e).context("failed to execute message; message index: 0")
        })?;
        nibiru_node_store::apply(outcome.writes, store)?;
        // The EVM keeps within the limit, and Go ignores a failure here.
        let _ = gas.consume(outcome.gas_used);
        Ok(ExecResult {
            data: outcome.response,
            events: outcome.events,
            gas_used: outcome.gas_used,
        })
    }
}

fn failure(e: EthereumTxError) -> Error {
    match e {
        EthereumTxError::Message(MessageError::Node(e)) => e.into(),
        EthereumTxError::Refund(sender, e) => Error::from(e).context(format!(
            "EthereumTx error: error refunding leftover gas to sender {sender}"
        )),
        e => sdk::internal(e).into(),
    }
}

/// The bloom filter of the block and the wei that it created or destroyed.
pub(crate) fn end(
    store: &mut dyn KvWrite,
    block: &EvmBlock,
) -> Result<Vec<Event>> {
    Ok(end_block(store, &block.progress.bloom)?)
}

#[cfg(test)]
#[path = "evm_test.rs"]
mod tests;
