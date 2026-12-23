//! The transaction index of this node: the search library of `search/crates`,
//! filled from the executor's blocks.
//!
//! The library is not frozen, and nothing outside this file uses it. These are
//! the functions it calls:
//! - `store`: `Store::{open_fjall, coverage, block_head, block, append,
//!   tx_by_hash, tidy}`
//! - `evm`: `EvmIndex::{open, verify, catch_up, skipped, receipt}`
//! - `api`: `Api::call`, `Args::{from_uri, from_json}`, `Node::new` and
//!   `Progress::saw`

use std::net::{IpAddr, Ipv4Addr, Ipv6Addr, SocketAddr};
use std::path::Path;
use std::sync::atomic::{AtomicBool, AtomicI64, Ordering};
use std::sync::Arc;
use std::time::{Duration, Instant};

use nibiru_bft_state::{CommittedBlock, Store as Blocks};
use nibiru_bft_types::proto::abci;
use nibiru_bft_types::{Bytes, Header};
use nibiru_node_rpc::{Args, Failure, Search, TxIndex};
use nibiru_search_api::{self as api, Api, Progress};
use nibiru_search_evm::EvmIndex;
use nibiru_search_store::{Fjall, Store};
use nibiru_search_types::{
    Attribute, BlockRecord, Error, Event, SearchStore, TxRecord,
};
use serde_json::json;
use tokio::sync::broadcast::{error::RecvError, Receiver};

use crate::Result;

const CACHE_BYTES: u64 = 64 << 20;
/// Blocks in one write while the index catches up.
const BATCH: i64 = 100;
/// The library joins its rows in windows of this many heights.
const WINDOW: i64 = 1_024;
/// Longest request to our own RPC server, for a block or a proof.
const BLOCK_TIME: Duration = Duration::from_secs(5);

/// Longest wait of a lookup for the block in progress.
const LOOKUP_TIME: Duration = Duration::from_secs(5);

pub struct Index {
    api: Api<Fjall>,
    blocks: Arc<Blocks>,
    /// The last height that both indexes have.
    indexed: AtomicI64,
    /// Nothing more is indexed.
    ended: AtomicBool,
}

impl Index {
    /// Opens the index in `dir` and brings it to the last block of `blocks`.
    /// `rpc` is where this node's RPC server will listen. It blocks.
    // shortcut: the servers wait until an empty index is filled, until a chain
    // is long enough that this takes minutes.
    pub fn open(
        dir: &Path,
        blocks: Arc<Blocks>,
        rpc: SocketAddr,
    ) -> Result<Self> {
        let state = blocks.state()?.ok_or("the node has no state")?;
        let last = state.last_block_height;
        std::fs::create_dir_all(dir)?;
        let store = Store::open_fjall(dir.join("tx"), CACHE_BYTES)?;
        let covered = store.coverage()?;
        if let Some((_, head)) = covered.last() {
            let ours = blocks.meta(*head as i64)?.map(|meta| meta.block_id.hash);
            let theirs = store.block_head(*head)?.map(|block| block.hash);
            // Without the block, the next one must still link to the index.
            let other = ours.is_some_and(|ours| {
                Some(&ours[..]) != theirs.as_ref().map(|hash| &hash[..])
            });
            if other || *head as i64 > last {
                return Err(format!(
                    "{}: block {head} of the index is not in the block store. \
                     Delete the index, and it is filled again",
                    dir.display()
                )
                .into());
            }
        }
        // Not always the first height of the chain: after state sync or pruning
        // the store starts later. The library would report the heights before
        // as missing in every search.
        let first_height = match (covered.first(), blocks.base()?) {
            (Some((first, _)), _) => *first,
            (None, 0) => state.initial_height.max(last + 1).try_into()?,
            (None, base) => base.try_into()?,
        };
        let evm =
            EvmIndex::open(dir.join("evm"), &state.chain_id, first_height)?;
        evm.verify(&covered, |height| {
            Ok(store.block_head(height)?.map(|block| block.hash))
        })?;

        // The library reads block bodies only over HTTP, for `block_search`
        // and for proofs.
        let ip = match rpc.ip() {
            IpAddr::V4(ip) if ip.is_unspecified() => Ipv4Addr::LOCALHOST.into(),
            IpAddr::V6(ip) if ip.is_unspecified() => Ipv6Addr::LOCALHOST.into(),
            ip => ip,
        };
        let url = format!("http://{}", SocketAddr::new(ip, rpc.port()));
        let index = Self {
            api: Api {
                store: Arc::new(store),
                evm: Arc::new(evm),
                node: api::Node::new(vec![url], BLOCK_TIME),
                progress: Arc::new(Progress::default()),
                first_height,
                // Only for the library's own `health`, which is not served.
                max_lag: 0,
            },
            blocks,
            indexed: AtomicI64::new(0),
            ended: AtomicBool::new(false),
        };
        index.catch_up()?;
        index.tidy()?;
        Ok(index)
    }

    /// Indexes every block until the executor is gone. `committed` must be
    /// older than the first block after `open`. It blocks.
    ///
    /// An error does not stop the node, as in Go. The index is left as it is,
    /// lookups fail at once, and the next start tries again.
    pub fn follow(&self, committed: Receiver<Arc<CommittedBlock>>) {
        /// Also ends the lookups' wait after a panic.
        struct Ended<'a>(&'a AtomicBool);
        impl Drop for Ended<'_> {
            fn drop(&mut self) {
                self.0.store(true, Ordering::Release);
            }
        }
        let _ended = Ended(&self.ended);
        if let Err(e) = self.index_blocks(committed) {
            eprintln!(
                "the transaction index stopped, and lookups of transactions \
                 fail until the next start: {e}"
            );
        }
    }

    /// The index is written after the node's state. A stop in between leaves it
    /// behind, and the next `open` reads what is missing from the block store.
    fn index_blocks(
        &self,
        mut committed: Receiver<Arc<CommittedBlock>>,
    ) -> Result<()> {
        loop {
            let block = match committed.blocking_recv() {
                Ok(block) => block,
                Err(RecvError::Lagged(_)) => {
                    self.catch_up()?;
                    continue;
                }
                Err(RecvError::Closed) => return Ok(()),
            };
            let header = &block.block.header;
            let head = self.head()?;
            if header.height <= head {
                continue;
            }
            if head > 0 && header.height > head + 1 {
                self.catch_up()?;
                continue;
            }
            self.api.progress.saw(header.height as u64);
            let (hash, txs) = (&block.id.hash, &block.block.txs);
            self.append(&[record(header, hash, txs, &block.results)?])?;
            if header.height % WINDOW == 0 {
                self.tidy()?;
            }
        }
    }

    /// The last indexed height, or 0.
    fn head(&self) -> Result<i64> {
        let covered = self.api.store.coverage()?;
        Ok(covered.last().map_or(0, |range| range.1 as i64))
    }

    /// Indexes what the block store has above the last indexed height.
    fn catch_up(&self) -> Result<()> {
        let blocks = &self.blocks;
        let last = blocks.state()?.map_or(0, |state| state.last_block_height);
        let (head, base) = (self.head()?, blocks.base()?);
        if head > 0 && base > head + 1 {
            return Err(format!(
                "the transaction index ends at block {head}, and the block \
                 store has pruned the blocks before {base}. Delete the index, \
                 and it starts there"
            )
            .into());
        }
        // The state can be ahead of an empty store, after state sync.
        let last = if base == 0 { 0 } else { last };
        let mut next = (head + 1).max(base);
        self.api.progress.saw(last as u64);
        while next <= last {
            let to = last.min(next + BATCH - 1);
            let load = |height| {
                let lost = || format!("block {height} is not in the store");
                let block = blocks.block(height)?.ok_or_else(lost)?;
                let results = blocks.results(height)?.ok_or_else(lost)?;
                record(&block.header, &block.hash(), &block.txs, &results)
            };
            self.append(&(next..=to).map(load).collect::<Result<Vec<_>>>()?)?;
            next = to + 1;
        }
        // The Ethereum index can be behind although the main one is not.
        self.fill_evm()
    }

    fn append(&self, blocks: &[BlockRecord]) -> Result<()> {
        self.api.store.append(blocks)?;
        self.fill_evm()
    }

    /// Fills the Ethereum index from the main one.
    fn fill_evm(&self) -> Result<()> {
        let (store, evm) = (&self.api.store, &self.api.evm);
        let skipped = evm.skipped().len();
        let load = |height| {
            let lost = || Error::Storage(format!("block {height} is missing"));
            store.block(height)?.ok_or_else(lost)
        };
        while evm.catch_up(&store.coverage()?, BATCH as u64, load)? > 0 {}
        self.indexed.store(self.head()?, Ordering::Release);
        let now = evm.skipped();
        if now.len() > skipped {
            eprintln!("Ethereum index: events that do not parse in {now:?}");
        }
        Ok(())
    }

    /// Waits until the index has the last stored block. Clients see a block
    /// first and then ask for its transactions, and cast gives up on `null`.
    fn wait(&self, deadline: Instant) -> Result<()> {
        let last = self.blocks.height()?;
        while self.indexed.load(Ordering::Acquire) < last {
            if self.ended.load(Ordering::Acquire) {
                return Err("the transaction index has stopped, see the \
                            node's log"
                    .into());
            }
            if Instant::now() >= deadline {
                return Err(format!("block {last} is not indexed yet").into());
            }
            std::thread::sleep(Duration::from_millis(1));
        }
        Ok(())
    }

    fn tidy(&self) -> Result<()> {
        while self.api.store.tidy()? {}
        Ok(())
    }
}

fn record(
    header: &Header,
    hash: &Bytes,
    txs: &[Bytes],
    results: &abci::ResponseFinalizeBlock,
) -> Result<BlockRecord> {
    // The first block has no parent.
    let parent = &header.last_block_id.hash;
    let parent_hash = match parent.is_empty() {
        true => [0; 32],
        false => parent[..].try_into()?,
    };
    if txs.len() != results.tx_results.len() {
        return Err(
            format!("block {}: results are missing", header.height).into()
        );
    }
    let tx = |(index, (bytes, ran)): (usize, (&Bytes, &abci::ExecTxResult))| {
        Ok(TxRecord {
            index: u32::try_from(index)?,
            hash: nibiru_node_rpc::tx_hash(bytes)[..].try_into()?,
            bytes: bytes.to_vec(),
            code: ran.code,
            codespace: ran.codespace.clone(),
            data: ran.data.to_vec(),
            log: ran.log.clone(),
            info: ran.info.clone(),
            gas_wanted: ran.gas_wanted,
            gas_used: ran.gas_used,
            events: ran.events.iter().map(event).collect(),
        })
    };
    let ran = txs.iter().zip(&results.tx_results).enumerate();
    Ok(BlockRecord {
        chain_id: String::from_utf8(header.chain_id.to_vec())?,
        height: u64::try_from(header.height)?,
        time_unix_nanos: header.time.unix_nanos().try_into()?,
        hash: hash[..].try_into()?,
        parent_hash,
        txs: ran.map(tx).collect::<Result<_>>()?,
        block_events: results.events.iter().map(event).collect(),
    })
}

fn event(event: &abci::Event) -> Event {
    let attribute = |a: &abci::EventAttribute| Attribute {
        key: a.key.clone(),
        value: a.value.clone(),
        index: a.index,
    };
    Event {
        kind: event.r#type.clone(),
        attributes: event.attributes.iter().map(attribute).collect(),
    }
}

fn abci_event(event: Event) -> abci::Event {
    let attribute = |a: Attribute| abci::EventAttribute {
        key: a.key,
        value: a.value,
        index: a.index,
    };
    abci::Event {
        r#type: event.kind,
        attributes: event.attributes.into_iter().map(attribute).collect(),
    }
}

fn failed(e: impl std::fmt::Display) -> nibiru_node_rpc::Error {
    nibiru_node_rpc::Error(e.to_string())
}

impl TxIndex for Index {
    fn tx(
        &self,
        hash: &[u8],
    ) -> nibiru_node_rpc::Result<Option<abci::TxResult>> {
        // No transaction has a hash of another length.
        let Ok(hash) = hash.try_into() else {
            return Ok(None);
        };
        self.wait(Instant::now() + LOOKUP_TIME).map_err(failed)?;
        let found = self.api.store.tx_by_hash(hash).map_err(failed)?;
        Ok(found.map(|(height, tx)| abci::TxResult {
            height: height as i64,
            index: tx.index,
            tx: tx.bytes.into(),
            result: Some(abci::ExecTxResult {
                code: tx.code,
                data: tx.data.into(),
                log: tx.log,
                info: tx.info,
                gas_wanted: tx.gas_wanted,
                gas_used: tx.gas_used,
                events: tx.events.into_iter().map(abci_event).collect(),
                codespace: tx.codespace,
            }),
        }))
    }

    fn height_of_eth_tx(
        &self,
        hash: &[u8; 32],
    ) -> nibiru_node_rpc::Result<Option<i64>> {
        self.wait(Instant::now() + LOOKUP_TIME).map_err(failed)?;
        let found = self.api.evm.receipt(hash).map_err(failed)?;
        Ok(found.map(|(receipt, _)| receipt.block_number as i64))
    }
}

impl Search for Index {
    fn call(
        &self,
        method: &str,
        args: &Args,
        deadline: Instant,
        cancelled: &AtomicBool,
    ) -> std::result::Result<String, Failure> {
        let args = if args.uri {
            api::Args::from_uri(args.values.clone())
        } else {
            // Each value is JSON already.
            let members: Vec<_> = args
                .values
                .iter()
                .map(|(name, value)| format!("{}:{value}", json!(name)))
                .collect();
            let object = format!("{{{}}}", members.join(","));
            let object = serde_json::value::RawValue::from_string(object)
                .map_err(|e| Failure::Params(e.to_string()))?;
            api::Args::from_json(Some(&object), &[]).map_err(Failure::Params)?
        };
        let check = || {
            if cancelled.load(Ordering::Relaxed) || Instant::now() >= deadline {
                return Err(Error::Query("context deadline exceeded".into()));
            }
            Ok(())
        };
        self.wait(deadline)
            .map_err(|e| Failure::Call(e.to_string()))?;
        let answer = self.api.call(method, &args, deadline, &check);
        answer.map_err(|e| match e {
            api::Failure::Params(why) => Failure::Params(why),
            api::Failure::Call(why) => Failure::Call(why),
        })
    }
}

#[cfg(test)]
#[path = "index_test.rs"]
mod tests;
