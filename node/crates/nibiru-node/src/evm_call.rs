//! `EthCall` and `EstimateGas` of `evm/evmstate/grpc_query.go`: messages that
//! run on a stored state and leave nothing behind.

use std::time::{Duration, Instant};

use nibiru_node_evm::{simulate, BlockConfig, Message, MessageError, Receipt};
use nibiru_node_fees::{sdk, Accounts, BASE_FEE_WEI};
use nibiru_node_store::Overlay;
use nibiru_node_types::KvRead;
use nibiru_node_wasm_host::WasmHost;
use nibiru_std::proto::eth::evm::{
    EstimateGasResponse, EthCallRequest, Log, MsgEthereumTxResponse,
};
use prost::Message as _;
use revm::primitives::{hex, Address, Bytes, Log as EvmLog, B256, U256};
use serde::Deserialize;

use crate::evm::{is_zero_gas, with_block};
use crate::{Error, QueryState, Result};

const TX_GAS: u64 = 21_000;
/// The most gas that one call may use, as in Go's default configuration.
/// It limits the size of an answer as well, because memory costs gas.
// shortcut: this is all that limits the time of one run. Add a deadline when
// the EVM crate can stop a run.
const GAS_CAP: u64 = 25_000_000;
/// An estimate starts no further run after this time, Go's default for calls.
const ESTIMATE_TIME: Duration = Duration::from_secs(5);
/// How far above the lowest working limit an estimate may be.
const TOLERANCE: f64 = 0.015;

#[derive(Default, Deserialize)]
#[serde(default, rename_all = "camelCase")]
struct CallArgs {
    from: Option<Address>,
    to: Option<Address>,
    gas: Option<U256>,
    gas_price: Option<U256>,
    max_fee_per_gas: Option<U256>,
    max_priority_fee_per_gas: Option<U256>,
    value: Option<U256>,
    data: Option<Bytes>,
    input: Option<Bytes>,
    access_list: Option<Vec<Access>>,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct Access {
    address: Address,
    storage_keys: Vec<B256>,
}

fn status(code: &str, message: impl std::fmt::Display) -> Error {
    let text = format!("rpc error: code = {code} desc = {message}");
    match code {
        "InvalidArgument" => sdk::invalid_request(text).into(),
        _ => sdk::unknown_request(text).into(),
    }
}

impl CallArgs {
    fn parse(json: &[u8]) -> Result<Self> {
        let args: Self = serde_json::from_slice(json)
            .map_err(|e| status("InvalidArgument", e))?;
        if args.gas.is_some_and(|gas| gas > U256::from(u64::MAX)) {
            return Err(status("InvalidArgument", "gas is over 64 bits"));
        }
        Ok(args)
    }

    /// `JsonTxArgs.toMessage`. The gas limit is the wanted one or `cap`,
    /// whichever is lower.
    fn message(
        self,
        cap: u64,
        nonce: u64,
        zero_gas: bool,
    ) -> std::result::Result<Message, &'static str> {
        let fee = self.max_fee_per_gas.unwrap_or_default();
        let tip = self.max_priority_fee_per_gas.unwrap_or_default();
        let with_1559 = self.max_fee_per_gas.is_some()
            || self.max_priority_fee_per_gas.is_some();
        let price = match self.gas_price {
            _ if zero_gas => U256::ZERO,
            Some(_) if with_1559 => {
                return Err("both gasPrice and (maxFeePerGas or \
                            maxPriorityFeePerGas) specified")
            }
            Some(price) => price,
            None => fee.min(tip.saturating_add(BASE_FEE_WEI)),
        };
        let slot = |key: B256| U256::from_be_bytes(key.0);
        Ok(Message {
            from: self.from.unwrap_or_default(),
            to: self.to,
            nonce,
            value: self.value.unwrap_or_default(),
            gas_limit: self.gas.map_or(cap, |gas| gas.to::<u64>().min(cap)),
            gas_price: u128::try_from(price)
                .map_err(|_| "gas price is over 128 bits")?,
            data: self.input.or(self.data).unwrap_or_default(),
            access_list: self
                .access_list
                .unwrap_or_default()
                .into_iter()
                .map(|a| {
                    let keys = a.storage_keys.into_iter().map(slot);
                    (a.address, keys.collect())
                })
                .collect(),
        })
    }
}

/// `evm.NewRevertError`.
fn revert_text(output: &[u8]) -> String {
    if output.is_empty() {
        return "execution reverted".into();
    }
    match revert_reason(output) {
        Some(reason) => {
            format!("execution reverted with reason \"{reason}\"")
        }
        None => format!(
            "execution reverted with undecodable reason (raw hex: {})",
            hex::encode(output)
        ),
    }
}

/// The text in `Error(string)` or the meaning of `Panic(uint256)`.
fn revert_reason(output: &[u8]) -> Option<String> {
    let (selector, data) = output.split_first_chunk::<4>()?;
    let word = |at: usize| {
        let bytes = data.get(at..at.checked_add(32)?)?;
        Some(U256::from_be_slice(bytes))
    };
    match selector {
        [0x08, 0xc3, 0x79, 0xa0] => {
            let at = usize::try_from(word(0)?).ok()?;
            let length = usize::try_from(word(at)?).ok()?;
            let start = at.checked_add(32)?;
            let text = data.get(start..start.checked_add(length)?)?;
            Some(String::from_utf8_lossy(text).into_owned())
        }
        [0x4e, 0x48, 0x7b, 0x71] => {
            let code = word(0)?;
            let reason = match u64::try_from(code).ok() {
                Some(0x00) => "generic panic",
                Some(0x01) => "assert(false)",
                Some(0x11) => "arithmetic underflow or overflow",
                Some(0x12) => "division or modulo by zero",
                Some(0x21) => "enum overflow",
                Some(0x22) => "invalid encoded storage byte array accessed",
                Some(0x31) => {
                    "out-of-bounds array access; popping on an empty array"
                }
                Some(0x32) => "out-of-bounds access of an array or bytesN",
                Some(0x41) => "out of memory",
                Some(0x51) => "uninitialized function",
                _ => return Some(format!("unknown panic code: {code:#x}")),
            };
            Some(reason.into())
        }
        _ => None,
    }
}

/// Go's queries do not know the block's gas limit, so contracts read 0.
fn in_block<T>(
    wasm: &WasmHost,
    state: &QueryState,
    run: impl FnOnce(&BlockConfig<'_>) -> Result<T>,
) -> Result<T> {
    with_block(wasm, &*state.view, &state.ctx, None, 0, run)?
}

/// The most gas a run may use. Clients may only lower it.
fn gas_cap(wanted: u64) -> u64 {
    match wanted {
        0 => GAS_CAP,
        cap => cap.min(GAS_CAP),
    }
}

fn nonce_of(view: &dyn KvRead, address: Address) -> Result<u64> {
    let account = Accounts::get(view, &address[..])?;
    Ok(account.map_or(0, |a| a.base().sequence))
}

/// Go has no hash of the block here either.
fn log(log: &EvmLog, index: usize, height: u64) -> Log {
    let topics = log.data.topics().iter();
    Log {
        address: log.address.to_string(),
        topics: topics.map(hex::encode_prefixed).collect(),
        data: log.data.data.0.clone(),
        block_number: height,
        tx_hash: hex::encode_prefixed(B256::ZERO),
        block_hash: hex::encode_prefixed(B256::ZERO),
        index: index as u64,
        ..Default::default()
    }
}

fn call_request(data: &[u8]) -> Result<EthCallRequest> {
    let data = nibiru_node_tx::canonical("eth.evm.v1.EthCallRequest", data)
        .map_err(|e| sdk::invalid_request(e.msg))?;
    Ok(EthCallRequest::decode(&data[..]).map_err(sdk::invalid_request)?)
}

pub(crate) fn call(
    wasm: &WasmHost,
    state: &QueryState,
    data: &[u8],
) -> Result<Vec<u8>> {
    let request = call_request(data)?;
    let view: &dyn KvRead = &*state.view;
    let args = CallArgs::parse(&request.args)?;
    let zero_gas = is_zero_gas(view, args.to)?;
    let nonce = nonce_of(view, args.from.unwrap_or_default())?;
    let msg = args
        .message(gas_cap(request.gas_cap), nonce, zero_gas)
        .map_err(|e| status("InvalidArgument", e))?;
    in_block(wasm, state, |block| {
        let (receipt, logs) =
            simulate(view, block, &msg).map_err(|e| match e {
                MessageError::Node(e) => Error::from(e),
                e => status("Internal", e),
            })?;
        let height = block.ctx.height;
        let logs = logs.iter().enumerate();
        Ok(MsgEthereumTxResponse {
            hash: hex::encode_prefixed(B256::ZERO),
            logs: logs.map(|(i, l)| log(l, i, height)).collect(),
            ret: receipt.output.0,
            vm_error: receipt.vm_error,
            gas_used: receipt.gas_used,
        }
        .encode_to_vec())
    })
}

pub(crate) fn estimate(
    wasm: &WasmHost,
    state: &QueryState,
    data: &[u8],
) -> Result<Vec<u8>> {
    let request = call_request(data)?;
    let cap = request.gas_cap;
    if cap < TX_GAS {
        return Err(status(
            "InvalidArgument",
            format!("gas cap cannot be lower than {TX_GAS}"),
        ));
    }
    let view: &dyn KvRead = &*state.view;
    let args = CallArgs::parse(&request.args)?;
    let zero_gas = is_zero_gas(view, args.to)?;
    let from = args.from.unwrap_or_default();
    let nonce = nonce_of(view, from)?;
    let wanted = args.gas.map(|gas| gas.to::<u64>());
    let high = wanted.filter(|gas| *gas >= TX_GAS).unwrap_or(cap);
    let high = high.min(gas_cap(cap));
    let msg = args
        .message(cap, nonce, zero_gas)
        .map_err(|e| status("Internal", e))?;

    // The checks before a transaction create the sender and count its nonce.
    let mut store = Overlay::new(view);
    let mut account = match Accounts::get(&store, &from[..])? {
        Some(account) => account,
        None => Accounts::create(&mut store, &from[..])?,
    };
    account.base_mut().sequence = nonce + 1;
    Accounts::set(&mut store, &from[..], &account)?;

    let end = Instant::now() + ESTIMATE_TIME;
    let gas = in_block(wasm, state, |block| {
        // `None` means that the message needs more gas to start.
        let run = |gas: u64| -> Result<Option<Receipt>> {
            check_time(end)?;
            let msg = Message {
                gas_limit: gas,
                ..msg.clone()
            };
            match simulate(&store, block, &msg) {
                Ok((receipt, _)) => Ok(Some(receipt)),
                Err(MessageError::IntrinsicGas { .. }) => Ok(None),
                Err(MessageError::Node(e)) => Err(e.into()),
                Err(e) => Err(sdk::internal(format!(
                    "error applying EVM message to StateDB: {e}"
                ))
                .into()),
            }
        };
        search(high, run)
    })?;
    Ok(EstimateGasResponse { gas }.encode_to_vec())
}

fn check_time(end: Instant) -> Result<()> {
    if Instant::now() < end {
        return Ok(());
    }
    Err(status("DeadlineExceeded", "the gas estimate took too long"))
}

/// Finds a gas limit near the lowest one that works, starting with one run at
/// the highest.
fn search(
    mut high: u64,
    run: impl Fn(u64) -> Result<Option<Receipt>>,
) -> Result<u64> {
    let refused = |text: String| Error::from(sdk::invalid_request(text));
    let too_little =
        |high| refused(format!("gas required exceeds allowance ({high})"));
    let first = run(high)
        .map_err(|e| e.context("eth call exec error"))?
        .ok_or_else(|| too_little(high))?;
    match first.vm_error.as_str() {
        "" => {}
        "out of gas" => return Err(too_little(high)),
        "execution reverted" => {
            let text = revert_text(&first.output);
            return Err(refused(format!("estimate gas VMError: {text}")));
        }
        other => return Err(refused(format!("estimate gas VMError: {other}"))),
    }
    // Above 0, because the search doubles it.
    let mut low = first.gas_used.max(2) - 1;
    while low + 1 < high {
        if (high - low) as f64 / (high as f64) < TOLERANCE {
            break;
        }
        // Most transactions need little more than they use.
        let middle = ((high + low) / 2).min(low * 2);
        let works = run(middle)?.is_some_and(|r| r.vm_error.is_empty());
        if works {
            high = middle;
        } else {
            low = middle;
        }
    }
    Ok(high)
}

#[cfg(test)]
#[path = "evm_call_test.rs"]
mod tests;
