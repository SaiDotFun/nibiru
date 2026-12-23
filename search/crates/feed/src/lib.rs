//! Committed blocks from a CometBFT node: [`RpcSource`] over its public RPC,
//! [`StreamSource`] over a Unix socket on the same host.
//!
//! `RpcSource` publishes height H only once block H+1 is known and commits to
//! H's hash, transactions' results and app hash. New blocks come from the
//! WebSocket after `follow`; everything else is read from `/block` and
//! `/block_results`. The node is trusted for what no commitment covers: the
//! header fields themselves, logs, codespaces and events.

mod decode;
#[cfg(test)]
mod feed_test;
mod frame;
mod hash;
mod live;
mod rpc;
mod stream;

pub use frame::Frame;
pub use live::LiveStatus;
pub use stream::StreamSource;

use decode::{Block, Header};
use live::Live;
use nibiru_search_types::{BlockRecord, BlockSource, Error, Result};
use rpc::Client;
use std::collections::BTreeMap;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

/// Most blocks one `fetch` returns, which bounds its memory.
pub const MAX_RUN: usize = 256;

#[derive(Clone, Debug)]
pub struct Options {
    /// Heights read at the same time over HTTP.
    pub concurrency: usize,
    /// Tries per request, and the wait before the second one. It doubles.
    pub attempts: u32,
    pub backoff: Duration,
    pub timeout: Duration,
    /// How long `wait` trusts a quiet WebSocket before asking the node.
    pub poll: Duration,
    /// How long a WebSocket may deliver no block before it is replaced.
    pub silence: Duration,
}

impl Default for Options {
    fn default() -> Self {
        Options {
            concurrency: 4,
            attempts: 5,
            backoff: Duration::from_millis(250),
            timeout: Duration::from_secs(30),
            poll: Duration::from_secs(3),
            silence: Duration::from_secs(30),
        }
    }
}

pub struct RpcSource {
    client: Client,
    url: String,
    options: Options,
    chain_id: String,
    base64_events: bool,
    live: Arc<Live>,
    following: bool,
}

impl RpcSource {
    /// `url` is the RPC root, such as `https://rpc.archive.nibiru.fi`.
    pub fn connect(url: &str, options: Options) -> Result<Self> {
        let client =
            Client::new(url, options.attempts, options.backoff, options.timeout);
        let status = client.status()?;
        let live = Arc::new(Live::default());
        live.raise_tip(status.height);
        Ok(RpcSource {
            client,
            url: url.trim_end_matches('/').to_string(),
            options,
            chain_id: status.chain_id,
            base64_events: status.base64_events,
            live,
            following: false,
        })
    }

    pub fn chain_id(&self) -> &str {
        &self.chain_id
    }

    /// Subscribes to new blocks in the background until the source is dropped.
    pub fn follow(&mut self) -> Result<()> {
        if self.following {
            return Ok(());
        }
        let rest = self.url.strip_prefix("http").ok_or_else(|| {
            Error::Source(format!("not an HTTP URL: {}", self.url))
        })?;
        let url = format!("ws{rest}/websocket");
        let (live, chain_id) = (self.live.clone(), self.chain_id.clone());
        let (backoff, silence) = (self.options.backoff, self.options.silence);
        std::thread::Builder::new()
            .name("search-feed".into())
            .spawn(move || live.run(&url, &chain_id, backoff, silence))
            .map_err(|e| Error::Source(e.to_string()))?;
        self.following = true;
        Ok(())
    }

    pub fn live_status(&self) -> LiveStatus {
        self.live.lock().status.clone()
    }

    /// Blocks until `height` can be fetched or `timeout` passes, and returns
    /// the latest height that can be. Without `follow` it polls the node.
    pub fn wait(&self, height: u64, timeout: Duration) -> Result<u64> {
        let deadline = Instant::now() + timeout;
        loop {
            let left = deadline.saturating_duration_since(Instant::now());
            let step = left.min(self.options.poll);
            let state = self.live.lock();
            let (state, _) = self
                .live
                .changed
                .wait_timeout_while(state, step, |s| s.tip <= height)
                .unwrap_or_else(|e| e.into_inner());
            let mut tip = state.tip;
            drop(state);
            if tip <= height {
                tip = self.refresh_tip()?;
            }
            if tip > height || Instant::now() >= deadline {
                return Ok(tip.saturating_sub(1));
            }
        }
    }

    fn refresh_tip(&self) -> Result<u64> {
        let status = self.client.status()?;
        if status.chain_id != self.chain_id {
            return Err(Error::Source(format!(
                "node changed from chain {} to {}",
                self.chain_id, status.chain_id
            )));
        }
        Ok(self.live.raise_tip(status.height))
    }

    /// Reads `from..=last` with bodies and the header of `last + 1`. Stops
    /// handing out heights at the first failure, so what is missing from the
    /// result is always above what failed.
    fn read(
        &self,
        from: u64,
        last: u64,
    ) -> (BTreeMap<u64, Result<Block>>, Option<Result<Header>>) {
        let mut blocks = BTreeMap::new();
        let mut next = None;
        {
            let mut state = self.live.lock();
            for height in from..=last {
                if let Some(block) = state.remove(height) {
                    blocks.insert(height, Ok(block));
                }
            }
            // Stays in the buffer: the next fetch starts there.
            if let Some(block) = state.get(last + 1) {
                next = Some(Ok(block.header.clone()));
            }
        }
        let missing: Vec<u64> =
            (from..=last).filter(|h| !blocks.contains_key(h)).collect();
        let jobs = missing.len() as u64 + u64::from(next.is_none());
        let job = AtomicU64::new(0);
        let failed = AtomicBool::new(false);
        let done = Mutex::new((blocks, next));
        std::thread::scope(|scope| {
            for _ in 0..(self.options.concurrency.max(1) as u64).min(jobs) {
                scope.spawn(|| {
                    while !failed.load(Ordering::Relaxed) {
                        let i = job.fetch_add(1, Ordering::Relaxed);
                        if i >= jobs {
                            return;
                        }
                        if let Some(&height) = missing.get(i as usize) {
                            let block =
                                self.client.block(height, self.base64_events);
                            failed.fetch_or(block.is_err(), Ordering::Relaxed);
                            done.lock()
                                .expect("reader panicked")
                                .0
                                .insert(height, block);
                        } else {
                            let header = self.client.header(last + 1);
                            failed.fetch_or(header.is_err(), Ordering::Relaxed);
                            done.lock().expect("reader panicked").1 =
                                Some(header);
                        }
                    }
                });
            }
        });
        done.into_inner().expect("reader panicked")
    }

    fn check(&self, block: Block, next: &Header) -> Result<BlockRecord> {
        for header in [&block.header, next] {
            if header.chain_id != self.chain_id {
                return Err(decode::source(header.height, "from another chain"));
            }
        }
        block.link(next)
    }
}

impl BlockSource for RpcSource {
    /// The highest height whose successor exists, so one below the node's tip.
    fn latest(&mut self) -> Result<u64> {
        Ok(self.refresh_tip()?.saturating_sub(1))
    }

    /// Returns an empty run when `from` cannot be published yet. When a later
    /// height fails, returns the blocks before it; the next call reports the
    /// error if it persists.
    fn fetch(&mut self, from: u64, max: usize) -> Result<Vec<BlockRecord>> {
        if from == 0 {
            return Err(Error::Source("heights start at 1".into()));
        }
        let mut tip = self.live.lock().tip;
        if tip <= from {
            tip = self.refresh_tip()?;
        }
        if max == 0 || tip <= from {
            return Ok(Vec::new());
        }
        let last = (from + max.min(MAX_RUN) as u64 - 1).min(tip - 1);
        let (mut blocks, mut next) = self.read(from, last);

        let mut run = Vec::with_capacity((last - from + 1) as usize);
        for height in from..=last {
            let linked = (|| {
                let missing = || decode::source(height, "not read");
                let block =
                    blocks.remove(&height).unwrap_or_else(|| Err(missing()))?;
                if height == last {
                    let header =
                        next.take().unwrap_or_else(|| Err(missing()))?;
                    return self.check(block, &header);
                }
                match blocks.get(&(height + 1)) {
                    Some(Ok(next)) => self.check(block, &next.header),
                    Some(Err(_)) => {
                        Err(blocks.remove(&(height + 1)).unwrap().unwrap_err())
                    }
                    None => Err(missing()),
                }
            })();
            match linked {
                Ok(record) => run.push(record),
                Err(error) => {
                    // Read both sides of the failed link again over HTTP.
                    self.live.lock().remove(last + 1);
                    return if run.is_empty() { Err(error) } else { Ok(run) };
                }
            }
        }
        Ok(run)
    }
}

impl Drop for RpcSource {
    fn drop(&mut self) {
        self.live.stop.store(true, Ordering::Relaxed);
    }
}
