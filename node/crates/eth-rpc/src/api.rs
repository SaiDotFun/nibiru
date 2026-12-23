//! The methods of the `eth`, `net`, `web3` and `txpool` namespaces.
//!
//! Left out on purpose: `eth_getProof`, because the flat store has no Merkle
//! proofs, and `eth_accounts` always answers an empty list, because a node
//! holds no user keys.

use std::sync::Arc;
use std::time::Duration;

use alloy_primitives::{keccak256, Address, Bytes, B256, U256};
use futures::{stream, StreamExt, TryStreamExt};
use nibiru_bft_state::CommittedBlock;
use nibiru_bft_types::proto::abci;
use nibiru_bft_types::Header;
use nibiru_node_rpc::jsonrpc::encode;
use nibiru_node_rpc::ChainBackend;
use nibiru_node_tx::EthTx;
use nibiru_search_evm::{
    eth_chain_id, rpc as eth_json, Bloom, EvmBlock, Filter, Log, Receipt,
};
use nibiru_search_types::{Attribute, BlockRecord, Event, TxRecord};
use nibiru_std::proto::eth::evm as pb;
use nibiru_std::proto::nibiru::sudo;
use prost::Message;
use serde_json::value::RawValue;
use serde_json::{json, Value};
use tokio::sync::{broadcast, Semaphore};

use crate::error::{
    failed, invalid_params, method_not_found, overloaded, within, Result,
    RpcError,
};
use crate::filters::Filters;
use crate::params::{self as p, BlockRef, BlockTag, Blocks, Params};
use crate::revert::revert_message;
use crate::rlp;
use crate::tx::{self, hex_u64, CallArgs};

/// Requests one call makes at a time when it reads many blocks.
pub(crate) const READ_AHEAD: usize = 8;
/// Reported when consensus sets no block gas limit. Larger numbers break
/// JavaScript tools.
const NO_GAS_LIMIT: u64 = u32::MAX as u64;
/// Waiting transactions that a call looks at. Go looks at 30, so its pending
/// nonce is too low for a sender with more. A Go node returns no more than 100.
const MEMPOOL: usize = 100;
const EMPTY_TRIE: B256 = alloy_consensus::constants::EMPTY_ROOT_HASH;
const EMPTY_UNCLES: B256 = alloy_consensus::constants::EMPTY_OMMER_ROOT_HASH;

/// Limits on single calls. The defaults are those of the Go node.
#[derive(Clone, Debug, PartialEq)]
pub struct Limits {
    /// The groups of methods to serve: eth, net, web3, txpool, debug.
    pub namespaces: Vec<String>,
    /// Most gas for `eth_call` and `eth_estimateGas`.
    pub gas: u64,
    pub call_time: Duration,
    /// Calls to the node at a time. The rest wait.
    pub reads: usize,
    pub filters: usize,
    /// Most blocks of one `eth_feeHistory`.
    pub fee_history: u64,
    /// Most logs in one answer.
    pub logs: usize,
    /// Largest distance between the first and last block of `eth_getLogs`.
    pub log_blocks: u64,
    pub allow_unprotected_txs: bool,
}

impl Default for Limits {
    fn default() -> Self {
        Self {
            namespaces: ["eth", "net", "web3"].map(String::from).to_vec(),
            gas: 25_000_000,
            call_time: Duration::from_secs(5),
            reads: 64,
            filters: 200,
            fee_history: 100,
            logs: 10_000,
            log_blocks: 10_000,
            allow_unprotected_txs: false,
        }
    }
}

pub struct EthApi {
    node: Arc<dyn ChainBackend>,
    reads: Arc<Semaphore>,
    /// Decoding and signature recovery at a time, one for each CPU.
    work: Arc<Semaphore>,
    pub(crate) limits: Limits,
    pub(crate) chain_id: u64,
    cosmos_chain_id: Arc<str>,
    pub(crate) filters: Filters,
}

/// A stored block, without its last commit and evidence.
#[derive(Clone, Debug)]
pub(crate) struct FoundBlock {
    pub hash: B256,
    pub header: Header,
    pub txs: Vec<nibiru_bft_types::Bytes>,
}

/// A block with the Ethereum receipts and logs derived from it.
pub(crate) struct EvmView {
    pub block: FoundBlock,
    pub evm: EvmBlock,
    pub gas_used: u64,
}

impl EvmView {
    pub fn hash(&self) -> B256 {
        self.block.hash
    }

    pub fn height(&self) -> u64 {
        self.block.header.height as u64
    }

    /// The Ethereum transactions, in receipt order.
    pub fn txs(&self) -> Result<Vec<EthTx>> {
        (0..self.evm.receipts.len()).map(|i| self.tx(i)).collect()
    }

    fn tx(&self, index: usize) -> Result<EthTx> {
        let r = &self.evm.receipts[index];
        self.block
            .txs
            .get(r.tx_index as usize)
            .and_then(|bytes| nibiru_node_tx::decode(bytes).ok())
            .and_then(|tx| tx::eth_tx(&tx, r.msg_index as usize))
            .ok_or_else(|| undecodable(r))
    }

    fn tx_json(&self, index: usize, chain_id: u64) -> Result<Value> {
        let r = &self.evm.receipts[index];
        self.block
            .txs
            .get(r.tx_index as usize)
            .and_then(|bytes| nibiru_search_evm::decode(bytes))
            .and_then(|txs| txs.into_iter().nth(r.msg_index as usize))
            .map(|tx| eth_json::transaction_json(&tx, chain_id, Some(r)))
            .ok_or_else(|| undecodable(r))
    }
}

fn undecodable(r: &Receipt) -> RpcError {
    failed(format!("failed to decode tx {}", B256::new(r.tx_hash)))
}

async fn read<T: Send + 'static>(
    node: &Arc<dyn ChainBackend>,
    reads: &Arc<Semaphore>,
    call: impl FnOnce(&dyn ChainBackend) -> nibiru_node_rpc::Result<T>
        + Send
        + 'static,
) -> Result<T> {
    let node = node.clone();
    blocking(reads, move || call(&*node)).await?.map_err(failed)
}

/// Runs `call` on a thread that may block, once `limit` has room.
async fn blocking<T: Send + 'static>(
    limit: &Arc<Semaphore>,
    call: impl FnOnce() -> T + Send + 'static,
) -> Result<T> {
    let permit = limit.clone().acquire_owned().await.map_err(failed)?;
    // The permit goes along, because a call goes on after its request is gone.
    let run = move || {
        let _permit = permit;
        call()
    };
    tokio::task::spawn_blocking(run)
        .await
        .map_err(|_| failed("internal error"))
}

/// JSON as Go writes it.
pub(crate) fn raw(value: &Value) -> Result<Box<RawValue>> {
    RawValue::from_string(encode(value)).map_err(failed)
}

impl EthApi {
    /// Asks the node for its chain, so it must be reachable.
    pub async fn new(
        node: Arc<dyn ChainBackend>,
        limits: Limits,
    ) -> Result<Self> {
        let reads = Arc::new(Semaphore::new(limits.reads));
        let status = read(&node, &reads, |n| n.status()).await?;
        let cosmos_chain_id: Arc<str> = status.node_info.network.into();
        let cpus = std::thread::available_parallelism().map_or(1, |n| n.get());
        Ok(Self {
            node,
            reads,
            work: Arc::new(Semaphore::new(cpus)),
            chain_id: eth_chain_id(&cosmos_chain_id),
            cosmos_chain_id,
            filters: Filters::new(limits.filters),
            limits,
        })
    }

    /// Runs a call to the node, which may block, on a thread for such calls.
    async fn read<T: Send + 'static>(
        &self,
        call: impl FnOnce(&dyn ChainBackend) -> nibiru_node_rpc::Result<T>
            + Send
            + 'static,
    ) -> Result<T> {
        read(&self.node, &self.reads, call).await
    }

    /// The same node with a limit of its own on reads, so that requests do
    /// not hold up new blocks.
    pub(crate) fn with_reads(&self, reads: Arc<Semaphore>) -> Self {
        Self {
            node: self.node.clone(),
            reads,
            work: self.work.clone(),
            limits: self.limits.clone(),
            chain_id: self.chain_id,
            cosmos_chain_id: self.cosmos_chain_id.clone(),
            filters: Filters::new(0),
        }
    }

    /// For work that keeps a CPU busy.
    pub(crate) async fn work<T: Send + 'static>(
        &self,
        call: impl FnOnce() -> T + Send + 'static,
    ) -> Result<T> {
        blocking(&self.work, call).await
    }

    /// Answers one call. `params` is that member of the request, or null.
    pub async fn call(
        &self,
        method: &str,
        params: &Value,
    ) -> Result<Box<RawValue>> {
        let namespace = method.split('_').next().unwrap_or_default();
        if !self.limits.namespaces.iter().any(|n| n == namespace) {
            return Err(method_not_found(method));
        }
        match namespace {
            "debug" => self.debug(method, params).await,
            _ => raw(&self.value(method, params).await?),
        }
    }

    async fn value(&self, method: &str, params: &Value) -> Result<Value> {
        let args = |max| Params::new(params, max);
        match method {
            "web3_clientVersion" => {
                args(0)?;
                Ok(json!(format!(
                    "Nibiru eth-rpc {}/rust",
                    env!("CARGO_PKG_VERSION")
                )))
            }
            "web3_sha3" => {
                let input = args(1)?.required(0, p::bytes)?;
                Ok(json!(keccak256(input)))
            }
            "net_version" => {
                args(0)?;
                Ok(json!(self.chain_id.to_string()))
            }
            "net_listening" => {
                args(0)?;
                let info = self.read(|n| n.net_info()).await;
                let info: Option<Value> =
                    info.ok().and_then(|i| serde_json::from_str(i.get()).ok());
                let on = info.and_then(|i| i["listening"].as_bool());
                Ok(json!(on.unwrap_or(false)))
            }
            "net_peerCount" => {
                args(0)?;
                Ok(json!(self.read(|n| n.peer_count()).await.unwrap_or(0)))
            }
            // Transactions wait in the consensus mempool, which has no
            // queues by sender.
            "txpool_content" | "txpool_inspect" => {
                args(0)?;
                Ok(json!({"pending": {}, "queued": {}}))
            }
            "txpool_status" => {
                args(0)?;
                Ok(json!({"pending": "0x0", "queued": "0x0"}))
            }
            "eth_chainId" => {
                args(0)?;
                Ok(json!(hex_u64(self.chain_id)))
            }
            "eth_protocolVersion" => {
                args(0)?;
                Ok(json!("0x41"))
            }
            "eth_accounts" => {
                args(0)?;
                Ok(json!([]))
            }
            // Wallets multiply these by the gas limit and refuse to send when
            // the balance is lower, which would block zero-gas transactions.
            // The chain still charges its real price.
            "eth_gasPrice" | "eth_maxPriorityFeePerGas" => {
                args(0)?;
                Ok(json!("0x0"))
            }
            "eth_blockNumber" => {
                args(0)?;
                Ok(json!(hex_u64(self.head().await?)))
            }
            "eth_syncing" => {
                args(0)?;
                if !self.read(|n| n.catching_up()).await? {
                    return Ok(json!(false));
                }
                let heights = self.read(|n| n.heights()).await?;
                Ok(json!({
                    "startingBlock": hex_u64(heights.base as u64),
                    "currentBlock": hex_u64(heights.latest as u64),
                }))
            }
            "eth_getBalance" => {
                let a = args(2)?;
                let address = a.required(0, p::address)?;
                self.balance(address, a.required(1, p::block_ref)?).await
            }
            "eth_getTransactionCount" => {
                let a = args(2)?;
                let address = a.required(0, p::address)?;
                self.nonce(address, a.required(1, p::block_ref)?).await
            }
            "eth_getCode" => {
                let a = args(2)?;
                let address = a.required(0, p::address)?;
                let height = self.height(a.required(1, p::block_ref)?).await?;
                let request = pb::QueryCodeRequest {
                    address: address.to_string(),
                };
                let r: pb::QueryCodeResponse =
                    self.evm("Code", &request, height).await?;
                Ok(json!(Bytes::from(r.code)))
            }
            "eth_getStorageAt" => {
                let a = args(3)?;
                let address = a.required(0, p::address)?;
                let key = a.required(1, p::text_owned)?;
                let height = self.height(a.required(2, p::block_ref)?).await?;
                let request = pb::QueryStorageRequest {
                    address: address.to_string(),
                    key,
                };
                let r: pb::QueryStorageResponse =
                    self.evm("Storage", &request, height).await?;
                Ok(json!(r.value))
            }
            "eth_call" => {
                let a = args(3)?;
                let call = a.required(0, p::json::<CallArgs>)?;
                let block = a.required(1, p::block_ref)?;
                if a.optional(2, |v| Ok(v.clone()))?
                    .is_some_and(|v| v != json!({}))
                {
                    return Err(invalid_params(
                        "state overrides are not supported",
                    ));
                }
                self.eth_call(&call, block).await
            }
            "eth_estimateGas" => {
                let a = args(2)?;
                let call = a.required(0, p::json::<CallArgs>)?;
                let block = a.optional(1, p::block_tag)?;
                let gas = self
                    .estimate_gas(&call, block.unwrap_or(BlockTag::Pending))
                    .await?;
                Ok(json!(hex_u64(gas)))
            }
            "eth_sendRawTransaction" => {
                self.send_raw(&args(1)?.required(0, p::bytes)?).await
            }
            "eth_fillTransaction" => {
                let call = args(1)?.required(0, p::json::<CallArgs>)?;
                self.fill(call).await
            }
            "eth_feeHistory" => self.fee_history(&args(3)?).await,
            "eth_getBlockByNumber" => {
                let a = args(2)?;
                let tag = a.required(0, p::block_tag)?;
                let full = a.required(1, p::json::<bool>)?;
                self.block_json(self.view(BlockRef::Tag(tag)).await?, full)
                    .await
            }
            "eth_getBlockByHash" => {
                let a = args(2)?;
                let hash = a.required(0, p::hash)?;
                let full = a.required(1, p::json::<bool>)?;
                self.block_json(self.view(BlockRef::Hash(hash)).await?, full)
                    .await
            }
            "eth_getBlockTransactionCountByNumber" => {
                let tag = args(1)?.required(0, p::block_tag)?;
                let view = self.view(BlockRef::Tag(tag)).await?;
                Ok(json!(hex_u64(view.evm.receipts.len() as u64)))
            }
            "eth_getBlockTransactionCountByHash" => {
                let hash = args(1)?.required(0, p::hash)?;
                let view = self.view(BlockRef::Hash(hash)).await?;
                Ok(json!(hex_u64(view.evm.receipts.len() as u64)))
            }
            "eth_getTransactionByBlockNumberAndIndex" => {
                let a = args(2)?;
                let tag = a.required(0, p::block_tag)?;
                let index = a.required(1, p::uint64)?;
                self.tx_at(BlockRef::Tag(tag), index).await
            }
            "eth_getTransactionByBlockHashAndIndex" => {
                let a = args(2)?;
                let hash = a.required(0, p::hash)?;
                let index = a.required(1, p::uint64)?;
                self.tx_at(BlockRef::Hash(hash), index).await
            }
            "eth_getTransactionByHash" => {
                self.tx_by_hash(args(1)?.required(0, p::hash)?).await
            }
            "eth_getTransactionReceipt" => {
                let hash = args(1)?.required(0, p::hash)?;
                Ok(match self.find(hash).await? {
                    None => Value::Null,
                    Some((view, i)) => {
                        let r = &view.evm.receipts[i];
                        eth_json::receipt_json(r, logs_of(&view.evm, i))
                    }
                })
            }
            "eth_getTransactionLogs" => {
                let hash = args(1)?.required(0, p::hash)?;
                let (view, i) = self.find(hash).await?.ok_or_else(|| {
                    failed(format!("tx not found: {}", tx_not_found(hash)))
                })?;
                if view.evm.receipts[i].failed {
                    return Err(failed(format!(
                        "eth tx did not succeed: txHash {hash}"
                    )));
                }
                Ok(logs_array(logs_of(&view.evm, i)))
            }
            "eth_getPendingTransactions" => {
                args(0)?;
                let txs = self.pending().await?;
                Ok(txs
                    .iter()
                    .map(|t| eth_json::transaction_json(t, self.chain_id, None))
                    .collect())
            }
            // Blocks are final, so none has an uncle.
            "eth_getUncleByBlockHashAndIndex"
            | "eth_getUncleByBlockNumberAndIndex" => {
                args(2)?;
                Ok(Value::Null)
            }
            "eth_getUncleCountByBlockHash"
            | "eth_getUncleCountByBlockNumber" => {
                args(1)?;
                Ok(json!("0x0"))
            }
            "eth_getLogs" => {
                let (blocks, filter) = args(1)?.required(0, p::log_query)?;
                Ok(logs_array(&self.logs(blocks, &filter).await?))
            }
            "eth_newFilter" => {
                let query = args(1)?.required(0, p::log_query)?;
                self.new_log_filter(query).await
            }
            "eth_newBlockFilter" => {
                args(0)?;
                self.new_block_filter().await
            }
            "eth_newPendingTransactionFilter" => {
                args(0)?;
                self.new_tx_filter().await
            }
            "eth_getFilterChanges" => {
                let id = args(1)?.required(0, p::text_owned)?;
                self.filter_changes(&id).await
            }
            "eth_getFilterLogs" => {
                let id = args(1)?.required(0, p::text_owned)?;
                self.filter_logs(&id).await
            }
            "eth_uninstallFilter" => {
                let id = args(1)?.required(0, p::text_owned)?;
                Ok(json!(self.filters.remove(&id)))
            }
            _ => Err(method_not_found(method)),
        }
    }

    pub(crate) async fn evm<T: Message + Default>(
        &self,
        name: &str,
        request: &impl Message,
        height: Option<u64>,
    ) -> Result<T> {
        let path = format!("/eth.evm.v1.Query/{name}");
        self.query(&path, request, height).await
    }

    async fn query<T: Message + Default>(
        &self,
        path: &str,
        request: &impl Message,
        height: Option<u64>,
    ) -> Result<T> {
        let answer = self.abci_query(path, request, height).await?;
        T::decode(answer.value).map_err(|e| {
            failed(format!("cannot read the answer of {path}: {e}"))
        })
    }

    async fn abci_query(
        &self,
        path: &str,
        request: &impl Message,
        height: Option<u64>,
    ) -> Result<abci::ResponseQuery> {
        let request = abci::RequestQuery {
            data: request.encode_to_vec().into(),
            path: path.into(),
            height: height.unwrap_or(0) as i64,
            prove: false,
        };
        let r = self.read(|n| n.query(request)).await?;
        match r.code {
            0 => Ok(r),
            _ => Err(query_error(&r)),
        }
    }

    /// The newest height whose state can be read. The block store may be one
    /// ahead of it.
    pub(crate) async fn head(&self) -> Result<u64> {
        let path = "/eth.evm.v1.Query/Params";
        let answer = self
            .abci_query(path, &pb::QueryParamsRequest {}, None)
            .await
            .map_err(|e| within(e, "BlockNumberError"))?;
        Ok(answer.height as u64)
    }

    /// The height to query, or `None` for the newest state.
    async fn height(&self, at: BlockRef) -> Result<Option<u64>> {
        match at {
            BlockRef::Tag(tag) => Ok(tag.height()),
            BlockRef::Hash(hash) => {
                Ok(Some(self.block_by_hash(hash).await?.header.height as u64))
            }
        }
    }

    async fn block_by_hash(&self, hash: B256) -> Result<FoundBlock> {
        let missing = || failed(format!("block not found: blockHash {hash}"));
        let height = self
            .read(move |n| n.height_of(&hash[..]))
            .await?
            .ok_or_else(missing)?;
        self.block_at(height as u64).await
    }

    pub(crate) async fn block_at(&self, height: u64) -> Result<FoundBlock> {
        let found = self.read(move |n| n.block(height as i64)).await?;
        let (id, block) = found.ok_or_else(|| {
            failed(format!("block not found: block number {height}"))
        })?;
        Ok(FoundBlock {
            hash: B256::try_from(&id.hash[..]).map_err(failed)?,
            header: block.header,
            txs: block.txs,
        })
    }

    pub(crate) async fn block(&self, at: BlockRef) -> Result<FoundBlock> {
        let height = match at {
            BlockRef::Hash(hash) => return self.block_by_hash(hash).await,
            BlockRef::Tag(tag) => match tag.height() {
                Some(height) => height,
                None => self.head().await?,
            },
        };
        self.block_at(height).await
    }

    async fn results(
        &self,
        height: u64,
    ) -> Result<Arc<abci::ResponseFinalizeBlock>> {
        self.read(move |n| n.results(height as i64))
            .await?
            .ok_or_else(|| {
                failed(format!("block result not found: block number {height}"))
            })
    }

    /// The block gas limit in force at `height`, -1 for no limit.
    pub(crate) async fn max_gas(&self, height: i64) -> Result<i64> {
        self.read(move |n| n.consensus_params(height))
            .await?
            .map(|p| p.block.max_gas)
            .ok_or_else(|| {
                failed(format!("no consensus params at height {height}"))
            })
    }

    pub(crate) async fn view(&self, at: BlockRef) -> Result<EvmView> {
        let block = self.block(at).await?;
        let results = self.results(block.header.height as u64).await?;
        self.derive(block, results).await
    }

    async fn derive(
        &self,
        block: FoundBlock,
        results: Arc<abci::ResponseFinalizeBlock>,
    ) -> Result<EvmView> {
        let chain_id = self.cosmos_chain_id.clone();
        self.work(move || derive(&chain_id, block, &results))
            .await?
    }

    pub(crate) fn subscribe(&self) -> broadcast::Receiver<Arc<CommittedBlock>> {
        self.node.subscribe()
    }

    pub(crate) async fn committed(&self, b: &CommittedBlock) -> Result<EvmView> {
        let block = FoundBlock {
            hash: B256::try_from(&b.id.hash[..]).map_err(failed)?,
            header: b.block.header.clone(),
            txs: b.block.txs.clone(),
        };
        self.derive(block, b.results.clone()).await
    }

    async fn block_json(&self, view: EvmView, full: bool) -> Result<Value> {
        let height = view.height() as i64;
        let (mut out, meta) = futures::join!(
            self.header_json(&view),
            self.read(move |n| n.meta(height))
        );
        let size = meta?.map_or(0, |m| m.block_size) as u64;
        let chain_id = self.chain_id;
        let txs = move || -> Result<Vec<Value>> {
            let receipts = view.evm.receipts.iter().enumerate();
            receipts
                .map(|(i, r)| match full {
                    true => view.tx_json(i, chain_id),
                    false => Ok(json!(B256::new(r.tx_hash))),
                })
                .collect()
        };
        let txs = self.work(txs).await??;
        out["size"] = json!(hex_u64(size));
        out["totalDifficulty"] = json!("0x0");
        out["uncles"] = json!([]);
        out["transactions"] = json!(txs);
        Ok(out)
    }

    /// The part of a block that `newHeads` reports too.
    pub(crate) async fn header_json(&self, view: &EvmView) -> Value {
        let h = &view.block.header;
        let height = view.height();
        let (miner, gas_limit) = futures::join!(
            self.miner(&h.proposer_address, height),
            self.gas_limit(height)
        );
        let root = match view.evm.receipts.len() {
            0 => EMPTY_TRIE,
            _ => B256::left_padding_from(&h.data_hash),
        };
        json!({
            "number": hex_u64(height),
            "hash": view.hash(),
            "parentHash": B256::left_padding_from(&h.last_block_id.hash),
            "nonce": "0x0000000000000000",
            "sha3Uncles": EMPTY_UNCLES,
            "logsBloom": Bytes::copy_from_slice(&view.evm.bloom.0),
            "stateRoot": Bytes::copy_from_slice(&h.app_hash),
            "miner": miner,
            "mixHash": B256::ZERO,
            "difficulty": "0x0",
            "extraData": "0x",
            "gasLimit": hex_u64(gas_limit),
            "gasUsed": hex_u64(view.gas_used),
            "timestamp": hex_u64(h.time.seconds() as u64),
            "transactionsRoot": root,
            "receiptsRoot": EMPTY_TRIE,
            "baseFeePerGas": "0x0",
        })
    }

    /// The account of the validator that proposed a block, or zero when the
    /// node cannot say, as for a pruned height.
    async fn miner(&self, proposer: &[u8], height: u64) -> Address {
        let account = async {
            let hrp = bech32::Hrp::parse("nibivalcons").ok()?;
            let request = pb::QueryValidatorAccountRequest {
                cons_address: bech32::encode::<bech32::Bech32>(hrp, proposer)
                    .ok()?,
            };
            let r: pb::QueryValidatorAccountResponse = self
                .evm("ValidatorAccount", &request, Some(height))
                .await
                .ok()?;
            let (_, bytes) = bech32::decode(&r.account_address).ok()?;
            Address::try_from(&bytes[..]).ok()
        };
        account.await.unwrap_or_default()
    }

    async fn gas_limit(&self, height: u64) -> u64 {
        match self.max_gas(height as i64).await {
            Ok(gas) => u64::try_from(gas).unwrap_or(NO_GAS_LIMIT),
            Err(_) => NO_GAS_LIMIT,
        }
    }

    async fn balance(&self, address: Address, at: BlockRef) -> Result<Value> {
        let height = self.height(at).await?;
        let request = pb::QueryBalanceRequest {
            address: address.to_string(),
        };
        let r: pb::QueryBalanceResponse =
            self.evm("Balance", &request, height).await?;
        let wei: U256 = r.balance_wei.parse().map_err(|_| {
            failed(format!("invalid balance: {}", r.balance_wei))
        })?;
        Ok(json!(wei))
    }

    async fn nonce(&self, address: Address, at: BlockRef) -> Result<Value> {
        let height = self.height(at).await?;
        if let Some(height) = height {
            let head = self.head().await?;
            if height > head {
                return Err(failed(format!(
                    "cannot query with height in the future (current: {head}, \
                     queried: {height}); please provide a valid height: \
                     invalid height"
                )));
            }
        }
        let pending = at == BlockRef::Tag(BlockTag::Pending);
        let nonce = self.account_nonce(address, height, pending).await?;
        Ok(json!(hex_u64(nonce)))
    }

    /// With `pending`, transactions of this sender in the mempool count too.
    async fn account_nonce(
        &self,
        address: Address,
        height: Option<u64>,
        pending: bool,
    ) -> Result<u64> {
        let request = pb::QueryEthAccountRequest {
            address: address.to_string(),
        };
        let account: pb::QueryEthAccountResponse =
            self.evm("EthAccount", &request, height).await?;
        if !pending {
            return Ok(account.nonce);
        }
        let chain_id = self.chain_id;
        let waiting = self.pending().await?;
        let own = move || {
            let own = waiting
                .iter()
                .filter(|t| t.sender(chain_id) == Some(address.0 .0));
            own.count()
        };
        Ok(account.nonce + self.work(own).await? as u64)
    }

    /// Ethereum transactions among the first of the mempool.
    async fn pending(&self) -> Result<Vec<nibiru_search_evm::EthTx>> {
        let mempool = self.read(|n| n.mempool(MEMPOOL)).await?;
        let decode = |bytes: &nibiru_bft_types::Bytes| {
            nibiru_search_evm::decode(bytes).unwrap_or_default()
        };
        self.work(move || mempool.txs.iter().flat_map(decode).collect())
            .await
    }

    fn call_request(
        &self,
        args: &CallArgs,
        block: &FoundBlock,
    ) -> pb::EthCallRequest {
        pb::EthCallRequest {
            args: serde_json::to_vec(args).unwrap_or_default().into(),
            gas_cap: self.limits.gas,
            proposer_address: block.header.proposer_address.clone(),
            chain_id: self.chain_id as i64,
        }
    }

    async fn header_block(&self, at: BlockRef) -> Result<FoundBlock> {
        // geth's words, which clients look for.
        self.block(at).await.map_err(|_| failed("header not found"))
    }

    async fn eth_call(&self, args: &CallArgs, at: BlockRef) -> Result<Value> {
        let run = async {
            let block = self.header_block(at).await?;
            let height = block.header.height as u64;
            let request = self.call_request(args, &block);
            self.evm("EthCall", &request, Some(height)).await
        };
        let r: pb::MsgEthereumTxResponse =
            tokio::time::timeout(self.limits.call_time, run)
                .await
                .map_err(|_| failed("context deadline exceeded"))??;
        match r.vm_error.as_str() {
            "" => Ok(json!(Bytes::from(r.ret))),
            "execution reverted" => Err(failed(revert_message(&r.ret))),
            other => {
                Err(failed(format!("rpc error: code = Internal desc = {other}")))
            }
        }
    }

    async fn estimate_gas(&self, args: &CallArgs, tag: BlockTag) -> Result<u64> {
        let block = self.header_block(BlockRef::Tag(tag)).await?;
        let request = self.call_request(args, &block);
        let r: pb::EstimateGasResponse =
            self.evm("EstimateGas", &request, tag.height()).await?;
        Ok(r.gas)
    }

    async fn send_raw(&self, raw: &[u8]) -> Result<Value> {
        let tx = tx::decode_raw(raw)?;
        let hash = B256::new(tx.hash);
        if tx.chain_id.is_zero() && !self.limits.allow_unprotected_txs {
            return Err(failed(
                "only replay-protected (EIP-155) transactions allowed over RPC",
            ));
        }
        let fail = |e: &str| {
            failed(format!("error broadcasting tx: ethTxHash {hash}: {e}"))
        };
        let bytes = tx::cosmos_tx(&tx).into();
        let r = self.read(move |n| n.broadcast_tx(bytes)).await.map_err(
            |e| match e.message.as_str() {
                // Go's words, which senders look for when they retry.
                "tx already exists in cache" => fail("tx already in mempool"),
                other => fail(other),
            },
        )?;
        match r.code {
            0 => Ok(json!(hash)),
            _ => Err(fail(&r.log)),
        }
    }

    /// Fills in what the caller left out of a transaction to sign.
    async fn fill(&self, mut args: CallArgs) -> Result<Value> {
        let fail = |e: &str| Err(failed(e));
        let dynamic = args.max_fee_per_gas.is_some()
            || args.max_priority_fee_per_gas.is_some();
        // A contract that pays its callers' gas takes any mix of prices.
        let zero_gas = match args.to {
            Some(to) if dynamic => self.pays_gas(to).await,
            _ => false,
        };
        if !zero_gas && args.gas_price.is_some() && dynamic {
            return fail(
                "both gasPrice and (maxFeePerGas or maxPriorityFeePerGas) \
                 specified",
            );
        }
        if args.gas_price.is_none() {
            // The suggested base fee and tip are zero.
            let tip = *args.max_priority_fee_per_gas.get_or_insert_default();
            let cap = *args.max_fee_per_gas.get_or_insert(tip);
            if !zero_gas && cap < tip {
                return fail(&format!(
                    "maxFeePerGas ({cap:#x}) < maxPriorityFeePerGas ({tip:#x})"
                ));
            }
        }
        args.value.get_or_insert_default();
        if let (None, Some(from)) = (args.nonce, args.from) {
            args.nonce = Some(self.account_nonce(from, None, true).await?);
        }
        if matches!((&args.data, &args.input), (Some(d), Some(i)) if d != i) {
            return fail(
                "both 'data' and 'input' are set and not equal. Please use \
                 'input' to pass transaction call data",
            );
        }
        let input = args.input.as_ref().or(args.data.as_ref());
        if args.to.is_none() && input.is_none_or(|i| i.is_empty()) {
            return fail("contract creation without any data provided");
        }
        if args.gas.is_none() {
            args.gas = Some(self.estimate_gas(&args, BlockTag::Pending).await?);
        }
        args.chain_id.get_or_insert(U256::from(self.chain_id));
        let tx = args.unsigned();
        Ok(json!({
            "raw": Bytes::from(rlp::encode(&tx)),
            "tx": tx::unsigned_json(&tx),
        }))
    }

    async fn pays_gas(&self, contract: Address) -> bool {
        let path = "/nibiru.sudo.v1.Query/QueryZeroGasActors";
        let request = sudo::QueryZeroGasActorsRequest {};
        let answer: Result<sudo::QueryZeroGasActorsResponse> =
            self.query(path, &request, None).await;
        answer.ok().and_then(|r| r.actors).is_some_and(|actors| {
            actors
                .always_zero_gas_contracts
                .iter()
                .any(|a| a.parse() == Ok(contract))
        })
    }

    async fn fee_history(&self, a: &Params<'_>) -> Result<Value> {
        let count = a.required(0, p::lenient_uint64)?;
        let newest = a.required(1, p::block_tag)?;
        let percentiles =
            a.optional(2, p::json::<Vec<f64>>)?.unwrap_or_default();
        if percentiles.len() > 100 {
            return Err(failed(
                "fee history supports at most 100 reward percentiles",
            ));
        }
        for (i, value) in percentiles.iter().enumerate() {
            if !(0.0..=100.0).contains(value) {
                return Err(failed(format!(
                    "reward percentile {i} must be between 0 and 100"
                )));
            }
            if i > 0 && *value <= percentiles[i - 1] {
                return Err(failed(
                    "reward percentiles must be strictly increasing",
                ));
            }
        }
        let most = self.limits.fee_history;
        if count > most {
            return Err(failed(format!(
                "FeeHistory user block count {count} higher than {most}"
            )));
        }
        let newest = match newest.height() {
            Some(height) => height,
            None => self.head().await?,
        };
        let count = count.min(newest);
        let oldest = newest - count + 1;
        let ratios: Vec<Value> = stream::iter(oldest..=newest)
            .map(|height| async move {
                let (results, limit) =
                    futures::join!(self.results(height), self.gas_limit(height));
                if limit == 0 {
                    return Err(failed(format!(
                        "block {height} has a gas limit of zero"
                    )));
                }
                let used = gas_used(&results?.tx_results);
                // Go writes a zero without a fraction.
                Ok(match used {
                    0 => json!(0),
                    _ => json!(used as f64 / limit as f64),
                })
            })
            .buffered(READ_AHEAD)
            .try_collect()
            .await?;
        // Zero prices, for the same reason as `eth_gasPrice`.
        let mut out = json!({
            "oldestBlock": hex_u64(oldest),
            "baseFeePerGas": vec!["0x0"; count as usize + 1],
            "gasUsedRatio": ratios,
        });
        if !percentiles.is_empty() {
            out["reward"] =
                json!(vec![vec!["0x0"; percentiles.len()]; count as usize]);
        }
        Ok(out)
    }

    async fn tx_at(&self, at: BlockRef, index: u64) -> Result<Value> {
        let view = self.view(at).await?;
        if index >= view.evm.receipts.len() as u64 {
            return Ok(Value::Null);
        }
        view.tx_json(index as usize, self.chain_id)
    }

    /// The block of a committed transaction, and its place there.
    pub(crate) async fn find(
        &self,
        hash: B256,
    ) -> Result<Option<(EvmView, usize)>> {
        let Some(height) =
            self.read(move |n| n.height_of_eth_tx(&hash.0)).await?
        else {
            return Ok(None);
        };
        let view = self
            .view(BlockRef::Tag(BlockTag::Number(height as u64)))
            .await?;
        let index = view.evm.receipts.iter().position(|r| r.tx_hash == hash.0);
        Ok(index.map(|i| (view, i)))
    }

    async fn tx_by_hash(&self, hash: B256) -> Result<Value> {
        if let Some((view, i)) = self.find(hash).await? {
            return view.tx_json(i, self.chain_id);
        }
        let pending = self.pending().await?;
        // A transaction is in neither place for a moment before its block is
        // indexed, so a miss is null and not an error: clients poll again.
        Ok(pending
            .iter()
            .find(|t| t.hash == hash.0)
            .map_or(Value::Null, |t| {
                eth_json::transaction_json(t, self.chain_id, None)
            }))
    }

    pub(crate) async fn logs(
        &self,
        blocks: Blocks,
        filter: &Filter,
    ) -> Result<Vec<Log>> {
        let (from, to) = match blocks {
            Blocks::Hash(hash) => {
                let block = self.block_by_hash(hash).await?;
                let height = block.header.height as u64;
                (height, height)
            }
            Blocks::Range(from, to) => {
                let head = self.head().await?;
                let from = from.height().unwrap_or(head);
                let to = to.height().unwrap_or(head);
                let most = self.limits.log_blocks;
                if to.saturating_sub(from) > most {
                    return Err(failed(format!(
                        "maximum [from, to] blocks distance: {most}"
                    )));
                }
                (from, to.min(head))
            }
        };
        let (logs, next) = self.scan_logs(from, to, filter).await?;
        // The first block always goes in whole, so it may exceed the limit too.
        if next <= to || logs.len() > self.limits.logs {
            return Err(failed(format!(
                "query returned more than {} results",
                self.limits.logs
            )));
        }
        Ok(logs)
    }

    /// Matching logs of the blocks `from..=to`. It stops before the block that
    /// would exceed the limit on logs, and returns the first height it did not
    /// include.
    pub(crate) async fn scan_logs(
        &self,
        from: u64,
        to: u64,
        filter: &Filter,
    ) -> Result<(Vec<Log>, u64)> {
        let mut blocks = stream::iter(from..=to)
            .map(|height| async move {
                Ok::<_, RpcError>((
                    height,
                    self.block_logs(height, filter).await?,
                ))
            })
            .buffered(READ_AHEAD);
        let mut logs = Vec::new();
        while let Some((height, found)) = blocks.try_next().await? {
            // The first block always goes in, or a polling filter would stop
            // there for good.
            if height > from && logs.len() + found.len() > self.limits.logs {
                return Ok((logs, height));
            }
            logs.extend(found);
        }
        Ok((logs, to + 1))
    }

    async fn block_logs(
        &self,
        height: u64,
        filter: &Filter,
    ) -> Result<Vec<Log>> {
        let results = self.results(height).await?;
        let (chain_id, filter) = (self.cosmos_chain_id.clone(), filter.clone());
        let find = move || {
            // Logs come from events alone, so the block is not needed.
            let evm = EvmBlock::derive(&record(&chain_id, height, &results))
                .map_err(failed)?;
            if !may_match(&filter, &evm.bloom) {
                return Ok(vec![]);
            }
            let mut logs = evm.logs;
            logs.retain(|log| matches(&filter, log));
            Ok(logs)
        };
        self.work(find).await?
    }
}

fn derive(
    chain_id: &str,
    block: FoundBlock,
    results: &abci::ResponseFinalizeBlock,
) -> Result<EvmView> {
    let (txs, found) = (block.txs.len(), results.tx_results.len());
    if txs != found {
        return Err(failed(format!(
            "block {} has {txs} transactions but {found} results",
            block.header.height
        )));
    }
    let mut record = record(chain_id, block.header.height as u64, results);
    for (tx, bytes) in record.txs.iter_mut().zip(&block.txs) {
        tx.bytes = bytes.to_vec();
    }
    record.time_unix_nanos = block.header.time.unix_nanos() as i64;
    record.hash = block.hash.0;
    record.parent_hash =
        B256::left_padding_from(&block.header.last_block_id.hash).0;
    Ok(EvmView {
        evm: EvmBlock::derive(&record).map_err(failed)?,
        gas_used: gas_used(&results.tx_results),
        block,
    })
}

/// The results of a block, without what only the block itself has.
fn record(
    chain_id: &str,
    height: u64,
    results: &abci::ResponseFinalizeBlock,
) -> BlockRecord {
    let txs = (0u32..)
        .zip(&results.tx_results)
        .map(|(index, r)| TxRecord {
            index,
            hash: [0; 32],
            bytes: vec![],
            code: r.code,
            codespace: r.codespace.clone(),
            data: r.data.to_vec(),
            log: r.log.clone(),
            info: r.info.clone(),
            gas_wanted: r.gas_wanted,
            gas_used: r.gas_used,
            events: events(&r.events),
        });
    BlockRecord {
        chain_id: chain_id.into(),
        height,
        time_unix_nanos: 0,
        hash: [0; 32],
        parent_hash: [0; 32],
        txs: txs.collect(),
        block_events: events(&results.events),
    }
}

/// Gas of the block. Once the block limit is reached, the transactions after
/// it report gas they did not use.
fn gas_used(txs: &[abci::ExecTxResult]) -> u64 {
    txs.iter()
        .take_while(|t| {
            t.code != 11
                || !t.log.contains("no block gas left to run tx: out of gas")
        })
        .fold(0u64, |sum, t| sum.wrapping_add(t.gas_used as u64))
}

fn events(list: &[abci::Event]) -> Vec<Event> {
    let attribute = |a: &abci::EventAttribute| Attribute {
        key: a.key.clone(),
        value: a.value.clone(),
        index: a.index,
    };
    list.iter()
        .map(|e| Event {
            kind: e.r#type.clone(),
            attributes: e.attributes.iter().map(attribute).collect(),
        })
        .collect()
}

/// The error Go's client makes of a failed query.
fn query_error(r: &abci::ResponseQuery) -> RpcError {
    // An error with its own gRPC status arrives wrapped in a general one.
    if r.log.starts_with("rpc error: code = ") {
        let log = r.log.strip_suffix(": unknown request");
        return failed(log.unwrap_or(&r.log));
    }
    let (status, log) = match (r.codespace.as_str(), r.code) {
        ("sdk", 43) => return overloaded(),
        ("sdk", 42) => ("Aborted", "block execution is awaiting commit"),
        (_, 18) => ("InvalidArgument", r.log.as_str()),
        (_, 4) => ("Unauthenticated", r.log.as_str()),
        (_, 22) => ("NotFound", r.log.as_str()),
        _ => ("Unknown", r.log.as_str()),
    };
    failed(format!("rpc error: code = {status} desc = {log}"))
}

pub(crate) fn tx_not_found(hash: B256) -> String {
    format!("GetTxByEthHash({hash}): ethereum transaction not found")
}

fn logs_of(evm: &EvmBlock, receipt: usize) -> &[Log] {
    let r = &evm.receipts[receipt];
    let from = r.first_log as usize;
    evm.logs
        .get(from..from + r.log_count as usize)
        .unwrap_or(&[])
}

pub(crate) fn logs_array(logs: &[Log]) -> Value {
    logs.iter().map(eth_json::log_json).collect()
}

/// A log with fewer topics than the filter has positions never matches.
pub(crate) fn matches(filter: &Filter, log: &Log) -> bool {
    let topics = filter.topics.iter().zip(&log.topics);
    (filter.addresses.is_empty() || filter.addresses.contains(&log.address))
        && filter.topics.len() <= log.topics.len()
        && topics
            .into_iter()
            .all(|(any, t)| any.is_empty() || any.contains(t))
}

/// Whether the bloom filter that the chain recorded lets a log through. It
/// omits logs of messages other than Ethereum transactions, so only a query
/// without conditions finds those, as in Go.
pub(crate) fn may_match(filter: &Filter, bloom: &Bloom) -> bool {
    let hit = |item: &[u8]| bloom.may_contain(item);
    (filter.addresses.is_empty() || filter.addresses.iter().any(|a| hit(a)))
        && filter
            .topics
            .iter()
            .all(|any| any.is_empty() || any.iter().any(|t| hit(t)))
}
