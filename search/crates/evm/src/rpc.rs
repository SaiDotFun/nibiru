//! The Ethereum JSON-RPC methods this index answers, with the parameters and
//! results of Go's `evm/jsonrpc`.

use std::fmt::Write;

use nibiru_search_types::Error;
use serde::Serialize;
use serde_json::{json, Value};

use crate::block::{Log, Receipt};
use crate::bloom::Bloom;
use crate::index::{BlockId, EvmIndex, Filter, Limits};
use crate::tx::{EthTx, Hash, Kind, U256};

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct RpcError {
    pub code: i64,
    pub message: String,
}

impl From<Error> for RpcError {
    fn from(e: Error) -> Self {
        let message = match e {
            Error::Query(m) => m,
            other => other.to_string(),
        };
        Self {
            code: -32000,
            message,
        }
    }
}

type Parsed<T> = Result<T, String>;

/// The methods [`call`] answers.
pub const METHODS: [&str; 4] = [
    "eth_getLogs",
    "eth_getTransactionReceipt",
    "eth_getTransactionLogs",
    "eth_getBlockReceipts",
];

/// Answers one call. `None` means the method is not one of [`METHODS`].
/// `params` is the `params` member of the request, or null without one.
/// `check` stops the search with the error it returns.
pub fn call(
    index: &EvmIndex,
    limits: Limits,
    method: &str,
    params: &Value,
    check: &dyn Fn() -> nibiru_search_types::Result<()>,
) -> Option<Result<Value, RpcError>> {
    Some(match method {
        "eth_getLogs" => {
            let mut out = String::new();
            write_logs(index, limits, params, check, &mut out).map(|()| {
                serde_json::from_str(&out).expect("logs are written as JSON")
            })
        }
        "eth_getTransactionReceipt" => hash_argument(params).and_then(|hash| {
            check()?;
            Ok(index
                .receipt(&hash)?
                .map_or(Value::Null, |(r, logs)| receipt_json(&r, &logs)))
        }),
        // Unlike a receipt, Go answers a miss and a failed transaction with an
        // error here.
        "eth_getTransactionLogs" => hash_argument(params).and_then(|hash| {
            check()?;
            let refused = |why: &str| {
                Err(RpcError {
                    code: -32000,
                    message: format!("{why}{}", data(&hash)),
                })
            };
            match index.receipt(&hash)? {
                None => refused(
                    "tx not found: ethereum transaction not found, hash: ",
                ),
                Some((r, _)) if r.failed => {
                    refused("eth tx did not succeed: txHash ")
                }
                Some((_, logs)) => Ok(logs.iter().map(log_json).collect()),
            }
        }),
        "eth_getBlockReceipts" => argument(params, block_id).and_then(|id| {
            let receipts = index.block_receipts(id, check)?;
            let json = |all: Vec<(Receipt, Vec<Log>)>| {
                all.iter().map(|(r, logs)| receipt_json(r, logs)).collect()
            };
            Ok(receipts.map_or(Value::Null, json))
        }),
        _ => return None,
    })
}

/// The transaction hash that is the only argument of a method.
pub fn hash_argument(params: &Value) -> Result<Hash, RpcError> {
    argument(params, |p| fixed(p, "hash"))
}

/// Answers like [`call`], but appends the result to `out` as JSON. Logs are
/// written one by one, since there can be thousands. After an error `out` ends
/// in an incomplete result.
pub fn write(
    index: &EvmIndex,
    limits: Limits,
    method: &str,
    params: &Value,
    check: &dyn Fn() -> nibiru_search_types::Result<()>,
    out: &mut String,
) -> Option<Result<(), RpcError>> {
    if method == "eth_getLogs" {
        return Some(write_logs(index, limits, params, check, out));
    }
    let result = call(index, limits, method, params, check)?;
    Some(
        result.map(|value| {
            write!(out, "{value}").expect("a String takes all text")
        }),
    )
}

fn write_logs(
    index: &EvmIndex,
    limits: Limits,
    params: &Value,
    check: &dyn Fn() -> nibiru_search_types::Result<()>,
    out: &mut String,
) -> Result<(), RpcError> {
    let (blocks, filter) = argument(params, criteria)?;
    out.push('[');
    let mut separator = "";
    let mut found = |log: Log| {
        out.push_str(separator);
        out.push_str(
            &serde_json::to_string(&LogJson::from(&log))
                .expect("it has string keys"),
        );
        separator = ",";
    };
    match blocks {
        Blocks::Hash(hash) => {
            index.each_block_log(&hash, &filter, check, &mut found)?
        }
        Blocks::Range(from, to) => {
            index.each_log(&filter, (from, to), limits, check, &mut found)?
        }
    }
    out.push(']');
    Ok(())
}

/// Parses the only argument of a method.
fn argument<T>(
    params: &Value,
    parse: impl Fn(&Value) -> Parsed<T>,
) -> Result<T, RpcError> {
    let invalid = |message| RpcError {
        code: -32602,
        message,
    };
    let args = match params {
        Value::Null => &[],
        Value::Array(args) => args.as_slice(),
        _ => return Err(invalid("non-array args".into())),
    };
    match args {
        [] | [Value::Null] => {
            Err(invalid("missing value for required argument 0".into()))
        }
        [arg] => {
            parse(arg).map_err(|m| invalid(format!("invalid argument 0: {m}")))
        }
        _ => Err(invalid("too many arguments, want at most 1".into())),
    }
}

enum Blocks {
    Hash([u8; 32]),
    Range(Option<u64>, Option<u64>),
}

fn criteria(arg: &Value) -> Parsed<(Blocks, Filter)> {
    let fields = arg.as_object().ok_or("filter is not an object")?;
    let get = |name: &str| fields.get(name).filter(|v| !v.is_null());

    let blocks = match (get("blockHash"), get("fromBlock"), get("toBlock")) {
        (Some(hash), None, None) => Blocks::Hash(fixed(hash, "hash")?),
        (Some(_), ..) => {
            return Err("cannot specify both BlockHash and FromBlock/ToBlock, \
                        choose one or the other"
                .into())
        }
        (None, from, to) => {
            let height = |v: Option<&Value>| v.map_or(Ok(None), block_number);
            Blocks::Range(height(from)?, height(to)?)
        }
    };
    let addresses = match get("address") {
        None => vec![],
        Some(Value::Array(list)) => list
            .iter()
            .map(|a| fixed(a, "address"))
            .collect::<Parsed<_>>()?,
        Some(one) => vec![fixed(one, "address")?],
    };
    let topics = match get("topics") {
        None => vec![],
        Some(Value::Array(list)) if list.len() > 4 => {
            return Err("exceed max topics".into())
        }
        Some(Value::Array(list)) => {
            list.iter().map(topic).collect::<Parsed<_>>()?
        }
        Some(_) => return Err("invalid topic(s)".into()),
    };
    Ok((blocks, Filter { addresses, topics }))
}

/// The alternatives for one position. Empty means any topic.
fn topic(v: &Value) -> Parsed<Vec<[u8; 32]>> {
    match v {
        Value::Null => Ok(vec![]),
        Value::Array(any) if any.len() > 1000 => Err("exceed max topics".into()),
        Value::Array(any) if any.contains(&Value::Null) => Ok(vec![]),
        Value::Array(any) => any.iter().map(|t| fixed(t, "topic")).collect(),
        one => Ok(vec![fixed(one, "topic")?]),
    }
}

fn block_id(v: &Value) -> Parsed<BlockId> {
    let number =
        |v| Ok(block_number(v)?.map_or(BlockId::Latest, BlockId::Number));
    match v {
        Value::String(s) if s.len() == 66 => {
            Ok(BlockId::Hash(fixed(v, "hash")?))
        }
        Value::Object(o) => match (o.get("blockHash"), o.get("blockNumber")) {
            (Some(_), Some(_)) => {
                Err("cannot specify both BlockHash and BlockNumber, \
                                       choose one or the other"
                    .into())
            }
            (Some(hash), None) => Ok(BlockId::Hash(fixed(hash, "hash")?)),
            (None, Some(n)) => number(n),
            (None, None) => Err("block number or hash is missing".into()),
        },
        _ => number(v),
    }
}

/// `None` stands for the newest block. Blocks are final once committed, so the
/// tags other than `earliest` all name it.
fn block_number(v: &Value) -> Parsed<Option<u64>> {
    let s = v.as_str().ok_or("block number is not a string")?;
    match s {
        "latest" | "pending" | "safe" | "finalized" => return Ok(None),
        "earliest" => return Ok(Some(0)),
        _ => {}
    }
    let digits = s.strip_prefix("0x").ok_or("hex string without 0x prefix")?;
    if digits.is_empty() || !digits.bytes().all(|b| b.is_ascii_hexdigit()) {
        return Err("invalid hex string".into());
    }
    if digits.len() > 1 && digits.starts_with('0') {
        return Err("hex number with leading zero digits".into());
    }
    match u64::from_str_radix(digits, 16) {
        Ok(n) if n <= i64::MAX as u64 => Ok(Some(n)),
        _ => Err("block number larger than int64".into()),
    }
}

fn fixed<const N: usize>(v: &Value, what: &str) -> Parsed<[u8; N]> {
    let s = v
        .as_str()
        .ok_or_else(|| format!("{what} is not a string"))?;
    let digits = s
        .strip_prefix("0x")
        .or_else(|| s.strip_prefix("0X"))
        .ok_or("hex string without 0x prefix")?;
    let bytes = hex::decode(digits).map_err(|_| "invalid hex string")?;
    let len = bytes.len();
    bytes.try_into().map_err(|_| {
        format!("hex has invalid length {len} after decoding; expected {N} for {what}")
    })
}

fn data(bytes: &[u8]) -> String {
    format!("0x{}", hex::encode(bytes))
}

fn quantity(n: impl Into<u64>) -> String {
    format!("{:#x}", n.into())
}

/// A quantity of up to 256 bits.
fn big(n: &U256) -> String {
    let digits = hex::encode(n);
    match digits.trim_start_matches('0') {
        "" => "0x0".into(),
        digits => format!("0x{digits}"),
    }
}

/// The transaction as `eth_getTransactionByHash` reports it. `included` is its
/// receipt, or `None` while it waits in the mempool. `chain_id` is that of the
/// chain, which stands for the one a legacy transaction does not name.
pub fn transaction_json(
    tx: &EthTx,
    chain_id: u64,
    included: Option<&Receipt>,
) -> Value {
    let (offered, fees) = match &tx.kind {
        Kind::Legacy { gas_price } | Kind::AccessList { gas_price } => {
            (gas_price, None)
        }
        Kind::DynamicFee { tip_cap, fee_cap } => {
            (fee_cap, Some((tip_cap, fee_cap)))
        }
    };
    let mut out = json!({
        "blockHash": included.map(|r| data(&r.block_hash)),
        "blockNumber": included.map(|r| quantity(r.block_number)),
        "transactionIndex": included.map(|r| quantity(r.index)),
        // Go ignores a signature it cannot recover and reports the zero address.
        "from": data(&tx.signer().unwrap_or_default()),
        "gas": quantity(tx.gas),
        // Wallets see a price of zero once a transaction is in a block.
        "gasPrice": if included.is_some() { "0x0".into() } else { big(offered) },
        "hash": data(&tx.hash),
        "input": data(&tx.input),
        "nonce": quantity(tx.nonce),
        "to": tx.to.map(|to| data(&to)),
        "value": big(&tx.value),
        "type": quantity(tx.type_id()),
        "chainId": quantity(chain_id),
        "v": big(&tx.v),
        "r": big(&tx.r),
        "s": big(&tx.s),
    });
    if let Some((tip_cap, fee_cap)) = fees {
        out["maxPriorityFeePerGas"] = big(tip_cap).into();
        out["maxFeePerGas"] = big(fee_cap).into();
    }
    if !matches!(tx.kind, Kind::Legacy { .. }) {
        out["chainId"] = big(&tx.chain_id).into();
        let entry = |(address, keys): &(_, Vec<Hash>)| {
            let address: &[u8; 20] = address;
            let keys: Vec<_> = keys.iter().map(|k| data(k)).collect();
            json!({ "address": data(address), "storageKeys": keys })
        };
        out["accessList"] = tx.access_list.iter().map(entry).collect();
    }
    out
}

pub fn log_json(l: &Log) -> Value {
    serde_json::to_value(LogJson::from(l)).expect("it has string keys")
}

/// The fields are in alphabetical order, as `Value` writes them in receipts.
#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct LogJson {
    address: String,
    block_hash: String,
    block_number: String,
    data: String,
    log_index: String,
    removed: bool,
    topics: Vec<String>,
    transaction_hash: String,
    transaction_index: String,
}

impl From<&Log> for LogJson {
    fn from(l: &Log) -> Self {
        LogJson {
            address: data(&l.address),
            block_hash: data(&l.block_hash),
            block_number: quantity(l.block_number),
            data: data(&l.data),
            log_index: quantity(l.index),
            removed: l.removed,
            topics: l.topics.iter().map(|t| data(t)).collect(),
            transaction_hash: data(&l.tx_hash),
            transaction_index: quantity(l.tx_index),
        }
    }
}

/// Leaves out `from` when the signature is invalid, and `to` when the
/// transaction creates a contract.
pub fn receipt_json(r: &Receipt, logs: &[Log]) -> Value {
    let mut out = json!({
        "type": quantity(r.kind),
        "status": quantity(u8::from(!r.failed)),
        "cumulativeGasUsed": quantity(r.cumulative_gas_used),
        "logsBloom": data(&Bloom::of(logs).0),
        "logs": logs.iter().map(log_json).collect::<Vec<_>>(),
        "transactionHash": data(&r.tx_hash),
        // Go reports the zero address unless the transaction creates one.
        "contractAddress": data(&r.created.unwrap_or_default()),
        "gasUsed": quantity(r.gas_used),
        // Wallets see a price of zero, whatever the transaction offered.
        "effectiveGasPrice": "0x0",
        "blockHash": data(&r.block_hash),
        "blockNumber": quantity(r.block_number),
        "transactionIndex": quantity(r.index),
    });
    if let Some(from) = &r.from {
        out["from"] = data(from).into();
    }
    if let Some(to) = &r.to {
        out["to"] = data(to).into();
    }
    out
}
