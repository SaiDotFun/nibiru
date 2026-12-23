//! New blocks from the node's block stream, with RPC behind it.
//!
//! RPC can serve a block only when the next one exists. The stream sends it as
//! soon as it is committed. A thread reads the stream, and RPC delivers every
//! height that the stream did not deliver in time. A stream that breaks, stalls
//! or skips a height therefore costs time, never a block.
//!
//! What RPC checks with the next header cannot be checked when a streamed block
//! arrives. `Confirm` compares each one with the same block from RPC later.

use std::collections::VecDeque;
use std::path::PathBuf;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering::Relaxed};
use std::sync::mpsc::{channel, Receiver, RecvTimeoutError, Sender};
use std::sync::Arc;
use std::time::{Duration, Instant};

use nibiru_search_api::Progress;
use nibiru_search_codec::encode_block;
use nibiru_search_feed::StreamSource;
use nibiru_search_types::{BlockRecord, BlockSource, Error, Result};
use sha2::{Digest, Sha256};

/// Blocks the stream may be ahead of what RPC confirmed. Beyond that, blocks
/// come from RPC again.
pub const MAX_UNCONFIRMED: u64 = 100;
/// Most blocks taken from the stream at once.
const RUN: usize = 100;
/// How often waiting threads look at `stop` and at the height of the chain.
const STEP: Duration = Duration::from_millis(50);
/// How often `Confirm` asks RPC for a block that it does not have yet.
const POLL: Duration = Duration::from_millis(250);

type Hash = [u8; 32];

/// How long the stream may be late, and the wait before it is tried again.
#[derive(Clone, Copy)]
pub struct Patience {
    pub late: Duration,
    pub retry: Duration,
}

impl Default for Patience {
    fn default() -> Self {
        Patience {
            late: Duration::from_secs(1),
            retry: Duration::from_secs(5),
        }
    }
}

/// The live source of the backfill when a stream is configured.
pub struct LiveSource<R> {
    rpc: R,
    chain_id: String,
    patience: Patience,
    /// Holds the height of the newest block that RPC can serve.
    progress: Arc<Progress>,
    confirm: Confirm,
    stop: Arc<AtomicBool>,

    requests: Sender<u64>,
    answers: Receiver<Result<Vec<BlockRecord>>>,
    /// Whether the reader still works on a request.
    asked: bool,
    retry_at: Instant,
    /// Whether new blocks are expected from the stream.
    streaming: bool,
    /// Whether the log says that RPC is in use, and why.
    told: bool,
    /// Since when RPC has the height that the stream has not delivered.
    late_since: Option<Instant>,
    /// Checked blocks from the stream that follow `last`.
    ready: VecDeque<BlockRecord>,
    /// The last block that `fetch` returned.
    last: Option<(u64, Hash)>,
}

impl<R: BlockSource> LiveSource<R> {
    pub fn new(
        rpc: R,
        socket: PathBuf,
        chain_id: String,
        patience: Patience,
        progress: Arc<Progress>,
        confirm: Confirm,
        stop: Arc<AtomicBool>,
    ) -> Self {
        let (requests, wanted) = channel();
        let (results, answers) = channel();
        let stream = StreamSource::new(socket, chain_id.clone(), STEP);
        let stopped = stop.clone();
        // Detached: a stuck stream must not hold up the end of the process.
        std::thread::spawn(move || read(stream, &wanted, &results, &stopped));
        LiveSource {
            rpc,
            chain_id,
            patience,
            progress,
            confirm,
            stop,
            requests,
            answers,
            asked: false,
            retry_at: Instant::now(),
            streaming: false,
            told: false,
            late_since: None,
            ready: VecDeque::new(),
            last: None,
        }
    }

    /// Takes what the stream delivered. Returns whether new blocks are ready.
    fn take(&mut self, answer: Result<Vec<BlockRecord>>) -> bool {
        self.asked = false;
        let checked = answer.and_then(|run| self.check(run));
        match checked {
            Ok(run) => {
                self.ready = run.into();
                if let (Some(first), false) =
                    (self.ready.front(), self.streaming)
                {
                    eprintln!(
                        "block stream: in use from height {}",
                        first.height
                    );
                    self.streaming = true;
                    self.told = false;
                }
            }
            Err(e) => self.leave(&e.to_string()),
        }
        !self.ready.is_empty()
    }

    /// Continues over RPC and tries the stream again later.
    fn leave(&mut self, why: &str) {
        self.retry_at = Instant::now() + self.patience.retry;
        self.streaming = false;
        if !std::mem::replace(&mut self.told, true) {
            let next = self.last.map_or(0, |(height, _)| height + 1);
            eprintln!(
                "block stream: {why}. Continuing over RPC from height {next}"
            );
        }
    }

    /// Drops blocks that RPC delivered meanwhile and checks the others: chain,
    /// order, parent hashes and transaction hashes.
    fn check(&self, mut run: Vec<BlockRecord>) -> Result<Vec<BlockRecord>> {
        let Some((mut height, mut parent)) = self.last else {
            return Ok(vec![]);
        };
        run.retain(|block| block.height > height);
        for block in &run {
            let bad = |what: &str| {
                Error::Source(format!("block {}: {what}", block.height))
            };
            height += 1;
            if block.height != height {
                return Err(bad(&format!("sent instead of {height}")));
            }
            if block.chain_id != self.chain_id {
                return Err(bad("from another chain"));
            }
            if block.parent_hash != parent {
                return Err(bad("does not follow the block before it"));
            }
            for (i, tx) in block.txs.iter().enumerate() {
                if tx.index as usize != i
                    || tx.hash != Hash::from(Sha256::digest(&tx.bytes))
                {
                    return Err(bad(&format!(
                        "transaction {i} has a wrong index or hash"
                    )));
                }
            }
            parent = block.hash;
        }
        Ok(run)
    }

    /// Whether RPC has had the next block for longer than the stream may take.
    fn late(&mut self, next: u64) -> bool {
        if self.progress.latest.load(Relaxed) < next {
            self.late_since = None;
            return false;
        }
        self.late_since.get_or_insert_with(Instant::now).elapsed()
            >= self.patience.late
    }
}

impl<R: BlockSource> BlockSource for LiveSource<R> {
    /// While the stream works, this waits for its next block. Otherwise it
    /// answers as RPC does.
    fn latest(&mut self) -> Result<u64> {
        loop {
            self.confirm.failed()?;
            if let Some(block) = self.ready.back() {
                return Ok(block.height);
            }
            // The first block comes from RPC. It is joined to the index there.
            let Some((last, _)) = self.last else {
                return self.rpc.latest();
            };
            if self.confirm.waiting() >= MAX_UNCONFIRMED {
                self.leave("RPC has not confirmed the last blocks");
            }
            if !self.streaming && Instant::now() < self.retry_at {
                return self.rpc.latest();
            }
            if !self.asked {
                self.asked = self.requests.send(last + 1).is_ok();
            }
            let wait = if self.streaming { STEP } else { Duration::ZERO };
            match self.answers.recv_timeout(wait) {
                Ok(answer) => {
                    if self.take(answer) {
                        continue;
                    }
                }
                Err(RecvTimeoutError::Timeout) => {}
                Err(RecvTimeoutError::Disconnected) => {
                    self.leave("its reader ended")
                }
            }
            if !self.streaming {
                return self.rpc.latest();
            }
            if self.stop.load(Relaxed) {
                return Ok(last);
            }
            if self.late(last + 1) {
                self.leave("it is behind RPC");
                // The next request makes the reader connect again.
                self.asked = false;
            }
        }
    }

    fn fetch(&mut self, from: u64, max: usize) -> Result<Vec<BlockRecord>> {
        let streamed =
            self.ready.front().is_some_and(|block| block.height == from);
        let run: Vec<_> = if streamed {
            let run: Vec<_> =
                self.ready.drain(..max.min(self.ready.len())).collect();
            run.iter().for_each(|block| self.confirm.add(block));
            run
        } else {
            self.rpc.fetch(from, max)?
        };
        if let Some(block) = run.last() {
            self.last = Some((block.height, block.hash));
            self.late_since = None;
            // The backfill reads its newest block again after a start, so
            // blocks that still follow are kept.
            self.ready.retain(|next| next.height > block.height);
            if self
                .ready
                .front()
                .is_some_and(|next| next.parent_hash != block.hash)
            {
                self.ready.clear();
            }
        }
        Ok(run)
    }
}

/// Answers each request with the next blocks of the stream, or with an error.
fn read(
    mut stream: StreamSource,
    wanted: &Receiver<u64>,
    results: &Sender<Result<Vec<BlockRecord>>>,
    stop: &AtomicBool,
) {
    for mut from in wanted {
        let answer = loop {
            if stop.load(Relaxed) {
                return;
            }
            // A later request replaces one that got no answer.
            from = wanted.try_iter().last().unwrap_or(from);
            match stream.fetch(from, RUN) {
                Ok(run) if run.is_empty() => {}
                answer => break answer,
            }
        };
        if results.send(answer).is_err() {
            return;
        }
    }
}

/// Compares blocks from the stream with the same blocks from RPC, which have
/// passed every check against the next header.
#[derive(Clone)]
pub struct Confirm(Arc<Shared>);

struct Shared {
    queue: Sender<(u64, Hash)>,
    waiting: AtomicU64,
    /// The first height that differs, or zero.
    failed: AtomicU64,
}

impl Confirm {
    /// Compares in the background until `stop` is set. `connect` opens the RPC
    /// source and is tried until it works.
    pub fn start<R: BlockSource>(
        connect: impl Fn() -> Result<R> + Send + 'static,
        stop: Arc<AtomicBool>,
    ) -> Self {
        let (queue, blocks) = channel();
        let shared = Arc::new(Shared {
            queue,
            waiting: AtomicU64::new(0),
            failed: AtomicU64::new(0),
        });
        let confirm = Confirm(shared);
        let handle = confirm.clone();
        std::thread::spawn(move || {
            let mut rpc = None;
            for (height, digest) in blocks {
                let Some(same) =
                    compare(&connect, &mut rpc, height, digest, &stop)
                else {
                    return;
                };
                if !same {
                    eprintln!("block stream: block {height} differs from the one RPC has");
                    handle.0.failed.store(height, Relaxed);
                    return;
                }
                handle.0.waiting.fetch_sub(1, Relaxed);
            }
        });
        confirm
    }

    pub fn add(&self, block: &BlockRecord) {
        self.0.waiting.fetch_add(1, Relaxed);
        // The other side ends only when the service does.
        let _ = self.0.queue.send((block.height, digest(block)));
    }

    fn waiting(&self) -> u64 {
        self.0.waiting.load(Relaxed)
    }

    /// The index already holds a block that differs, so indexing must stop.
    fn failed(&self) -> Result<()> {
        match self.0.failed.load(Relaxed) {
            0 => Ok(()),
            height => Err(Error::Conflict(height)),
        }
    }
}

fn digest(block: &BlockRecord) -> Hash {
    Sha256::digest(encode_block(block)).into()
}

/// Waits until RPC has the block. Returns `None` when stopped.
fn compare<R: BlockSource>(
    connect: &impl Fn() -> Result<R>,
    rpc: &mut Option<R>,
    height: u64,
    wanted: Hash,
    stop: &AtomicBool,
) -> Option<bool> {
    let mut failures = 0;
    let mut conflicts = 0;
    while !stop.load(Relaxed) {
        let found = match rpc {
            Some(source) => source.fetch(height, 1),
            None => connect().map(|source| {
                *rpc = Some(source);
                Vec::new()
            }),
        };
        let pause = match found.as_deref() {
            Ok([block, ..]) => return Some(digest(block) == wanted),
            Ok([]) => POLL,
            // One bad reply can look like a conflict.
            Err(Error::Conflict(_)) if conflicts > 0 => return Some(false),
            Err(Error::Conflict(_)) => {
                conflicts += 1;
                POLL
            }
            // Only blocks from before a restart are old enough for this.
            Err(e) if e.to_string().contains("lowest height is") => {
                eprintln!("block stream: the node pruned block {height} before it was confirmed");
                return Some(true);
            }
            Err(e) => {
                eprintln!(
                    "block stream: cannot confirm block {height} yet: {e}"
                );
                failures += 1;
                POLL * failures.min(20)
            }
        };
        std::thread::sleep(pause);
    }
    None
}

#[cfg(test)]
#[path = "live_test.rs"]
mod tests;
