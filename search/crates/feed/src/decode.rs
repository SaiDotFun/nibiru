//! JSON responses of CometBFT 0.34 to 0.38 into one `BlockRecord` shape.

use crate::hash::{data_hash, results_hash, sha256, Hash};
use base64::{engine::general_purpose::STANDARD, Engine};
use nibiru_search_types::{
    Attribute, BlockRecord, Error, Event, Result, TxRecord,
};
use serde::{Deserialize, Deserializer};
use time::{format_description::well_known::Rfc3339, OffsetDateTime};

/// The parts of a header that prove the block before it.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Header {
    pub chain_id: String,
    pub height: u64,
    pub hash: Hash,
    pub parent_hash: Hash,
    pub time_unix_nanos: i64,
    /// State after the parent block.
    pub app_hash: Vec<u8>,
    /// Results of the parent block.
    pub last_results_hash: Vec<u8>,
    data_hash: Vec<u8>,
}

/// A block whose successor has not been checked yet.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Block {
    pub header: Header,
    pub txs: Vec<TxRecord>,
    pub block_events: Vec<Event>,
    /// State after this block. Absent for blocks stored by CometBFT 0.37 and
    /// older.
    pub app_hash: Option<Vec<u8>>,
}

impl Block {
    /// Accepts the block once `next` commits to its hash, its results and,
    /// where the node reports it, its app hash.
    pub fn link(self, next: &Header) -> Result<BlockRecord> {
        let height = self.header.height;
        if next.height != height + 1 || next.parent_hash != self.header.hash {
            return Err(Error::Conflict(height));
        }
        if next.last_results_hash != results_hash(&self.txs) {
            return Err(source(height, "results do not match the next header"));
        }
        if self.app_hash.is_some_and(|hash| hash != next.app_hash) {
            return Err(source(
                height,
                "app hash does not match the next header",
            ));
        }
        Ok(BlockRecord {
            chain_id: self.header.chain_id,
            height,
            time_unix_nanos: self.header.time_unix_nanos,
            hash: self.header.hash,
            parent_hash: self.header.parent_hash,
            txs: self.txs,
            block_events: self.block_events,
        })
    }
}

pub fn source(height: u64, what: impl std::fmt::Display) -> Error {
    Error::Source(format!("block {height}: {what}"))
}

// The wire types below name only the fields we read.

#[derive(Deserialize)]
pub struct BlockResponse {
    block_id: BlockId,
    /// Null when the node does not have the block.
    pub block: Option<RawBlock>,
}

#[derive(Default, Deserialize)]
struct BlockId {
    #[serde(default)]
    hash: String,
}

#[derive(Deserialize)]
pub struct RawBlock {
    header: RawHeader,
    data: RawData,
}

#[derive(Deserialize)]
struct RawHeader {
    chain_id: String,
    #[serde(deserialize_with = "int")]
    height: i64,
    time: String,
    #[serde(default)]
    last_block_id: BlockId,
    data_hash: String,
    app_hash: String,
    last_results_hash: String,
}

#[derive(Deserialize)]
struct RawData {
    #[serde(default)]
    txs: Option<Vec<String>>,
}

#[derive(Deserialize)]
pub struct ResultsResponse {
    #[serde(deserialize_with = "int")]
    height: i64,
    #[serde(flatten)]
    results: RawResults,
}

/// `/block_results` and the WebSocket use different names for the same lists.
#[derive(Default, Deserialize)]
#[serde(default)]
struct RawResults {
    #[serde(alias = "txs_results")]
    tx_results: Option<Vec<RawTxResult>>,
    #[serde(alias = "finalize_block_events")]
    events: Option<Vec<RawEvent>>,
    // CometBFT 0.37 and older report the two phases separately.
    begin_block_events: Option<Vec<RawEvent>>,
    end_block_events: Option<Vec<RawEvent>>,
    app_hash: Option<String>,
}

#[derive(Deserialize)]
#[serde(default)]
#[derive(Default)]
struct RawTxResult {
    code: u32,
    data: Option<String>,
    log: String,
    info: String,
    #[serde(alias = "gasWanted", deserialize_with = "int")]
    gas_wanted: i64,
    #[serde(alias = "gasUsed", deserialize_with = "int")]
    gas_used: i64,
    events: Option<Vec<RawEvent>>,
    codespace: String,
}

#[derive(Deserialize)]
struct RawEvent {
    #[serde(rename = "type", default)]
    kind: String,
    #[serde(default)]
    attributes: Option<Vec<RawAttribute>>,
}

#[derive(Deserialize)]
struct RawAttribute {
    #[serde(default)]
    key: Option<String>,
    #[serde(default)]
    value: Option<String>,
    #[serde(default)]
    index: bool,
}

/// `data` of a `NewBlock` event.
#[derive(Deserialize)]
pub struct NewBlock {
    value: NewBlockValue,
}

#[derive(Deserialize)]
struct NewBlockValue {
    block: RawBlock,
    #[serde(default)]
    block_id: Option<BlockId>,
    #[serde(default)]
    result_finalize_block: Option<RawResults>,
}

/// CometBFT writes 64-bit integers as strings, except in a few old responses.
fn int<'de, D: Deserializer<'de>>(d: D) -> std::result::Result<i64, D::Error> {
    #[derive(Deserialize)]
    #[serde(untagged)]
    enum Either {
        Number(i64),
        Text(String),
    }
    match Either::deserialize(d)? {
        Either::Number(n) => Ok(n),
        Either::Text(s) => s.parse().map_err(serde::de::Error::custom),
    }
}

impl NewBlock {
    pub fn height(&self) -> u64 {
        self.value.block.header.height.max(0) as u64
    }

    /// `None` for nodes older than 0.38, whose event has no transaction
    /// results.
    pub fn decode(self) -> Result<Option<Block>> {
        let (Some(id), Some(results)) =
            (self.value.block_id, self.value.result_finalize_block)
        else {
            return Ok(None);
        };
        // Nodes that send this event always send plain attribute strings.
        decode(id, self.value.block, results, false).map(Some)
    }
}

pub fn decode_header(response: BlockResponse, height: u64) -> Result<Header> {
    let block = response
        .block
        .ok_or_else(|| source(height, "missing on the node"))?;
    header(response.block_id, block.header, Some(height))
}

/// Joins `/block` and `/block_results`. `base64_events` is set for CometBFT
/// 0.34, which sends attribute keys and values as base64.
pub fn decode_block(
    response: BlockResponse,
    results: ResultsResponse,
    height: u64,
    base64_events: bool,
) -> Result<Block> {
    let block = response
        .block
        .ok_or_else(|| source(height, "missing on the node"))?;
    if block.header.height != height as i64 || results.height != height as i64 {
        return Err(source(height, "node answered for another height"));
    }
    decode(response.block_id, block, results.results, base64_events)
}

fn decode(
    id: BlockId,
    block: RawBlock,
    raw: RawResults,
    base64_events: bool,
) -> Result<Block> {
    let header = header(id, block.header, None)?;
    let height = header.height;
    let bodies = block.data.txs.unwrap_or_default();
    let results = raw.tx_results.unwrap_or_default();
    if bodies.len() != results.len() {
        return Err(source(
            height,
            format!(
                "{} transactions but {} results",
                bodies.len(),
                results.len()
            ),
        ));
    }
    let txs = bodies
        .into_iter()
        .zip(results)
        .enumerate()
        .map(|(index, (body, result))| {
            let bytes = base64(height, &body)?;
            Ok(TxRecord {
                index: index as u32,
                hash: sha256(&bytes),
                bytes,
                code: result.code,
                codespace: result.codespace,
                data: base64(
                    height,
                    result.data.as_deref().unwrap_or_default(),
                )?,
                log: result.log,
                info: result.info,
                gas_wanted: result.gas_wanted,
                gas_used: result.gas_used,
                events: events(height, result.events, base64_events, None)?,
            })
        })
        .collect::<Result<Vec<_>>>()?;
    if header.data_hash != data_hash(&txs) {
        return Err(source(height, "transactions do not match the header"));
    }
    let mut block_events = events(height, raw.events, base64_events, None)?;
    for (list, mode) in [
        (raw.begin_block_events, "BeginBlock"),
        (raw.end_block_events, "EndBlock"),
    ] {
        block_events.extend(events(height, list, base64_events, Some(mode))?);
    }
    let app_hash = match raw.app_hash {
        Some(hash) if !hash.is_empty() => Some(base64(height, &hash)?),
        _ => None,
    };
    Ok(Block {
        header,
        txs,
        block_events,
        app_hash,
    })
}

fn header(id: BlockId, raw: RawHeader, expected: Option<u64>) -> Result<Header> {
    let height =
        u64::try_from(raw.height).map_err(|_| source(0, "negative height"))?;
    if expected.is_some_and(|expected| expected != height) {
        return Err(source(height, "node answered for another height"));
    }
    let bytes = |text: &str| hex::decode(text).map_err(|e| source(height, e));
    let hash = |text: &str| -> Result<Hash> {
        bytes(text)?
            .try_into()
            .map_err(|_| source(height, "block hash is not 32 bytes"))
    };
    let time = OffsetDateTime::parse(&raw.time, &Rfc3339)
        .map_err(|e| source(height, e))?;
    Ok(Header {
        height,
        hash: hash(&id.hash)?,
        // The first block has no parent.
        parent_hash: match raw.last_block_id.hash.as_str() {
            "" => [0; 32],
            text => hash(text)?,
        },
        time_unix_nanos: i64::try_from(time.unix_timestamp_nanos())
            .map_err(|e| source(height, e))?,
        app_hash: bytes(&raw.app_hash)?,
        last_results_hash: bytes(&raw.last_results_hash)?,
        data_hash: bytes(&raw.data_hash)?,
        chain_id: raw.chain_id,
    })
}

/// `mode` is the attribute that newer nodes add when they convert old block
/// events, so the same block gives the same record from either node.
fn events(
    height: u64,
    raw: Option<Vec<RawEvent>>,
    base64_events: bool,
    mode: Option<&str>,
) -> Result<Vec<Event>> {
    let text = |value: Option<String>| -> Result<String> {
        let value = value.unwrap_or_default();
        if !base64_events {
            return Ok(value);
        }
        // Go's JSON encoder also replaces invalid UTF-8.
        Ok(String::from_utf8_lossy(&base64(height, &value)?).into_owned())
    };
    raw.unwrap_or_default()
        .into_iter()
        .map(|event| {
            let mut attributes = event
                .attributes
                .unwrap_or_default()
                .into_iter()
                .map(|a| {
                    Ok(Attribute {
                        key: text(a.key)?,
                        value: text(a.value)?,
                        index: a.index,
                    })
                })
                .collect::<Result<Vec<_>>>()?;
            attributes.extend(mode.map(|mode| Attribute {
                key: "mode".into(),
                value: mode.into(),
                index: false,
            }));
            Ok(Event {
                kind: event.kind,
                attributes,
            })
        })
        .collect()
}

fn base64(height: u64, text: &str) -> Result<Vec<u8>> {
    STANDARD.decode(text).map_err(|e| source(height, e))
}
