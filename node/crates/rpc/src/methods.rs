//! The methods of `bft/rpc/core`, except those that wait for a block.

use std::sync::atomic::AtomicBool;
use std::time::Instant;

use base64::{prelude::BASE64_STANDARD, Engine};
use nibiru_bft_types::proto::abci;
use nibiru_bft_types::{merkle, BlockId, BlockMeta, Bytes, Time};
use serde::Serialize;
use serde_json::value::RawValue;

use crate::json::{Base64, Go};
use crate::jsonrpc::encode;
use crate::results::*;
use crate::{Args, ChainBackend, Error};

/// Blocks in one `blockchain` result.
const MAX_METAS: i64 = 20;
const DEFAULT_PER_PAGE: usize = 30;
const MAX_PER_PAGE: usize = 100;
const GENESIS_CHUNK: usize = 16 << 20;

pub struct Method {
    pub name: &'static str,
    pub args: &'static [&'static str],
    /// How many of `args` an array of parameters fills. The others are only
    /// given by name.
    pub positional: usize,
    pub cache: Cache,
    pub kind: Kind,
}

#[derive(Clone, Copy, PartialEq, Eq)]
pub enum Cache {
    Never,
    Always,
    /// Only with a height, since the latest one changes.
    AtHeight,
}

#[derive(Clone, Copy, PartialEq, Eq)]
pub enum Kind {
    /// Answered by [`call`].
    Read,
    /// Answered by a [`Search`].
    Search,
    /// Waits for a block.
    Commit,
    /// Only over WebSocket.
    Subscription,
}

const fn method(
    name: &'static str,
    args: &'static [&'static str],
    cache: Cache,
) -> Method {
    Method {
        name,
        args,
        positional: args.len(),
        cache,
        kind: Kind::Read,
    }
}

const fn special(
    name: &'static str,
    args: &'static [&'static str],
    positional: usize,
    cache: Cache,
    kind: Kind,
) -> Method {
    Method {
        name,
        args,
        positional,
        cache,
        kind,
    }
}

use Cache::*;

const SUBSCRIPTION: &[&str] = &["query", "filter", "slim"];

#[rustfmt::skip]
pub const METHODS: &[Method] = &[
    special("subscribe", SUBSCRIPTION, 1, Never, Kind::Subscription),
    special("unsubscribe", SUBSCRIPTION, 1, Never, Kind::Subscription),
    special("unsubscribe_all", &[], 0, Never, Kind::Subscription),
    method("health", &[], Never),
    method("status", &[], Never),
    method("net_info", &[], Never),
    method("blockchain", &["minHeight", "maxHeight"], Always),
    method("genesis", &[], Always),
    method("genesis_chunked", &["chunk"], Always),
    method("block", &["height"], AtHeight),
    method("block_by_hash", &["hash"], Always),
    method("block_results", &["height"], AtHeight),
    method("commit", &["height"], AtHeight),
    method("header", &["height"], AtHeight),
    method("header_by_hash", &["hash"], Always),
    method("check_tx", &["tx"], Never),
    special("tx", &["hash", "prove"], 2, Always, Kind::Search),
    special(
        "tx_search",
        &["query", "prove", "page", "per_page", "order_by", "filter"],
        5, Never, Kind::Search,
    ),
    special("event_search", &["filter", "cursor", "limit"], 3, Never, Kind::Search),
    special(
        "block_search",
        &["query", "page", "per_page", "order_by"],
        4, Never, Kind::Search,
    ),
    method("validators", &["height", "page", "per_page"], AtHeight),
    method("dump_consensus_state", &[], Never),
    method("consensus_state", &[], Never),
    method("consensus_params", &["height"], AtHeight),
    method("unconfirmed_txs", &["limit"], Never),
    method("num_unconfirmed_txs", &[], Never),
    special("broadcast_tx_commit", &["tx"], 1, Never, Kind::Commit),
    method("broadcast_tx_sync", &["tx"], Never),
    method("broadcast_tx_async", &["tx"], Never),
    method("abci_query", &["path", "data", "height", "prove"], Never),
    method("abci_info", &[], Always),
    method("broadcast_evidence", &["evidence"], Never),
];

impl Method {
    pub fn find(name: &str) -> Option<&'static Self> {
        METHODS.iter().find(|m| m.name == name)
    }

    pub fn cacheable(&self, args: &Args) -> bool {
        match self.cache {
            Never => false,
            Always => true,
            AtHeight => {
                matches!(args.int::<i64>("height", "int64"), Ok(Some(_)))
            }
        }
    }
}

/// Why a method has no result. The two have different error codes.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum Failure {
    /// The arguments cannot be read.
    Params(String),
    Call(String),
}

impl From<Error> for Failure {
    fn from(e: Error) -> Self {
        Self::Call(e.0)
    }
}

/// Answers `tx`, `tx_search`, `event_search` and `block_search`.
pub trait Search: Send + Sync + 'static {
    /// Returns JSON. Blocks, and stops soon after `deadline` or once
    /// `cancelled` is set. The server limits how many run at once.
    fn call(
        &self,
        method: &str,
        args: &Args,
        deadline: Instant,
        cancelled: &AtomicBool,
    ) -> Result<String, Failure>;
}

/// The result as JSON, or `None` for a result that Go leaves out.
pub type Output = Result<Option<String>, Failure>;

fn json(value: &impl Serialize) -> Output {
    Ok(Some(encode(value)))
}

fn fail<T>(why: impl ToString) -> Result<T, Failure> {
    Err(Failure::Call(why.to_string()))
}

/// Runs a [`Kind::Read`] method. Blocks.
pub fn call(node: &dyn ChainBackend, method: &str, args: &Args) -> Output {
    match method {
        "health" => Ok(Some("{}".into())),
        "status" => status(node),
        "net_info" => raw(node.net_info()?),
        "consensus_state" => raw(node.consensus_state()?),
        "dump_consensus_state" => raw(node.dump_consensus_state()?),
        "blockchain" => blockchain(node, args),
        "genesis" => {
            let genesis = node.genesis()?;
            if genesis.get().len() > GENESIS_CHUNK {
                return fail(
                    "genesis response is large, please use the \
                     genesis_chunked API instead",
                );
            }
            json(&GenesisResult { genesis: &genesis })
        }
        "genesis_chunked" => genesis_chunk(node, args),
        "block" => {
            let height = stored_height(node, args)?;
            let (block_id, block) = split(node.block(height)?);
            json(&FoundBlock { block_id, block })
        }
        "block_by_hash" => {
            let hash = args.bytes("hash").map_err(Failure::Params)?;
            let height = node.height_of(&hash)?;
            let found = height.map(|h| node.block(h)).transpose()?.flatten();
            let (block_id, block) = split(found);
            json(&FoundBlock { block_id, block })
        }
        "header" => {
            let meta = node.meta(stored_height(node, args)?)?;
            json(&FoundHeader {
                header: meta.map(|m| m.header),
            })
        }
        "header_by_hash" => {
            let hash = args.hex_bytes("hash").map_err(Failure::Params)?;
            let height = node.height_of(&hash)?;
            let meta = height.map(|h| node.meta(h)).transpose()?.flatten();
            json(&FoundHeader {
                header: meta.map(|m| m.header),
            })
        }
        "commit" => commit(node, args),
        "block_results" => {
            let height = stored_height(node, args)?;
            let Some(results) = node.results(height)? else {
                return fail(format!(
                    "could not find results for height #{height}"
                ));
            };
            let results = (*results).clone();
            json(&BlockResults {
                height,
                txs_results: results.tx_results,
                finalize_block_events: results.events,
                validator_updates: results.validator_updates,
                consensus_param_updates: results.consensus_param_updates,
                app_hash: results.app_hash,
            })
        }
        "validators" => validators(node, args),
        "consensus_params" => {
            let block_height = state_height(node, args)?;
            let Some(consensus_params) = node.consensus_params(block_height)?
            else {
                return fail(format!(
                    "could not find consensus params for height \
                     #{block_height}"
                ));
            };
            json(&Params {
                block_height,
                consensus_params,
            })
        }
        "unconfirmed_txs" => {
            let limit = args.int("limit", "int").map_err(Failure::Params)?;
            let pool = node.mempool(per_page(limit))?;
            json(&UnconfirmedTxs {
                n_txs: pool.txs.len(),
                total: pool.count,
                total_bytes: pool.bytes,
                txs: Some(pool.txs.into_iter().map(Base64).collect()),
            })
        }
        "num_unconfirmed_txs" => {
            let pool = node.mempool(0)?;
            json(&UnconfirmedTxs {
                n_txs: pool.count,
                total: pool.count,
                total_bytes: pool.bytes,
                txs: None,
            })
        }
        "check_tx" => {
            let tx = args.bytes("tx").map_err(Failure::Params)?;
            json(&Go(node.check_tx(tx)?))
        }
        "broadcast_tx_sync" => {
            let tx = args.bytes("tx").map_err(Failure::Params)?;
            let hash = tx_hash(&tx);
            let checked = node.broadcast_tx(tx)?;
            json(&BroadcastTx {
                code: checked.code,
                data: checked.data,
                log: checked.log,
                codespace: checked.codespace,
                hash,
            })
        }
        "broadcast_tx_async" => {
            let tx = args.bytes("tx").map_err(Failure::Params)?;
            let hash = tx_hash(&tx);
            node.broadcast_tx_async(tx)?;
            json(&BroadcastTx {
                code: 0,
                data: Bytes::new(),
                log: String::new(),
                codespace: String::new(),
                hash,
            })
        }
        "abci_info" => json(&AbciInfo {
            response: node.app_info()?,
        }),
        "abci_query" => {
            let request = query(args).map_err(Failure::Params)?;
            json(&AbciQuery {
                response: node.query(request)?,
            })
        }
        "broadcast_evidence" => {
            let evidence =
                args.evidence("evidence").map_err(Failure::Params)?;
            let Some(evidence) = evidence else {
                return fail("no evidence was provided");
            };
            if let Err(e) = evidence.validate() {
                return fail(format!("evidence.ValidateBasic failed: {e}"));
            }
            match node.broadcast_evidence(evidence) {
                Ok(hash) => json(&BroadcastEvidence { hash }),
                Err(e) => fail(format!("failed to add evidence: {e}")),
            }
        }
        _ => fail(format!("{method} is not served here")),
    }
}

fn raw(value: Box<RawValue>) -> Output {
    json(&value)
}

fn split<T>(found: Option<(BlockId, T)>) -> (BlockId, Option<T>) {
    match found {
        Some((id, block)) => (id, Some(block)),
        None => Default::default(),
    }
}

pub fn tx_hash(tx: &[u8]) -> Bytes {
    Bytes::copy_from_slice(&merkle::sha256(tx))
}

fn query(args: &Args) -> Result<abci::RequestQuery, String> {
    Ok(abci::RequestQuery {
        path: args.string("path")?.unwrap_or_default(),
        data: args.hex_bytes("data")?,
        height: args.int("height", "int64")?.unwrap_or_default(),
        prove: args.bool("prove")?,
    })
}

/// The height argument for a stored block, which defaults to the latest.
fn stored_height(
    node: &dyn ChainBackend,
    args: &Args,
) -> Result<i64, Failure> {
    height(node, args, false)
}

/// The same for the state, which is also known for the next block.
fn state_height(node: &dyn ChainBackend, args: &Args) -> Result<i64, Failure> {
    height(node, args, true)
}

fn height(
    node: &dyn ChainBackend,
    args: &Args,
    state: bool,
) -> Result<i64, Failure> {
    let given = args.int("height", "int64").map_err(Failure::Params)?;
    let known = node.heights()?;
    let latest = match state && !node.status()?.catching_up {
        true => known.latest + 1,
        false => known.latest,
    };
    match given {
        None => Ok(latest),
        Some(h) if h <= 0 => {
            fail(format!("height must be greater than 0, but got {h}"))
        }
        Some(h) if h > latest => fail(format!(
            "height {h} must be less than or equal to the current blockchain \
             height {latest}"
        )),
        Some(h) if h < known.base => fail(format!(
            "height {h} is not available, lowest height is {}",
            known.base
        )),
        Some(h) => Ok(h),
    }
}

fn per_page(given: Option<i64>) -> usize {
    match given {
        Some(n) if n > 0 => (n as usize).min(MAX_PER_PAGE),
        _ => DEFAULT_PER_PAGE,
    }
}

fn status(node: &dyn ChainBackend) -> Output {
    let known = node.heights()?;
    let status = node.status()?;
    let earliest = node.meta(known.base)?;
    let latest = node.meta(known.latest)?;
    let head = |meta: &Option<BlockMeta>| match meta {
        Some(m) => (
            m.block_id.hash.clone(),
            m.header.app_hash.clone(),
            m.header.time,
        ),
        // Go has a zero Unix time here, not its zero time.
        None => (Bytes::new(), Bytes::new(), Time::from_unix_nanos(0)),
    };
    let next = known.latest + i64::from(!status.catching_up);
    let address = Bytes::copy_from_slice(&status.public_key.address());
    let validators = node.validators(next)?.unwrap_or_default();
    let power = validators.iter().find(|v| v.address == address);
    let (latest_block_hash, latest_app_hash, latest_block_time) =
        head(&latest);
    let (earliest_block_hash, earliest_app_hash, earliest_block_time) =
        head(&earliest);
    json(&Status {
        node_info: status.node_info,
        sync_info: SyncInfo {
            latest_block_hash,
            latest_app_hash,
            latest_block_height: known.latest,
            latest_block_time,
            earliest_block_hash,
            earliest_app_hash,
            earliest_block_height: known.base,
            earliest_block_time,
            catching_up: status.catching_up,
        },
        validator_info: ValidatorInfo {
            address,
            pub_key: status.public_key,
            voting_power: power.map_or(0, |v| v.voting_power),
        },
    })
}

fn blockchain(node: &dyn ChainBackend, args: &Args) -> Output {
    let int = |name| args.int::<i64>(name, "int64").map_err(Failure::Params);
    let min = int("minHeight")?.unwrap_or_default();
    let max = int("maxHeight")?.unwrap_or_default();
    if min < 0 || max < 0 {
        return fail("heights must be non-negative");
    }
    let known = node.heights()?;
    let max = if max == 0 { known.latest } else { max };
    let max = max.min(known.latest);
    let min = min.max(1).max(known.base).max(max - MAX_METAS + 1);
    if min > max {
        return fail(format!(
            "min height {min} can't be greater than max height {max}"
        ));
    }
    let metas = (min..=max).rev().map(|height| node.meta(height));
    json(&Blockchain {
        last_height: known.latest,
        block_metas: metas.collect::<Result<_, _>>()?,
    })
}

fn genesis_chunk(node: &dyn ChainBackend, args: &Args) -> Output {
    let chunk = args.int::<u64>("chunk", "uint").map_err(Failure::Params)?;
    let chunk = chunk.unwrap_or_default();
    let genesis = node.genesis()?;
    let mut chunks = genesis.get().as_bytes().chunks(GENESIS_CHUNK);
    let total = chunks.len();
    let found = usize::try_from(chunk).ok().and_then(|at| {
        let data = chunks.nth(at)?;
        Some((at, data))
    });
    let Some((chunk, data)) = found else {
        return fail(format!(
            "there are {} chunks, {chunk} is invalid",
            total - 1
        ));
    };
    json(&GenesisChunk {
        chunk,
        total,
        data: BASE64_STANDARD.encode(data),
    })
}

fn commit(node: &dyn ChainBackend, args: &Args) -> Output {
    let height = stored_height(node, args)?;
    let Some(meta) = node.meta(height)? else {
        return Ok(None);
    };
    let found = node.commit(height)?;
    json(&CommitResult {
        canonical: found.as_ref().is_some_and(|f| f.canonical),
        signed_header: HeaderAndCommit {
            header: meta.header,
            commit: found.map(|f| f.commit),
        },
    })
}

fn validators(node: &dyn ChainBackend, args: &Args) -> Output {
    let int = |name| args.int::<i64>(name, "int").map_err(Failure::Params);
    args.int::<i64>("height", "int64").map_err(Failure::Params)?;
    let (page, size) = (int("page")?, per_page(int("per_page")?));
    let block_height = state_height(node, args)?;
    let Some(all) = node.validators(block_height)? else {
        return fail(format!(
            "could not find validator set for height #{block_height}"
        ));
    };
    let pages = all.len().div_ceil(size).max(1);
    let page = page.unwrap_or(1);
    if page < 1 || page > pages as i64 {
        return fail(format!(
            "page should be within [1, {pages}] range, given {page}"
        ));
    }
    let skip = (page as usize - 1) * size;
    let total = all.len();
    let validators: Vec<_> = all.into_iter().skip(skip).take(size).collect();
    json(&Validators {
        block_height,
        count: validators.len(),
        validators,
        total,
    })
}
