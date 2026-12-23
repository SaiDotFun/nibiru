//! The `debug` namespace: traces, which the node runs, and raw encodings.

use alloy_consensus::proofs::ordered_trie_root_encoded;
use alloy_consensus::Header;
use alloy_primitives::{Address, Bloom, Bytes, B256, U256};
use alloy_rlp::Encodable;
use nibiru_std::proto::eth::evm as pb;
use prost::Message as _;
use serde::Deserialize;
use serde_json::value::RawValue;
use serde_json::{json, Value};

use crate::api::{raw, tx_not_found, EthApi, EvmView, FoundBlock};
use crate::error::{failed, method_not_found, within, Result};
use crate::params::{self as p, BlockRef, BlockTag, Params};
use crate::rlp;
use crate::tx::{self, CallArgs};

/// The Go node lists these but does not run them either.
const DISABLED: [&str; 11] = [
    "debug_getRawBlock",
    "debug_getRawHeader",
    "debug_getRawReceipts",
    "debug_getRawTransaction",
    "debug_printBlock",
    "debug_standardTraceBadBlockToFile",
    "debug_standardTraceBlockToFile",
    "debug_traceBadBlock",
    "debug_traceBlock",
    "debug_traceBlockFromFile",
    "debug_traceChain",
];

#[derive(Default, Deserialize)]
#[serde(rename_all = "camelCase", default)]
struct TraceConfig {
    tracer: String,
    timeout: String,
    reexec: u64,
    disable_stack: bool,
    disable_storage: bool,
    debug: bool,
    limit: i32,
    enable_memory: bool,
    enable_return_data: bool,
    tracer_config: Option<TracerConfig>,
}

#[derive(Default, Deserialize)]
#[serde(rename_all = "camelCase", default)]
struct TracerConfig {
    only_top_call: bool,
}

impl From<TraceConfig> for pb::TraceConfig {
    fn from(c: TraceConfig) -> Self {
        Self {
            tracer: c.tracer,
            timeout: c.timeout,
            reexec: c.reexec,
            disable_stack: c.disable_stack,
            disable_storage: c.disable_storage,
            debug: c.debug,
            limit: c.limit,
            enable_memory: c.enable_memory,
            enable_return_data: c.enable_return_data,
            tracer_config: c.tracer_config.map(|t| pb::TracerConfig {
                only_top_call: t.only_top_call,
            }),
        }
    }
}

impl EthApi {
    pub(crate) async fn debug(
        &self,
        method: &str,
        params: &Value,
    ) -> Result<Box<RawValue>> {
        let args = |max| Params::new(params, max);
        let config = |a: &Params, i| -> Result<Option<pb::TraceConfig>> {
            let config = a.optional(i, p::json::<TraceConfig>)?;
            Ok(config.map(Into::into))
        };
        match method {
            "debug_traceTransaction" => {
                let a = args(2)?;
                let hash = a.required(0, p::hash)?;
                self.trace_tx(hash, config(&a, 1)?).await
            }
            "debug_traceBlockByNumber" => {
                let a = args(2)?;
                let tag = a.required(0, p::block_tag)?;
                if tag == BlockTag::Number(0) {
                    return Err(failed("genesis is not traceable"));
                }
                self.trace_block(BlockRef::Tag(tag), config(&a, 1)?).await
            }
            "debug_traceBlockByHash" => {
                let a = args(2)?;
                let hash = a.required(0, p::hash)?;
                self.trace_block(BlockRef::Hash(hash), config(&a, 1)?).await
            }
            "debug_traceCall" => {
                let a = args(3)?;
                let call = a.required(0, p::json::<CallArgs>)?;
                let at = a.required(1, p::block_ref)?;
                self.trace_call(&call, at, config(&a, 2)?).await
            }
            "debug_getHeaderRlp" => {
                let height = args(1)?.required(0, p::block_number)?;
                let view = self.view_at(height).await?;
                raw(&json!(Bytes::from(alloy_rlp::encode(header(&view)))))
            }
            "debug_getBlockRlp" => {
                let height = args(1)?.required(0, p::block_number)?;
                let view = self.view_at(height).await?;
                let rlp = self.work(move || block_rlp(&view)).await??;
                raw(&json!(Bytes::from(rlp)))
            }
            "debug_getBadBlocks" => {
                args(0)?;
                raw(&json!([]))
            }
            "debug_intermediateRoots" => {
                args(2)?;
                raw(&Value::Null)
            }
            _ if DISABLED.contains(&method) => Err(failed(format!(
                "method {method:?} is intentionally disabled or not \
                     implemented"
            ))),
            _ => Err(method_not_found(method)),
        }
    }

    async fn view_at(&self, height: u64) -> Result<EvmView> {
        self.view(BlockRef::Tag(BlockTag::Number(height))).await
    }

    async fn trace_tx(
        &self,
        hash: B256,
        trace_config: Option<pb::TraceConfig>,
    ) -> Result<Box<RawValue>> {
        let (view, index) = self
            .find(hash)
            .await?
            .ok_or_else(|| failed(tx_not_found(hash)))?;
        let target = &view.evm.receipts[index];
        // The node replays these first. They include transactions that failed
        // before execution, which have no receipt.
        let place = (target.tx_index as usize, target.msg_index as usize);
        let mut before = Vec::new();
        let mut msg = None;
        for (at, m) in eth_messages(&view.block) {
            match at.cmp(&place) {
                std::cmp::Ordering::Less => before.push(m),
                std::cmp::Ordering::Equal => msg = Some(m),
                std::cmp::Ordering::Greater => break,
            }
        }
        let request = pb::QueryTraceTxRequest {
            msg,
            predecessors: before,
            ..self.trace_request(&view.block, trace_config).await?
        };
        let height = view.height().saturating_sub(1).max(1);
        let r: pb::QueryTraceTxResponse =
            self.evm("TraceTx", &request, Some(height)).await?;
        self.work(move || trace_json(r.data)).await?
    }

    async fn trace_call(
        &self,
        args: &CallArgs,
        at: BlockRef,
        trace_config: Option<pb::TraceConfig>,
    ) -> Result<Box<RawValue>> {
        let block = self.block(at).await?;
        let from = args.from.map_or_else(String::new, |a| a.to_string());
        let request = pb::QueryTraceTxRequest {
            msg: Some(pb::MsgEthereumTx {
                from,
                ..tx::message(&args.unsigned())
            }),
            ..self.trace_request(&block, trace_config).await?
        };
        let height = match at {
            BlockRef::Hash(_) => Some(block.header.height as u64),
            BlockRef::Tag(tag) => tag.height(),
        };
        let r: pb::QueryTraceTxResponse =
            self.evm("TraceCall", &request, height).await?;
        self.work(move || trace_json(r.data)).await?
    }

    async fn trace_block(
        &self,
        at: BlockRef,
        trace_config: Option<pb::TraceConfig>,
    ) -> Result<Box<RawValue>> {
        let block = self.block(at).await?;
        if block.txs.is_empty() {
            return raw(&json!([]));
        }
        let t = self.trace_request(&block, trace_config).await?;
        let request = pb::QueryTraceBlockRequest {
            txs: eth_messages(&block).map(|(_, m)| m).collect(),
            trace_config: t.trace_config,
            block_number: t.block_number,
            block_hash: t.block_hash,
            block_time: t.block_time,
            proposer_address: t.proposer_address,
            chain_id: t.chain_id,
            block_max_gas: t.block_max_gas,
        };
        let height = (block.header.height as u64).saturating_sub(1).max(1);
        let r: pb::QueryTraceBlockResponse =
            self.evm("TraceBlock", &request, Some(height)).await?;
        self.work(move || trace_json(r.data)).await?
    }

    /// The part of a trace request that describes the block.
    async fn trace_request(
        &self,
        block: &FoundBlock,
        trace_config: Option<pb::TraceConfig>,
    ) -> Result<pb::QueryTraceTxRequest> {
        let h = &block.header;
        Ok(pb::QueryTraceTxRequest {
            trace_config,
            block_number: h.height,
            block_hash: alloy_primitives::hex::encode(block.hash),
            block_time: Some(h.time.into()),
            proposer_address: h.proposer_address.clone(),
            chain_id: self.chain_id as i64,
            block_max_gas: self.max_gas(h.height).await?,
            ..Default::default()
        })
    }
}

/// Every Ethereum message of a block with its transaction and message index.
fn eth_messages(
    block: &FoundBlock,
) -> impl Iterator<Item = ((usize, usize), pb::MsgEthereumTx)> + '_ {
    block.txs.iter().enumerate().flat_map(|(t, bytes)| {
        let messages =
            nibiru_node_tx::decode(bytes).map_or(vec![], |tx| tx.messages);
        messages
            .into_iter()
            .enumerate()
            .filter(|(_, m)| m.type_url == tx::MSG_ETHEREUM_TX)
            .filter_map(move |(i, m)| {
                let msg = pb::MsgEthereumTx::decode(&m.value[..]).ok()?;
                Some(((t, i), msg))
            })
    })
}

/// Passes the trace on as the node wrote it. It may be large and nested deep.
fn trace_json(data: impl Into<Vec<u8>>) -> Result<Box<RawValue>> {
    String::from_utf8(data.into())
        .map_err(failed)
        .and_then(|text| RawValue::from_string(text).map_err(failed))
        .map_err(|e| within(e, "cannot read the trace"))
}

/// The Ethereum header that Go builds from a consensus header.
fn header(view: &EvmView) -> Header {
    let h = &view.block.header;
    Header {
        parent_hash: B256::left_padding_from(&h.last_block_id.hash),
        beneficiary: Address::left_padding_from(&h.proposer_address),
        state_root: B256::left_padding_from(&h.app_hash),
        logs_bloom: Bloom(view.evm.bloom.0.into()),
        difficulty: U256::ZERO,
        number: view.height(),
        timestamp: h.time.seconds() as u64,
        base_fee_per_gas: Some(0),
        ..Default::default()
    }
}

fn block_rlp(view: &EvmView) -> Result<Vec<u8>> {
    let encoded: Vec<Vec<u8>> = view.txs()?.iter().map(rlp::encode).collect();
    let header = Header {
        transactions_root: ordered_trie_root_encoded(&encoded),
        withdrawals_root: Some(alloy_consensus::EMPTY_ROOT_HASH),
        ..header(view)
    };
    let mut txs = Vec::new();
    for tx in &encoded {
        match tx.first() {
            // A legacy transaction is a list already. The others are strings.
            Some(0xc0..) => txs.extend_from_slice(tx),
            _ => tx[..].encode(&mut txs),
        }
    }
    let mut body = Vec::new();
    header.encode(&mut body);
    body.extend(rlp::list(&txs));
    body.extend(rlp::list(&[])); // uncles
    body.extend(rlp::list(&[])); // withdrawals
    Ok(rlp::list(&body))
}
