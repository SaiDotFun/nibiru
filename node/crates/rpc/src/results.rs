//! The results of the methods, as in `bft/rpc/core/types/responses.go`.

use nibiru_bft_types::proto::{abci, p2p, types as pb};
use nibiru_bft_types::*;
use serde::{Deserialize, Serialize};
use serde_json::value::RawValue;

use crate::json::{base64_bytes, go, hex_upper, nullable, Base64};

#[derive(Serialize, Deserialize)]
pub struct Blockchain {
    #[serde(with = "go")]
    pub last_height: i64,
    #[serde(with = "go")]
    pub block_metas: Vec<Option<BlockMeta>>,
}

#[derive(Serialize, Deserialize)]
pub struct GenesisChunk {
    #[serde(with = "go")]
    pub chunk: usize,
    #[serde(with = "go")]
    pub total: usize,
    pub data: String,
}

#[derive(Serialize, Deserialize)]
pub struct FoundBlock {
    #[serde(with = "go")]
    pub block_id: BlockId,
    #[serde(with = "go")]
    pub block: Option<Block>,
}

#[derive(Serialize, Deserialize)]
pub struct FoundHeader {
    #[serde(with = "go")]
    pub header: Option<Header>,
}

#[derive(Serialize, Deserialize)]
pub struct CommitResult {
    pub signed_header: HeaderAndCommit,
    pub canonical: bool,
}

/// A `SignedHeader` whose commit may be missing from the store.
#[derive(Serialize, Deserialize)]
pub struct HeaderAndCommit {
    #[serde(with = "go")]
    pub header: Header,
    #[serde(with = "go")]
    pub commit: Option<Commit>,
}

#[derive(Serialize, Deserialize)]
pub struct BlockResults {
    #[serde(with = "go")]
    pub height: i64,
    #[serde(with = "nullable")]
    pub txs_results: Vec<abci::ExecTxResult>,
    #[serde(with = "nullable")]
    pub finalize_block_events: Vec<abci::Event>,
    #[serde(with = "nullable")]
    pub validator_updates: Vec<abci::ValidatorUpdate>,
    #[serde(with = "go")]
    pub consensus_param_updates: Option<pb::ConsensusParams>,
    #[serde(with = "base64_bytes")]
    pub app_hash: Bytes,
}

#[derive(Serialize, Deserialize)]
pub struct Status {
    #[serde(with = "go")]
    pub node_info: p2p::DefaultNodeInfo,
    pub sync_info: SyncInfo,
    pub validator_info: ValidatorInfo,
}

#[derive(Serialize, Deserialize)]
pub struct SyncInfo {
    #[serde(with = "hex_upper")]
    pub latest_block_hash: Bytes,
    #[serde(with = "hex_upper")]
    pub latest_app_hash: Bytes,
    #[serde(with = "go")]
    pub latest_block_height: i64,
    #[serde(with = "go")]
    pub latest_block_time: Time,
    #[serde(with = "hex_upper")]
    pub earliest_block_hash: Bytes,
    #[serde(with = "hex_upper")]
    pub earliest_app_hash: Bytes,
    #[serde(with = "go")]
    pub earliest_block_height: i64,
    #[serde(with = "go")]
    pub earliest_block_time: Time,
    pub catching_up: bool,
}

#[derive(Serialize, Deserialize)]
pub struct ValidatorInfo {
    #[serde(with = "hex_upper")]
    pub address: Bytes,
    #[serde(with = "go")]
    pub pub_key: PublicKey,
    #[serde(with = "go")]
    pub voting_power: i64,
}

#[derive(Serialize, Deserialize)]
pub struct Validators {
    #[serde(with = "go")]
    pub block_height: i64,
    #[serde(with = "go")]
    pub validators: Vec<Validator>,
    #[serde(with = "go")]
    pub count: usize,
    #[serde(with = "go")]
    pub total: usize,
}

#[derive(Serialize, Deserialize)]
pub struct Params {
    #[serde(with = "go")]
    pub block_height: i64,
    #[serde(with = "go")]
    pub consensus_params: ConsensusParams,
}

#[derive(Serialize, Deserialize)]
pub struct BroadcastTx {
    pub code: u32,
    #[serde(with = "hex_upper")]
    pub data: Bytes,
    pub log: String,
    pub codespace: String,
    #[serde(with = "hex_upper")]
    pub hash: Bytes,
}

#[derive(Serialize, Deserialize)]
pub struct BroadcastTxCommit {
    #[serde(with = "go")]
    pub check_tx: abci::ResponseCheckTx,
    #[serde(with = "go")]
    pub tx_result: abci::ExecTxResult,
    #[serde(with = "hex_upper")]
    pub hash: Bytes,
    #[serde(with = "go")]
    pub height: i64,
}

#[derive(Serialize, Deserialize)]
pub struct UnconfirmedTxs {
    #[serde(with = "go")]
    pub n_txs: usize,
    #[serde(with = "go")]
    pub total: usize,
    #[serde(with = "go")]
    pub total_bytes: usize,
    pub txs: Option<Vec<Base64>>,
}

#[derive(Serialize, Deserialize)]
pub struct AbciInfo {
    #[serde(with = "go")]
    pub response: abci::ResponseInfo,
}

#[derive(Serialize, Deserialize)]
pub struct AbciQuery {
    #[serde(with = "go")]
    pub response: abci::ResponseQuery,
}

#[derive(Serialize, Deserialize)]
pub struct BroadcastEvidence {
    #[serde(with = "base64_bytes")]
    pub hash: Bytes,
}

#[derive(Serialize)]
pub struct GenesisResult<'a> {
    pub genesis: &'a RawValue,
}

#[derive(Deserialize)]
pub struct FoundTx {
    #[serde(with = "go")]
    pub height: i64,
    pub index: u32,
    #[serde(with = "go")]
    pub tx_result: abci::ExecTxResult,
    #[serde(with = "base64_bytes")]
    pub tx: Bytes,
}

impl From<FoundTx> for abci::TxResult {
    fn from(found: FoundTx) -> Self {
        Self {
            height: found.height,
            index: found.index,
            tx: found.tx,
            result: Some(found.tx_result),
        }
    }
}

#[derive(Deserialize)]
pub struct TxSearch {
    pub txs: Vec<FoundTx>,
}
