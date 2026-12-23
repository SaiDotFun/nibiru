//! Polling filters.
//!
//! A filter keeps only the next height to report. Each poll reads the blocks
//! since then, so filters hold no results, need no background task, and cost
//! nothing between polls.

use std::collections::HashMap;
use std::sync::{Arc, Mutex, MutexGuard};
use std::time::{Duration, Instant};

use alloy_primitives::{B256, U128};
use futures::{stream, StreamExt, TryStreamExt};
use nibiru_search_evm::Filter;
use serde_json::{json, Value};

use crate::api::{logs_array, EthApi};
use crate::error::{failed, Result};
use crate::params::{BlockRef, BlockTag, Blocks};

/// A filter nobody polls for this long is dropped.
const IDLE: Duration = Duration::from_secs(5 * 60);
/// Most blocks one poll reads. The next poll continues after them.
const MAX_BLOCKS: u64 = 1000;
const READ_AHEAD: usize = 16;

#[derive(Clone, Debug)]
enum Kind {
    Blocks,
    Txs,
    Logs(Blocks, Filter),
}

struct Entry {
    kind: Kind,
    /// Held during a poll, so two at once do not report a block twice.
    next: tokio::sync::Mutex<u64>,
    used: Mutex<Instant>,
}

pub struct Filters {
    cap: usize,
    entries: Mutex<HashMap<String, Arc<Entry>>>,
}

fn lock<T>(m: &Mutex<T>) -> MutexGuard<'_, T> {
    // No code panics while it holds one of these locks.
    m.lock().unwrap_or_else(|e| e.into_inner())
}

impl Filters {
    pub fn new(cap: usize) -> Self {
        Self {
            cap,
            entries: Mutex::default(),
        }
    }

    /// The filters still in use. Expired ones go first.
    fn live(&self) -> MutexGuard<'_, HashMap<String, Arc<Entry>>> {
        let mut entries = lock(&self.entries);
        entries.retain(|_, e| lock(&e.used).elapsed() < IDLE);
        entries
    }

    fn add(&self, kind: Kind, next: u64) -> Result<String> {
        let mut entries = self.live();
        if entries.len() >= self.cap {
            return Err(failed(
                "error creating filter: max limit reached",
            ));
        }
        let id = format!("{:#x}", U128::from_be_bytes(rand_id()));
        let entry = Entry {
            kind,
            next: next.into(),
            used: Instant::now().into(),
        };
        entries.insert(id.clone(), Arc::new(entry));
        Ok(id)
    }

    fn get(&self, id: &str) -> Result<Arc<Entry>> {
        let entry = self.live().get(id).cloned().ok_or_else(|| {
            failed(format!("filter {id} not found"))
        })?;
        *lock(&entry.used) = Instant::now();
        Ok(entry)
    }

    pub fn remove(&self, id: &str) -> bool {
        self.live().remove(id).is_some()
    }
}

/// Unguessable, because an ID is all it takes to poll or remove a filter.
fn rand_id() -> [u8; 16] {
    let random = B256::random();
    let mut id = [0; 16];
    id.copy_from_slice(&random[..16]);
    id
}

impl EthApi {
    async fn new_filter(&self, kind: Kind) -> Result<Value> {
        let next = self.head().await? + 1;
        Ok(json!(self.filters.add(kind, next)?))
    }

    pub(crate) async fn new_log_filter(
        &self,
        (blocks, filter): (Blocks, Filter),
    ) -> Result<Value> {
        self.new_filter(Kind::Logs(blocks, filter)).await
    }

    pub(crate) async fn new_block_filter(&self) -> Result<Value> {
        self.new_filter(Kind::Blocks).await
    }

    /// Like the Go node, this reports transactions once they are in a block.
    pub(crate) async fn new_tx_filter(&self) -> Result<Value> {
        self.new_filter(Kind::Txs).await
    }

    /// Everything a log filter matches in its own range, however often it was
    /// polled.
    pub(crate) async fn filter_logs(&self, id: &str) -> Result<Value> {
        match &self.filters.get(id)?.kind {
            Kind::Logs(blocks, filter) => {
                Ok(logs_array(&self.logs(*blocks, filter).await?))
            }
            _ => Err(failed(format!(
                "filter {id} is not a log filter"
            ))),
        }
    }

    pub(crate) async fn filter_changes(&self, id: &str) -> Result<Value> {
        let entry = self.filters.get(id)?;
        let mut next = entry.next.lock().await;
        let to = self.head().await?.min(*next + MAX_BLOCKS - 1);
        if to < *next {
            return Ok(json!([]));
        }
        let from = *next;
        let (found, after) = match &entry.kind {
            Kind::Blocks => {
                let hashes = self
                    .each_block(from, to, |height| async move {
                        let block = self.block_at(height).await?;
                        Ok(json!(block.hash))
                    })
                    .await?;
                (Value::Array(hashes), to + 1)
            }
            Kind::Txs => {
                let hashes: Vec<Vec<B256>> = self
                    .each_block(from, to, |height| async move {
                        let at = BlockRef::Tag(BlockTag::Number(height));
                        let receipts = self.view(at).await?.evm.receipts;
                        Ok(receipts.iter().map(|r| B256::new(r.tx_hash)).collect())
                    })
                    .await?;
                (json!(hashes.concat()), to + 1)
            }
            // Blocks are final, so nothing new appears in an old one.
            Kind::Logs(Blocks::Hash(_), _) => (json!([]), to + 1),
            Kind::Logs(Blocks::Range(first, last), filter) => {
                let from = from.max(first.height().unwrap_or(0));
                let last = to.min(last.height().unwrap_or(u64::MAX));
                let (logs, after) = self.scan_logs(from, last, filter).await?;
                let done = after > last;
                (logs_array(&logs), if done { to + 1 } else { after })
            }
        };
        *next = after;
        Ok(found)
    }

    async fn each_block<T, F>(
        &self,
        from: u64,
        to: u64,
        read: impl Fn(u64) -> F,
    ) -> Result<Vec<T>>
    where
        F: std::future::Future<Output = Result<T>>,
    {
        stream::iter(from..=to)
            .map(read)
            .buffered(READ_AHEAD)
            .try_collect()
            .await
    }
}
