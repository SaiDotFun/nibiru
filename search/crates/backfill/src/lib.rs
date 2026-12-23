//! Fills a search store with the whole chain while following new blocks.
//!
//! The first start indexes the latest block as the boundary, and so does a start
//! after a long stop. From then on one job follows the live source upward from
//! the highest indexed block, and another fills history downward from the lowest
//! block joined to it.
//!
//! The store's coverage is the only checkpoint, so a process killed at any
//! point resumes by reading it. No block is written until its hash chain
//! reaches a block that is already indexed. To check that seam, the indexed
//! neighbor is fetched again and appended in the same batch: the store accepts
//! the same hash and rejects a different one, and then nothing in the batch is
//! committed.

mod export;

pub use export::{Export, ExportAndNode};

use nibiru_search_codec::gaps;
use nibiru_search_types::{
    BlockRecord, BlockSource, Error, Result, SearchStore,
};
use std::sync::atomic::{AtomicBool, Ordering::Relaxed};
use std::time::{Duration, Instant};

const MAX_BACKOFF: Duration = Duration::from_secs(30);

#[derive(Clone, Debug)]
pub struct Config {
    /// Blocks from any other chain stop the backfill.
    pub chain_id: String,
    /// Lowest height to index.
    pub first_height: u64,
    /// Heights committed together. History batches start at multiples of it, and
    /// each is held in memory until it is complete. The store writes one row per
    /// value for 1,024 heights, so other sizes make it rewrite rows later.
    pub batch: usize,
    /// Average limits for each source. Raise the history limit for an
    /// [`ExportAndNode`], which reads little from a running node.
    pub live_blocks_per_second: u32,
    pub history_blocks_per_second: u32,
    /// Wait between checks for a new block, and the first retry delay.
    pub poll: Duration,
}

impl Config {
    pub fn new(chain_id: impl Into<String>) -> Self {
        Config {
            chain_id: chain_id.into(),
            first_height: 1,
            batch: 1024,
            live_blocks_per_second: 50,
            history_blocks_per_second: 50,
            poll: Duration::from_millis(100),
        }
    }
}

/// Follows `live` and fills history from `archive` until `stop` is set.
///
/// `Error::Source` is passed to `report` and retried with backoff, forever: a
/// missing height is never skipped. Any other error, above all
/// `Error::Conflict`, stops both jobs and is returned.
///
/// This must be the only writer to `store`.
pub fn run<S: SearchStore + ?Sized>(
    store: &S,
    live: &mut (dyn BlockSource + Send),
    archive: &mut (dyn BlockSource + Send),
    config: &Config,
    stop: &AtomicBool,
    report: &(dyn Fn(&Error) + Sync),
) -> Result<()> {
    let halt = AtomicBool::new(false);
    let ctx = Ctx {
        config,
        stop,
        halt: &halt,
        report,
    };
    let mut live = Job::new(live, ctx, config.live_blocks_per_second);
    let mut archive = Job::new(archive, ctx, config.history_blocks_per_second);

    seed(store, &mut live)?;
    std::thread::scope(|scope| {
        let history = scope.spawn(|| {
            let mut guard = HaltOnFailure {
                halt: &halt,
                armed: true,
            };
            let result = fill(store, &mut archive);
            guard.armed = result.is_err();
            result
        });
        let followed = {
            let _guard = HaltOnFailure {
                halt: &halt,
                armed: true,
            };
            follow(store, &mut live)
        };
        let filled = history
            .join()
            .unwrap_or_else(|p| std::panic::resume_unwind(p));
        followed.and(filled)
    })
}

/// Stops the other job when this one fails or panics.
struct HaltOnFailure<'a> {
    halt: &'a AtomicBool,
    armed: bool,
}

impl Drop for HaltOnFailure<'_> {
    fn drop(&mut self) {
        if self.armed {
            self.halt.store(true, Relaxed);
        }
    }
}

#[derive(Clone, Copy)]
struct Ctx<'a> {
    config: &'a Config,
    stop: &'a AtomicBool,
    halt: &'a AtomicBool,
    report: &'a (dyn Fn(&Error) + Sync),
}

impl Ctx<'_> {
    fn stopped(&self) -> bool {
        self.stop.load(Relaxed) || self.halt.load(Relaxed)
    }

    fn sleep(&self, duration: Duration) {
        let end = Instant::now() + duration;
        while !self.stopped() {
            let left = end.saturating_duration_since(Instant::now());
            if left.is_zero() {
                return;
            }
            std::thread::sleep(left.min(Duration::from_millis(50)));
        }
    }
}

/// Spaces fetches so that the average stays under the limit.
struct Pacer {
    per_block: Duration,
    next: Instant,
}

impl Pacer {
    fn wait(&self, now: Instant) -> Duration {
        self.next.saturating_duration_since(now)
    }

    fn charge(&mut self, now: Instant, blocks: usize) {
        self.next = self.next.max(now) + self.per_block * blocks as u32;
    }
}

struct Job<'a> {
    source: &'a mut (dyn BlockSource + Send),
    ctx: Ctx<'a>,
    pacer: Pacer,
    failures: u32,
}

impl<'a> Job<'a> {
    fn new(
        source: &'a mut (dyn BlockSource + Send),
        ctx: Ctx<'a>,
        blocks_per_second: u32,
    ) -> Self {
        let per_block = Duration::from_secs(1) / blocks_per_second.max(1);
        Job {
            source,
            ctx,
            pacer: Pacer {
                per_block,
                next: Instant::now(),
            },
            failures: 0,
        }
    }

    /// Reports a source error and waits before the next try. Returns any other
    /// error.
    fn retry(&mut self, error: Error) -> Result<()> {
        if !matches!(error, Error::Source(_)) {
            return Err(error);
        }
        (self.ctx.report)(&error);
        let delay = self
            .ctx
            .config
            .poll
            .saturating_mul(1 << self.failures.min(20));
        self.failures += 1;
        self.ctx.sleep(delay.min(MAX_BACKOFF));
        Ok(())
    }

    /// Returns `None` when stopped.
    fn latest(&mut self) -> Result<Option<u64>> {
        while !self.ctx.stopped() {
            match self.source.latest() {
                Ok(height) => return Ok(Some(height)),
                Err(e) => self.retry(e)?,
            }
        }
        Ok(None)
    }

    /// Returns at least one block from `from`, linked to `parent` and to each
    /// other, or `None` when stopped.
    fn fetch(
        &mut self,
        from: u64,
        max: usize,
        parent: Option<[u8; 32]>,
    ) -> Result<Option<Vec<BlockRecord>>> {
        loop {
            self.ctx.sleep(self.pacer.wait(Instant::now()));
            if self.ctx.stopped() {
                return Ok(None);
            }
            let response = self.source.fetch(from, max);
            let cost =
                response.as_ref().map_or(max, |blocks| blocks.len().max(1));
            self.pacer.charge(Instant::now(), cost);
            match response.and_then(|b| {
                accept(b, &self.ctx.config.chain_id, from, max, parent)
            }) {
                Ok(blocks) => {
                    self.failures = 0;
                    return Ok(Some(blocks));
                }
                Err(e) => self.retry(e)?,
            }
        }
    }
}

/// Reduces a response to the linked run that starts at `from`. Order, repeats
/// and stray heights are harmless. Two versions of one height, a broken link
/// or another chain are conflicts.
fn accept(
    mut blocks: Vec<BlockRecord>,
    chain_id: &str,
    from: u64,
    max: usize,
    mut parent: Option<[u8; 32]>,
) -> Result<Vec<BlockRecord>> {
    blocks.sort_by_key(|b| b.height);
    let mut run: Vec<BlockRecord> = Vec::with_capacity(blocks.len().min(max));
    for block in blocks.into_iter().skip_while(|b| b.height < from) {
        if let Some(last) = run.last() {
            if last.height == block.height {
                if *last != block {
                    return Err(Error::Conflict(block.height));
                }
                continue;
            }
        }
        if run.len() == max || block.height != from + run.len() as u64 {
            break;
        }
        if block.chain_id != chain_id
            || parent.is_some_and(|p| p != block.parent_hash)
        {
            return Err(Error::Conflict(block.height));
        }
        if block
            .txs
            .iter()
            .enumerate()
            .any(|(i, tx)| tx.index as usize != i)
        {
            return Err(Error::Source(format!(
                "transactions out of order at height {}",
                block.height
            )));
        }
        parent = Some(block.hash);
        run.push(block);
    }
    if run.is_empty() {
        return Err(Error::Source(format!(
            "no block returned at height {from}"
        )));
    }
    Ok(run)
}

/// Indexes the latest block as the boundary if the store is empty or more than
/// a batch behind. After a long stop the live source may have pruned the
/// missing blocks, so they become history for the archive to fill.
fn seed<S: SearchStore + ?Sized>(store: &S, job: &mut Job) -> Result<()> {
    let top = store.coverage()?.last().map(|range| range.1);
    let first = job.ctx.config.first_height.max(1);
    while let Some(latest) = job.latest()? {
        if top.is_some_and(|t| latest <= t + job.ctx.config.batch as u64) {
            break;
        }
        if latest < first {
            job.ctx.sleep(job.ctx.config.poll);
            continue;
        }
        if let Some(block) = job.fetch(latest, 1, None)? {
            store.append(&block)?;
        }
        break;
    }
    Ok(())
}

/// Appends new blocks above the highest indexed one until stopped.
fn follow<S: SearchStore + ?Sized>(store: &S, job: &mut Job) -> Result<()> {
    let Some(&(_, mut top)) = store.coverage()?.last() else {
        return Ok(());
    };
    // Unknown after a restart, so the first fetch overlaps the indexed tip.
    let mut tip_hash = None;
    while let Some(latest) = job.latest()? {
        // A lagging replica may report less than what is indexed.
        if latest <= top {
            job.ctx.sleep(job.ctx.config.poll);
            continue;
        }
        let from = if tip_hash.is_some() { top + 1 } else { top };
        let max =
            (latest - from + 1).min(job.ctx.config.batch.max(1) as u64) as usize;
        let Some(blocks) = job.fetch(from, max, tip_hash)? else {
            break;
        };
        store.append(&blocks)?;
        if let Some(last) = blocks.last() {
            top = last.height;
            tip_hash = Some(last.hash);
        }
    }
    Ok(())
}

/// Fills every gap below the highest indexed range, newest first. Returns when
/// history is complete or the job is stopped.
fn fill<S: SearchStore + ?Sized>(store: &S, job: &mut Job) -> Result<()> {
    let batch = job.ctx.config.batch.max(1) as u64;
    let first = job.ctx.config.first_height.max(1);
    loop {
        let coverage = store.coverage()?;
        let top = coverage.last().map_or(0, |range| range.1);
        let Some((low, high)) = gaps(&coverage, first, top).next_back() else {
            return_freed_memory();
            return Ok(());
        };
        let mut from = low.max(high - high % batch);
        // Overlap the indexed block below the gap too.
        if from == low && low > first {
            from -= 1;
        }
        let end = high + 1;
        let mut blocks: Vec<BlockRecord> = Vec::new();
        while from <= end {
            let parent = blocks.last().map(|b| b.hash);
            let Some(run) =
                job.fetch(from, (end - from + 1) as usize, parent)?
            else {
                return Ok(());
            };
            from += run.len() as u64;
            blocks.extend(run);
        }
        store.append(&blocks)?;
    }
}

/// glibc keeps the memory that the batches used, about 180 MiB, for reuse. After
/// the last one there is none.
fn return_freed_memory() {
    #[cfg(all(target_os = "linux", target_env = "gnu"))]
    {
        extern "C" {
            fn malloc_trim(pad: usize) -> i32;
        }
        // SAFETY: glibc allows this call at any time and from any thread.
        unsafe { malloc_trim(0) };
    }
}

#[cfg(test)]
mod backfill_test;
#[cfg(test)]
mod kill_test;
