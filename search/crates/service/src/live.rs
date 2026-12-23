//! New blocks from the node's block stream, with RPC behind it.
//!
//! RPC can serve a block only when the next one exists. The stream sends it as
//! soon as it is committed. A thread reads the stream, and RPC delivers every
//! height that the stream did not deliver in time. A stream that breaks, stalls
//! or skips a height therefore costs time, never a block.
//!
//! What RPC checks with the next header cannot be checked when a streamed block
//! arrives. `Confirm` compares each one with the same block from RPC later. The
//! index keeps the height from which on that is still to be done, so neither a
//! restart nor a start without the stream forgets a block.

use std::collections::VecDeque;
use std::path::PathBuf;
use std::sync::atomic::{AtomicBool, Ordering::Relaxed};
use std::sync::mpsc::{channel, Receiver, RecvTimeoutError, Sender};
use std::sync::{Arc, Mutex, MutexGuard, PoisonError};
use std::time::{Duration, Instant};

use nibiru_search_api::Progress;
use nibiru_search_feed::StreamSource;
use nibiru_search_store::{Engine, Store};
use nibiru_search_types::{
    BlockRecord, BlockSource, Error, Result, SearchStore,
};
use sha2::{Digest, Sha256};

/// Blocks the stream may be ahead of what RPC confirmed. Beyond that, blocks
/// come from RPC again.
pub const MAX_UNCONFIRMED: u64 = 100;
/// Most blocks taken from the stream at once.
const RUN: usize = 100;
/// How often waiting threads look at `stop` and at the height of the chain.
const STEP: Duration = Duration::from_millis(50);
/// Longest wait for a streamed block before the caller gets a turn. It may have
/// to end for a reason that is not known here.
const IDLE: Duration = Duration::from_secs(1);
/// The mark on disk moves up after this many blocks, or when none is left. One
/// that lags only means comparing some blocks twice.
const MARK_EVERY: u64 = 16;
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
        let checked = answer.and_then(|run| self.check(run)).map(|mut run| {
            let room = MAX_UNCONFIRMED.saturating_sub(self.confirm.waiting());
            run.truncate(room as usize);
            run
        });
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
        let asked_at = Instant::now();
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
            if self.stop.load(Relaxed) || asked_at.elapsed() >= IDLE {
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
            // Before the caller stores them.
            self.confirm.add(from, from + run.len() as u64 - 1)?;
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

/// RPC as the live source, for an index that still has blocks to confirm.
pub struct Confirming<R>(pub R, pub Confirm);

impl<R: BlockSource> BlockSource for Confirming<R> {
    fn latest(&mut self) -> Result<u64> {
        self.1.failed()?;
        self.0.latest()
    }

    fn fetch(&mut self, from: u64, max: usize) -> Result<Vec<BlockRecord>> {
        self.0.fetch(from, max)
    }
}

/// Compares indexed blocks that came from the stream with the same blocks from
/// RPC, which have passed every check against the next header.
#[derive(Clone)]
pub struct Confirm(Arc<dyn Marked>);

/// The comparison without the type of its store.
trait Marked: Send + Sync {
    fn add(&self, first: u64, last: u64) -> Result<()>;
    fn waiting(&self) -> u64;
    fn failed(&self) -> Result<()>;
}

struct Shared<E> {
    store: Arc<Store<E>>,
    /// Lowest and highest height that may still be unconfirmed.
    open: Mutex<Option<(u64, u64)>>,
    failed: Mutex<Option<Failure>>,
}

/// Why indexing must stop. The mark on disk stays, so the next start finds the
/// same block again.
#[derive(Clone)]
enum Failure {
    Differs(u64),
    Pruned(u64),
    Store(String),
}

impl Failure {
    fn error(self) -> Error {
        match self {
            Failure::Differs(height) => Error::Conflict(height),
            Failure::Pruned(height) => Error::Storage(format!(
                "block {height} came from the block stream, and no node has it \
                 any more to confirm it. Set --archive to a node that has it, or \
                 delete the index"
            )),
            Failure::Store(e) => Error::Storage(e),
        }
    }
}

/// Opens an RPC source. It is tried until it works.
pub type Connect<R> = Box<dyn Fn() -> Result<R> + Send>;

impl Confirm {
    /// Continues the comparison from the mark in the store, in the background
    /// and until `stop` is set. `sources` are asked in order, the later ones only
    /// for blocks that the ones before have pruned.
    pub fn start<E: Engine + 'static, R: BlockSource + 'static>(
        store: Arc<Store<E>>,
        sources: Vec<Connect<R>>,
        stop: Arc<AtomicBool>,
    ) -> Result<Self> {
        let top = store.coverage()?.last().map_or(0, |range| range.1);
        let open = match store.unconfirmed()? {
            Some(mark) if mark <= top => {
                eprintln!(
                    "block stream: confirming blocks {mark} to {top} over RPC"
                );
                Some((mark, top))
            }
            // The process ended before it stored the block.
            Some(_) => {
                store.set_unconfirmed(None)?;
                None
            }
            None => None,
        };
        let shared = Arc::new(Shared {
            store,
            open: Mutex::new(open),
            failed: Mutex::default(),
        });
        let confirm = Confirm(shared.clone());
        std::thread::spawn(move || {
            let sources = sources.into_iter().map(|open| (open, None)).collect();
            if let Err(failure) = shared.run(sources, &stop) {
                eprintln!("block stream: {}", failure.clone().error());
                *lock(&shared.failed) = Some(failure);
            }
        });
        Ok(confirm)
    }

    /// Notes that these blocks from the stream are about to be stored. Returns
    /// once that is on disk.
    pub fn add(&self, first: u64, last: u64) -> Result<()> {
        self.0.add(first, last)
    }

    fn waiting(&self) -> u64 {
        self.0.waiting()
    }

    /// The index holds a block that is wrong or cannot be confirmed.
    fn failed(&self) -> Result<()> {
        self.0.failed()
    }
}

impl<E: Engine> Marked for Shared<E> {
    fn add(&self, first: u64, last: u64) -> Result<()> {
        let mut open = lock(&self.open);
        let low = match *open {
            Some((low, _)) => low,
            None => {
                self.store.set_unconfirmed(Some(first))?;
                first
            }
        };
        *open = Some((low, last));
        Ok(())
    }

    fn waiting(&self) -> u64 {
        lock(&self.open).map_or(0, |(low, high)| high - low + 1)
    }

    fn failed(&self) -> Result<()> {
        lock(&self.failed)
            .clone()
            .map_or(Ok(()), |f| Err(f.error()))
    }
}

type Sources<R> = Vec<(Connect<R>, Option<R>)>;

impl<E: Engine> Shared<E> {
    fn run<R: BlockSource>(
        &self,
        mut sources: Sources<R>,
        stop: &AtomicBool,
    ) -> std::result::Result<(), Failure> {
        let broken = |e: Error| Failure::Store(e.to_string());
        while !stop.load(Relaxed) {
            let Some((height, _)) = *lock(&self.open) else {
                std::thread::sleep(STEP);
                continue;
            };
            let covered = self.store.coverage().map_err(broken)?;
            let next = match covered.iter().find(|range| range.1 >= height) {
                // Not stored yet.
                None => {
                    std::thread::sleep(STEP);
                    continue;
                }
                // A gap. RPC fills it, with every check.
                Some(range) if range.0 > height => range.0,
                Some(_) => {
                    let stored = self.store.block(height).map_err(broken)?;
                    let stored = stored.ok_or_else(|| {
                        Failure::Store(format!(
                            "covered block {height} is missing"
                        ))
                    })?;
                    if !compare(&mut sources, &stored, stop)? {
                        return Ok(());
                    }
                    height + 1
                }
            };
            self.confirmed_below(next).map_err(broken)?;
        }
        Ok(())
    }

    fn confirmed_below(&self, next: u64) -> Result<()> {
        let mut open = lock(&self.open);
        let Some((_, high)) = *open else {
            return Ok(());
        };
        if next > high {
            self.store.set_unconfirmed(None)?;
            *open = None;
        } else {
            if next.is_multiple_of(MARK_EVERY) {
                self.store.set_unconfirmed(Some(next))?;
            }
            *open = Some((next, high));
        }
        Ok(())
    }
}

fn lock<T>(mutex: &Mutex<T>) -> MutexGuard<'_, T> {
    mutex.lock().unwrap_or_else(PoisonError::into_inner)
}

/// Waits until a source has the block and compares it. Returns `false` when
/// stopped.
fn compare<R: BlockSource>(
    sources: &mut Sources<R>,
    stored: &BlockRecord,
    stop: &AtomicBool,
) -> std::result::Result<bool, Failure> {
    let height = stored.height;
    let mut failures = 0;
    let mut conflicts = 0;
    let mut from = 0;
    while !stop.load(Relaxed) {
        let Some((connect, source)) = sources.get_mut(from) else {
            return Err(Failure::Pruned(height));
        };
        let found = match source {
            Some(source) => source.fetch(height, 1),
            None => connect().map(|opened| {
                *source = Some(opened);
                Vec::new()
            }),
        };
        let pause = match found.as_deref() {
            Ok([block, ..]) if block == stored => return Ok(true),
            Ok([_, ..]) => return Err(Failure::Differs(height)),
            Ok([]) => POLL,
            // One bad reply can look like a conflict.
            Err(Error::Conflict(_)) if conflicts > 0 => {
                return Err(Failure::Differs(height))
            }
            Err(Error::Conflict(_)) => {
                conflicts += 1;
                POLL
            }
            Err(e) if e.to_string().contains("lowest height is") => {
                from += 1;
                Duration::ZERO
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
    Ok(false)
}

#[cfg(test)]
#[path = "live_test.rs"]
mod tests;
