//! Receipts, logs and the bloom filter of one block, derived from Cosmos
//! transaction results with the rules of Go's `evm/indexer` and `evm/jsonrpc`.

use std::collections::HashMap;

use base64::Engine;
use nibiru_search_types::{BlockRecord, Error, Event, Result, TxRecord};
use serde::de::DeserializeOwned;
use serde::{Deserialize, Deserializer};
use serde_json::{Map, Value};

use crate::bloom::Bloom;
use crate::tx::{decode, eth_chain_id, hex_to, Address, Hash};

const PENDING_TX: &str = "pending_ethereum_tx";
const ETHEREUM_TX: &str = "eth.evm.v1.EventEthereumTx";
const TX_LOG: &str = "eth.evm.v1.EventTxLog";
const BLOCK_BLOOM: &str = "eth.evm.v1.EventBlockBloom";

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Log {
    pub address: Address,
    pub topics: Vec<Hash>,
    pub data: Vec<u8>,
    pub block_number: u64,
    pub tx_hash: Hash,
    pub tx_index: u64,
    pub block_hash: Hash,
    /// Position in the block, counted over the logs of Ethereum transactions.
    pub index: u64,
    pub removed: bool,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Receipt {
    pub tx_hash: Hash,
    pub block_number: u64,
    pub block_hash: Hash,
    /// Position among the Ethereum transactions of the block.
    pub index: u32,
    /// Position of the Cosmos transaction, and of the message inside it.
    pub tx_index: u32,
    pub msg_index: u32,
    pub kind: u8,
    pub failed: bool,
    pub gas_used: u64,
    pub cumulative_gas_used: u64,
    /// `None` when the signature is invalid.
    pub from: Option<Address>,
    pub to: Option<Address>,
    pub created: Option<Address>,
    /// Its logs are this run of the block's logs.
    pub first_log: u32,
    pub log_count: u32,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct EvmBlock {
    /// The bloom filter the chain recorded, zero if it recorded none.
    pub bloom: Bloom,
    /// Every log in emission order, including logs of messages that are not
    /// Ethereum transactions, such as `MsgConvertCoinToEvm`.
    pub logs: Vec<Log>,
    pub receipts: Vec<Receipt>,
}

impl EvmBlock {
    pub fn derive(block: &BlockRecord) -> Result<Self> {
        let chain_id = eth_chain_id(&block.chain_id);
        let mut logs = Vec::new();
        let mut receipts = Vec::new();
        let mut gas_before = 0u64;
        for tx in &block.txs {
            let mut log_runs = Vec::new();
            for event in tx.events.iter().filter(|e| e.kind == TX_LOG) {
                let parsed: TxLogEvent =
                    parse_typed(event).ok_or_else(|| {
                        let at = (block.height, tx.index);
                        Error::Source(format!(
                            "malformed {TX_LOG} at (height, tx) {at:?}"
                        ))
                    })?;
                log_runs.push((logs.len() as u32, parsed.logs.len() as u32));
                logs.extend(parsed.logs);
            }
            tx_receipts(
                block,
                tx,
                chain_id,
                gas_before,
                &log_runs,
                &mut receipts,
            );
            gas_before = gas_before.wrapping_add(tx.gas_used as u64);
        }
        Ok(Self {
            bloom: block_bloom(&block.block_events),
            logs,
            receipts,
        })
    }
}

/// Hashes of the transactions that have a receipt in this block. Unlike
/// [`EvmBlock::derive`] it works if the log events do not parse. A transaction
/// that Go cannot decode or did not index has no receipt there either.
pub fn receipt_hashes(block: &BlockRecord) -> Vec<Hash> {
    let mut receipts = Vec::new();
    for tx in &block.txs {
        tx_receipts(
            block,
            tx,
            eth_chain_id(&block.chain_id),
            0,
            &[],
            &mut receipts,
        );
    }
    receipts.iter().map(|r| r.tx_hash).collect()
}

/// Appends the receipts of one Cosmos transaction. It appends none when Go's
/// indexer skips the transaction.
fn tx_receipts(
    block: &BlockRecord,
    tx: &TxRecord,
    chain_id: u64,
    gas_before: u64,
    log_runs: &[(u32, u32)],
    receipts: &mut Vec<Receipt>,
) {
    // A failed transaction counts only if it failed after paying its fee.
    let included = tx.code == 0
        || tx
            .log
            .contains("out of gas in location: block gas meter; gasWanted:")
        || tx.log.contains("failed to commit stateDB");
    if !included {
        return;
    }
    let Some(msgs) = decode(&tx.bytes) else {
        return;
    };
    let Some(outcomes) = outcomes(&tx.events) else {
        return;
    };
    let mut gas_in_tx = 0u64;
    for (i, msg) in msgs.iter().enumerate() {
        let (gas_used, failed) = if tx.code != 0 {
            // The ante handler charged the whole limit.
            (msg.gas, true)
        } else {
            match outcomes.get(i) {
                Some(o) => (o.gas_used, o.failed),
                None => continue,
            }
        };
        gas_in_tx = gas_in_tx.wrapping_add(gas_used);
        let from = msg.sender(chain_id);
        let (first_log, log_count) =
            log_runs.get(i).copied().unwrap_or_default();
        receipts.push(Receipt {
            tx_hash: msg.hash,
            block_number: block.height,
            block_hash: block.hash,
            index: receipts.len() as u32,
            tx_index: tx.index,
            msg_index: i as u32,
            kind: msg.type_id(),
            failed,
            gas_used,
            cumulative_gas_used: gas_before.wrapping_add(gas_in_tx),
            from,
            to: msg.to,
            created: from.and_then(|from| msg.created_address(&from)),
            first_log,
            log_count,
        });
    }
}

#[derive(Default)]
struct Outcome {
    gas_used: u64,
    failed: bool,
}

/// What the events say about each Ethereum message, in message order. `None`
/// means Go fails to parse them.
fn outcomes(events: &[Event]) -> Option<Vec<Outcome>> {
    let mut out: Vec<Outcome> = Vec::new();
    let mut by_hash = HashMap::<Hash, usize>::new();
    for event in events {
        match event.kind.as_str() {
            PENDING_TX => {
                let mut hash = [0; 32];
                let mut index = None;
                for a in &event.attributes {
                    match a.key.as_str() {
                        "eth_hash" => hash = hex_to(&a.value),
                        "index" => index = Some(a.value.parse::<i32>().ok()?),
                        _ => {}
                    }
                }
                index.filter(|i| *i != -1)?;
                by_hash.insert(hash, out.len());
                out.push(Outcome::default());
            }
            ETHEREUM_TX => {
                let e: EthereumTxEvent = parse_typed(event)?;
                e.index
                    .parse::<u32>()
                    .ok()
                    .filter(|i| *i <= i32::MAX as u32)?;
                let at = *by_hash.get(&hex_to(&e.eth_hash))?;
                out[at] = Outcome {
                    gas_used: e.gas_used.parse().ok()?,
                    failed: !e.vm_error.is_empty(),
                };
            }
            _ => {}
        }
    }
    Some(out)
}

fn block_bloom(events: &[Event]) -> Bloom {
    for event in events.iter().filter(|e| e.kind == BLOCK_BLOOM) {
        // Block events end with a plain-text phase marker, which is not JSON.
        let mut event = event.clone();
        if event.attributes.last().is_some_and(|a| {
            a.key == "mode" && !a.index && a.value == "EndBlock"
        }) {
            event.attributes.pop();
        }
        if let Some(e) = parse_typed::<BlockBloomEvent>(&event) {
            return Bloom(hex_to(&e.bloom));
        }
    }
    Bloom::default()
}

/// Reads a typed event: every attribute value is the JSON of one field.
fn parse_typed<T: DeserializeOwned>(event: &Event) -> Option<T> {
    let mut fields = Map::new();
    for a in &event.attributes {
        fields.insert(a.key.clone(), serde_json::from_str(&a.value).ok()?);
    }
    serde_json::from_value(Value::Object(fields)).ok()
}

/// Protobuf JSON writes a default value as null or leaves the field out.
fn or_default<'de, D: Deserializer<'de>, T: Deserialize<'de> + Default>(
    d: D,
) -> std::result::Result<T, D::Error> {
    Ok(Option::deserialize(d)?.unwrap_or_default())
}

#[derive(Deserialize)]
struct BlockBloomEvent {
    #[serde(default, deserialize_with = "or_default")]
    bloom: String,
}

#[derive(Deserialize)]
struct EthereumTxEvent {
    #[serde(default, deserialize_with = "or_default", alias = "ethHash")]
    eth_hash: String,
    #[serde(default, deserialize_with = "or_default")]
    index: String,
    #[serde(default, deserialize_with = "or_default", alias = "gasUsed")]
    gas_used: String,
    #[serde(default, deserialize_with = "or_default", alias = "vmError")]
    vm_error: String,
}

#[derive(Deserialize)]
struct TxLogEvent {
    #[serde(default, deserialize_with = "logs")]
    logs: Vec<Log>,
}

#[derive(Deserialize)]
struct LogJson {
    #[serde(default, deserialize_with = "or_default")]
    address: String,
    #[serde(default, deserialize_with = "or_default")]
    topics: Vec<String>,
    #[serde(default, deserialize_with = "or_default")]
    data: String,
    #[serde(default, deserialize_with = "uint", alias = "blockNumber")]
    block_number: u64,
    #[serde(default, deserialize_with = "or_default", alias = "txHash")]
    tx_hash: String,
    #[serde(default, deserialize_with = "uint", alias = "txIndex")]
    tx_index: u64,
    #[serde(default, deserialize_with = "or_default", alias = "blockHash")]
    block_hash: String,
    #[serde(default, deserialize_with = "uint")]
    index: u64,
    #[serde(default, deserialize_with = "or_default")]
    removed: bool,
}

/// Protobuf JSON quotes 64-bit integers.
fn uint<'de, D: Deserializer<'de>>(d: D) -> std::result::Result<u64, D::Error> {
    let bad = || serde::de::Error::custom("not an unsigned integer");
    match Value::deserialize(d)? {
        Value::Null => Ok(0),
        Value::Number(n) => n.as_u64().ok_or_else(bad),
        Value::String(s) => s.parse().map_err(|_| bad()),
        _ => Err(bad()),
    }
}

fn logs<'de, D: Deserializer<'de>>(
    d: D,
) -> std::result::Result<Vec<Log>, D::Error> {
    let raw: Vec<LogJson> = or_default(d)?;
    raw.into_iter()
        .map(|l| {
            Ok(Log {
                address: hex_to(&l.address),
                topics: l.topics.iter().map(|t| hex_to(t)).collect(),
                data: base64::engine::general_purpose::STANDARD
                    .decode(&l.data)
                    .map_err(serde::de::Error::custom)?,
                block_number: l.block_number,
                tx_hash: hex_to(&l.tx_hash),
                tx_index: l.tx_index,
                block_hash: hex_to(&l.block_hash),
                index: l.index,
                removed: l.removed,
            })
        })
        .collect()
}
