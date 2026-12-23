use super::*;
use nibiru_search_types::{Attribute, Event, Position, TxRecord};
use std::collections::BTreeMap;
use std::sync::atomic::{AtomicU64, AtomicUsize};
use std::sync::Mutex;

const CHAIN: &str = "test-1";

/// xorshift64*
pub(crate) struct Rng(pub u64);

impl Rng {
    pub fn below(&mut self, n: u64) -> u64 {
        self.0 ^= self.0 >> 12;
        self.0 ^= self.0 << 25;
        self.0 ^= self.0 >> 27;
        (self.0.wrapping_mul(0x2545_F491_4F6C_DD1D) >> 33) % n
    }
}

fn block_hash(fork: u8, height: u64) -> [u8; 32] {
    let mut hash = [fork; 32];
    hash[..8].copy_from_slice(&height.to_be_bytes());
    hash
}

pub(crate) fn block(fork: u8, height: u64) -> BlockRecord {
    let event = |value: String| Event {
        kind: "transfer".into(),
        attributes: vec![Attribute {
            key: "amount".into(),
            value,
            index: true,
        }],
    };
    let txs = (0..(height % 4) as u32)
        .map(|index| TxRecord {
            index,
            hash: block_hash(index as u8 + 100, height),
            bytes: vec![index as u8; 20],
            code: index % 2,
            codespace: String::new(),
            data: vec![],
            log: String::new(),
            info: String::new(),
            gas_wanted: 10,
            gas_used: 9,
            events: vec![event(format!("{height}/{index}"))],
        })
        .collect();
    BlockRecord {
        chain_id: CHAIN.into(),
        height,
        time_unix_nanos: height as i64,
        hash: block_hash(fork, height),
        parent_hash: block_hash(fork, height - 1),
        txs,
        block_events: vec![event(height.to_string())],
    }
}

/// Keeps blocks as the durable part of the store. It can fail one append,
/// before or after the commit, as a kill at that moment would.
#[derive(Default)]
pub(crate) struct Store {
    blocks: Mutex<BTreeMap<u64, BlockRecord>>,
    appends: AtomicUsize,
    kill_at: Option<(usize, bool)>,
}

impl Store {
    pub(crate) fn with(blocks: impl IntoIterator<Item = BlockRecord>) -> Self {
        let blocks = blocks.into_iter().map(|b| (b.height, b)).collect();
        Store {
            blocks: Mutex::new(blocks),
            ..Default::default()
        }
    }

    fn restart(self, kill_at: Option<(usize, bool)>) -> Self {
        Store {
            blocks: self.blocks,
            kill_at,
            ..Default::default()
        }
    }

    pub(crate) fn assert_holds(&self, low: u64, high: u64) {
        let blocks = self.blocks.lock().unwrap();
        assert!(blocks
            .values()
            .eq((low..=high).map(|h| block(0, h)).collect::<Vec<_>>().iter()));
    }
}

impl SearchStore for Store {
    fn coverage(&self) -> Result<Vec<(u64, u64)>> {
        let mut ranges: Vec<(u64, u64)> = vec![];
        for &h in self.blocks.lock().unwrap().keys() {
            match ranges.last_mut() {
                Some(last) if last.1 + 1 == h => last.1 = h,
                _ => ranges.push((h, h)),
            }
        }
        Ok(ranges)
    }

    fn append(&self, new: &[BlockRecord]) -> Result<()> {
        let mut blocks = self.blocks.lock().unwrap();
        let killed = self
            .kill_at
            .filter(|k| k.0 == self.appends.fetch_add(1, Relaxed));
        if let Some((_, false)) = killed {
            return Err(Error::Storage("killed before commit".into()));
        }
        for b in new {
            if blocks.get(&b.height).is_some_and(|old| old.hash != b.hash) {
                return Err(Error::Conflict(b.height));
            }
        }
        blocks.extend(new.iter().map(|b| (b.height, b.clone())));
        match killed {
            Some(_) => Err(Error::Storage("killed after commit".into())),
            None => Ok(()),
        }
    }

    fn tx(&self, _: u64, _: u32) -> Result<Option<TxRecord>> {
        unimplemented!()
    }
    fn tx_by_hash(&self, _: &[u8; 32]) -> Result<Option<(u64, TxRecord)>> {
        unimplemented!()
    }
    fn positions<'a>(
        &'a self,
        _: &str,
        _: &str,
        _: &str,
        _: (u64, u64),
        _: bool,
    ) -> Result<Box<dyn Iterator<Item = Result<Position>> + 'a>> {
        unimplemented!()
    }
}

/// Serves blocks up to a head that others may move.
pub(crate) struct Source<'a> {
    head: &'a AtomicU64,
    make: fn(u64) -> BlockRecord,
    /// Misbehaves on most calls when set.
    faults: Option<Rng>,
    pub(crate) served: Vec<u64>,
}

impl<'a> Source<'a> {
    pub(crate) fn new(head: &'a AtomicU64) -> Self {
        Source {
            head,
            make: |h| block(0, h),
            faults: None,
            served: vec![],
        }
    }

    pub fn faulty(head: &'a AtomicU64, seed: u64) -> Self {
        Source {
            faults: Some(Rng(seed)),
            ..Source::new(head)
        }
    }
}

impl BlockSource for Source<'_> {
    fn latest(&mut self) -> Result<u64> {
        let head = self.head.load(Relaxed);
        match self.faults.as_mut().map(|r| r.below(6)) {
            Some(0) => Err(Error::Source("latest failed".into())),
            Some(1) => Ok(head.saturating_sub(5)),
            _ => Ok(head),
        }
    }

    fn fetch(&mut self, from: u64, max: usize) -> Result<Vec<BlockRecord>> {
        let to = self.head.load(Relaxed).min(from + max as u64 - 1);
        let mut blocks: Vec<_> = (from..=to).map(self.make).collect();
        self.served.extend(from..=to);
        let Some(rng) = &mut self.faults else {
            return Ok(blocks);
        };
        let pick = rng.below(blocks.len().max(1) as u64) as usize;
        match rng.below(8) {
            0 => return Err(Error::Source("connection reset".into())),
            1 => blocks.clear(),
            2 => blocks.truncate(pick + 1),
            3 if !blocks.is_empty() => drop(blocks.remove(pick)),
            4 if !blocks.is_empty() => blocks.insert(pick, blocks[pick].clone()),
            5 => blocks.reverse(),
            // An answer to an earlier request.
            6 => blocks = (1..=5).map(self.make).collect(),
            _ => (),
        }
        Ok(blocks)
    }
}

pub(crate) fn config() -> Config {
    Config {
        batch: 7,
        live_blocks_per_second: 1_000_000,
        history_blocks_per_second: 1_000_000,
        poll: Duration::from_micros(10),
        ..Config::new(CHAIN)
    }
}

/// Runs until the store covers `1..=target`, a job fails, or 20 seconds pass.
pub(crate) fn run_until(
    store: &Store,
    live: &mut Source,
    archive: &mut (dyn BlockSource + Send),
    target: u64,
    config: &Config,
) -> Result<()> {
    let stop = AtomicBool::new(false);
    let done = AtomicBool::new(false);
    std::thread::scope(|scope| {
        scope.spawn(|| {
            let start = Instant::now();
            while !done.load(Relaxed) {
                assert!(
                    start.elapsed() < Duration::from_secs(20),
                    "no progress"
                );
                if store.coverage().unwrap() == [(1, target)] {
                    break;
                }
                std::thread::sleep(Duration::from_micros(200));
            }
            stop.store(true, Relaxed);
        });
        let result = run(store, live, archive, config, &stop, &|_| ());
        done.store(true, Relaxed);
        result
    })
}

#[test]
fn fills_down_and_follows_up() {
    let head = AtomicU64::new(60);
    let store = Store::default();
    let (mut live, mut archive) = (Source::new(&head), Source::new(&head));
    std::thread::scope(|scope| {
        scope.spawn(|| {
            while store.coverage().unwrap().is_empty() {
                std::thread::yield_now();
            }
            for _ in 0..40 {
                std::thread::sleep(Duration::from_micros(300));
                head.fetch_add(1, Relaxed);
            }
        });
        run_until(&store, &mut live, &mut archive, 100, &config()).unwrap();
    });
    store.assert_holds(1, 100);
    // Nothing is fetched twice except the one-block overlap of each batch.
    assert_eq!(live.served, (60..=60).chain(60..=100).collect::<Vec<_>>());
    assert_eq!(archive.served.len(), 59 + 59usize.div_ceil(7));
}

#[test]
fn survives_a_source_that_drops_repeats_and_reorders() {
    for seed in 1..=100 {
        let (live_head, archive_head) =
            (AtomicU64::new(150), AtomicU64::new(150));
        let store = Store::with((70..=90).map(|h| block(0, h)));
        let mut live = Source::faulty(&live_head, seed);
        let mut archive = Source::faulty(&archive_head, seed + 1000);
        run_until(&store, &mut live, &mut archive, 150, &config()).unwrap();
        store.assert_holds(1, 150);
    }
}

#[test]
fn resumes_after_a_kill_at_every_append() {
    let head = AtomicU64::new(60);
    for after_commit in [false, true] {
        for first_kill in 0..12 {
            let mut store =
                Store::default().restart(Some((first_kill, after_commit)));
            // Then die on every second append, so each life adds one batch.
            let mut lives = 0;
            loop {
                let mut live = Source::faulty(&head, 7 + lives);
                let mut archive = Source::faulty(&head, 77 + lives);
                match run_until(&store, &mut live, &mut archive, 60, &config()) {
                    Ok(()) => break,
                    Err(Error::Storage(_)) => (),
                    Err(e) => panic!("{e}"),
                }
                lives += 1;
                assert!(lives < 100);
                store = store.restart(Some((1, after_commit)));
            }
            store.assert_holds(1, 60);
        }
    }
}

#[test]
fn fills_gaps_left_between_ranges() {
    let head = AtomicU64::new(50);
    let store = Store::with([3, 4, 10, 11, 12, 30].map(|h| block(0, h)));
    let (mut live, mut archive) = (Source::new(&head), Source::new(&head));
    run_until(&store, &mut live, &mut archive, 50, &config()).unwrap();
    store.assert_holds(1, 50);
}

#[test]
fn history_batches_start_at_multiples_of_the_batch() {
    let head = AtomicU64::new(30);
    let store = Store::with([block(0, 30)]);
    let (mut live, mut archive) = (Source::new(&head), Source::new(&head));
    run_until(&store, &mut live, &mut archive, 30, &config()).unwrap();
    // Each batch ends with the indexed block above it.
    let want = [28..=30, 21..=28, 14..=21, 7..=14, 1..=7];
    assert_eq!(
        archive.served,
        want.into_iter().flatten().collect::<Vec<_>>()
    );
}

#[test]
fn a_long_stop_is_filled_from_the_archive() {
    fn pruned(height: u64) -> BlockRecord {
        assert!(height >= 45, "the live source has pruned {height}");
        block(0, height)
    }
    let head = AtomicU64::new(50);
    let store = Store::with((1..=20).map(|h| block(0, h)));
    let mut live = Source {
        make: pruned,
        ..Source::new(&head)
    };
    let mut archive = Source::new(&head);
    run_until(&store, &mut live, &mut archive, 50, &config()).unwrap();
    store.assert_holds(1, 50);
}

#[test]
fn stops_when_the_archive_is_on_another_fork() {
    let head = AtomicU64::new(50);
    let store = Store::default();
    let mut live = Source::new(&head);
    let mut archive = Source {
        make: |h| block(1, h),
        ..Source::new(&head)
    };
    let result = run_until(&store, &mut live, &mut archive, 50, &config());
    assert!(matches!(result, Err(Error::Conflict(50))), "{result:?}");
    store.assert_holds(50, 50);
}

#[test]
fn stops_at_a_broken_link_without_committing_the_batch() {
    fn make(height: u64) -> BlockRecord {
        let mut b = block(0, height);
        if height == 20 {
            b.parent_hash = [9; 32];
        }
        b
    }
    let head = AtomicU64::new(50);
    let store = Store::default();
    let mut live = Source::new(&head);
    let mut archive = Source {
        make,
        ..Source::new(&head)
    };
    let result = run_until(&store, &mut live, &mut archive, 50, &config());
    assert!(matches!(result, Err(Error::Conflict(20))), "{result:?}");
    // Batches start at 49, 42, 35, 28 and 21. The next one holds the bad link.
    store.assert_holds(21, 50);
}

#[test]
fn stops_when_the_filled_range_does_not_join_the_one_below() {
    let head = AtomicU64::new(30);
    let store = Store::with((1..=10).map(|h| block(1, h)).chain([block(0, 30)]));
    let (mut live, mut archive) = (Source::new(&head), Source::new(&head));
    let result = run_until(&store, &mut live, &mut archive, 30, &config());
    assert!(matches!(result, Err(Error::Conflict(10))), "{result:?}");
    assert_eq!(store.coverage().unwrap(), [(1, 10), (14, 30)]);
}

#[test]
fn stops_when_the_live_source_leaves_the_indexed_tip() {
    let head = AtomicU64::new(25);
    let store = Store::with((1..=20).map(|h| block(0, h)));
    let mut live = Source {
        make: |h| block(1, h),
        ..Source::new(&head)
    };
    let result =
        run_until(&store, &mut live, &mut Source::new(&head), 25, &config());
    assert!(matches!(result, Err(Error::Conflict(20))), "{result:?}");
    store.assert_holds(1, 20);
}

#[test]
fn a_source_that_panics_stops_the_other_job() {
    let head = AtomicU64::new(30);
    let store = Store::with([block(0, 30)]);
    let mut archive = Source {
        make: |_| panic!("broken source"),
        ..Source::new(&head)
    };
    let result = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
        let stop = AtomicBool::new(false);
        run(
            &store,
            &mut Source::new(&head),
            &mut archive,
            &config(),
            &stop,
            &|_| (),
        )
    }));
    assert!(result.is_err());
}

#[test]
fn accept_rejects_other_chains_and_two_versions_of_a_block() {
    let accept = |blocks, parent| accept(blocks, CHAIN, 5, 3, parent);
    let mut other = block(0, 5);
    other.chain_id = "other-1".into();
    assert!(matches!(accept(vec![other], None), Err(Error::Conflict(5))));

    // Same hash, but one copy lost its results.
    let mut partial = block(0, 5);
    partial.txs.clear();
    assert!(matches!(
        accept(vec![block(0, 5), partial], None),
        Err(Error::Conflict(5))
    ));

    let mut swapped = block(0, 7);
    swapped.txs.swap(0, 1);
    let found = accept(vec![block(0, 5), block(0, 6), swapped], None);
    assert!(matches!(found, Err(Error::Source(_))));

    assert!(matches!(
        accept(vec![block(0, 5)], Some([0xff; 32])),
        Err(Error::Conflict(5))
    ));
    assert!(matches!(
        accept(vec![block(0, 6)], None),
        Err(Error::Source(_))
    ));
    let found = accept(
        (1..=20).rev().map(|h| block(0, h)).collect(),
        Some(block_hash(0, 4)),
    );
    assert_eq!(
        found.unwrap(),
        (5..=7).map(|h| block(0, h)).collect::<Vec<_>>()
    );
}

#[test]
fn pacer_holds_the_average_rate_without_saving_up_a_burst() {
    let start = Instant::now();
    let mut pacer = Pacer {
        per_block: Duration::from_millis(20),
        next: start,
    };
    assert_eq!(pacer.wait(start), Duration::ZERO);
    pacer.charge(start, 100);
    assert_eq!(pacer.wait(start), Duration::from_secs(2));
    let idle = start + Duration::from_secs(60);
    assert_eq!(pacer.wait(idle), Duration::ZERO);
    pacer.charge(idle, 100);
    assert_eq!(pacer.wait(idle), Duration::from_secs(2));
}

#[test]
fn history_reads_stay_under_the_configured_rate() {
    let head = AtomicU64::new(200);
    let store = Store::default();
    let config = Config {
        history_blocks_per_second: 500,
        batch: 20,
        ..config()
    };
    let mut archive = Source::new(&head);
    let start = Instant::now();
    run_until(&store, &mut Source::new(&head), &mut archive, 200, &config)
        .unwrap();
    // The last batch is not followed by a wait.
    let paced = archive.served.len() - 21;
    assert!(start.elapsed() >= Duration::from_secs(1) * paced as u32 / 500);
}
