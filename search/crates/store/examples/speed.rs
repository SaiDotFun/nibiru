//! Measures appends, searches and disk use on generated blocks:
//!
//!     cargo run --release --example speed -- sample.jsonl 50000 /path/to/new/dir
//!
//! `sample_blocks.py` writes `sample.jsonl`. Each generated block copies the
//! events of a random sampled block. Values that repeat across the sample, such
//! as validator addresses, stay the same. The digits of all other values change,
//! so amounts, prices and account addresses keep their length but are new.

mod sample;

use std::collections::HashMap;
use std::error::Error;
use std::path::Path;
use std::time::{Duration, Instant};

use nibiru_search_query::{EventsOf, ScanStore};
use nibiru_search_store::{Engine, Fjall, Store, Table};
use nibiru_search_types::{Attribute, BlockRecord, Event, SearchStore};

type Res<T> = Result<T, Box<dyn Error>>;

const CACHE: u64 = 256 << 20;
const BACKFILL_BATCH: u64 = 512;
const LIVE_BLOCKS: u64 = 2048;
const QUERIES: usize = 2000;
const PAGE: usize = 30;

struct Rng(u64);

impl Rng {
    fn next(&mut self) -> u64 {
        self.0 = self.0.wrapping_add(0x9e37_79b9_7f4a_7c15);
        let mut z = self.0;
        z = (z ^ (z >> 30)).wrapping_mul(0xbf58_476d_1ce4_e5b9);
        z = (z ^ (z >> 27)).wrapping_mul(0x94d0_49bb_1331_11eb);
        z ^ (z >> 31)
    }

    fn bytes(&mut self, len: usize) -> Vec<u8> {
        (0..len.div_ceil(8))
            .flat_map(|_| self.next().to_le_bytes())
            .take(len)
            .collect()
    }
}

struct Generator {
    sample: Vec<BlockRecord>,
    /// In how many sampled blocks each value appears.
    seen: HashMap<String, usize>,
}

impl Generator {
    fn load(path: &str) -> Res<Self> {
        let sample = sample::load(path)?;
        let mut seen: HashMap<String, usize> = HashMap::new();
        for block in &sample {
            let all = block
                .txs
                .iter()
                .flat_map(|t| &t.events)
                .chain(&block.block_events);
            let mut values: Vec<_> = all
                .flat_map(|e| e.attributes.iter().map(|a| a.value.clone()))
                .collect();
            values.sort();
            values.dedup();
            for v in values {
                *seen.entry(v).or_default() += 1;
            }
        }
        Ok(Self { sample, seen })
    }

    fn block(&self, height: u64) -> BlockRecord {
        let mut rng = Rng(height);
        let mut block = self.sample
            [(rng.next() % self.sample.len() as u64) as usize]
            .clone();
        block.height = height;
        block.time_unix_nanos =
            1_700_000_000_000_000_000 + height as i64 * 1_500_000_000;
        block.hash = sample::block_hash(height);
        block.parent_hash = sample::block_hash(height - 1);
        // An address used twice in a block must stay one address.
        let mut fresh: HashMap<String, String> = HashMap::new();
        let mut change = |events: &mut Vec<Event>, rng: &mut Rng| {
            for a in events.iter_mut().flat_map(|e| &mut e.attributes) {
                if self.seen[&a.value] > 1 {
                    continue;
                }
                let new = fresh.entry(a.value.clone()).or_insert_with(|| {
                    let digit = |c: char| match c {
                        '0'..='9' => (b'0' + (rng.next() % 10) as u8) as char,
                        c => c,
                    };
                    a.value.chars().map(digit).collect()
                });
                a.value.clone_from(new);
            }
        };
        change(&mut block.block_events, &mut rng);
        for tx in &mut block.txs {
            change(&mut tx.events, &mut rng);
            tx.hash = rng.bytes(32).try_into().unwrap();
            // Signatures and amounts differ in every transaction.
            let tail = tx.bytes.len().saturating_sub(200);
            let fresh = rng.bytes(tx.bytes.len() - tail);
            tx.bytes[tail..].copy_from_slice(&fresh);
        }
        block
    }

    /// The most common indexed transaction attribute: the broadest search.
    fn broadest(&self) -> (String, String, String) {
        let mut count: HashMap<(String, String, String), usize> = HashMap::new();
        for e in self
            .sample
            .iter()
            .flat_map(|b| &b.txs)
            .flat_map(|t| &t.events)
        {
            for a in e
                .attributes
                .iter()
                .filter(|a| a.index && self.seen[&a.value] > 1)
            {
                *count
                    .entry((e.kind.clone(), a.key.clone(), a.value.clone()))
                    .or_default() += 1;
            }
        }
        count
            .into_iter()
            .max_by_key(|(k, n)| (*n, k.clone()))
            .unwrap()
            .0
    }
}

fn disk(path: &Path) -> Res<u64> {
    use std::os::unix::fs::MetadataExt;
    if path.is_file() {
        return Ok(path.metadata()?.blocks() * 512);
    }
    std::fs::read_dir(path)?.map(|e| disk(&e?.path())).sum()
}

fn report(name: &str, mut times: Vec<Duration>) {
    times.sort();
    let at = |p: usize| times[(times.len() - 1) * p / 1000].as_secs_f64() * 1e6;
    println!(
        "{name}: p50 {:.0} us, p99 {:.0} us, max {:.0} us",
        at(500),
        at(990),
        at(1000)
    );
}

fn timed(
    name: &str,
    count: usize,
    mut f: impl FnMut(usize) -> Res<()>,
) -> Res<()> {
    let mut times = Vec::with_capacity(count);
    for i in 0..count {
        let start = Instant::now();
        f(i)?;
        times.push(start.elapsed());
    }
    report(name, times);
    Ok(())
}

fn reads(store: &Store<Fjall>, gen: &Generator, top: u64) -> Res<()> {
    let mut rng = Rng(99);
    let mut targets = Vec::new();
    while targets.len() < QUERIES {
        let block = gen.block(1 + rng.next() % top);
        if let Some(tx) = block.txs.into_iter().next() {
            targets.push((block.height, tx));
        }
    }
    let all = (1, top);
    timed("  receipt by hash", QUERIES, |i| {
        let (height, tx) = &targets[i];
        let found = store.tx_by_hash(&tx.hash)?.ok_or("missing hash")?;
        assert_eq!((found.0, &found.1), (*height, tx));
        Ok(())
    })?;
    timed("  block events by height", QUERIES, |i| {
        store.block_head(targets[i].0)?.ok_or("missing block")?;
        Ok(())
    })?;
    timed("  canonical check", QUERIES, |i| {
        assert!(store.is_canonical(targets[i].0, targets[i].1.index)?);
        Ok(())
    })?;
    timed("  selective search, all matches", QUERIES, |i| {
        let (height, tx) = &targets[i];
        let mut attributes = tx
            .events
            .iter()
            .flat_map(|e| e.attributes.iter().map(move |a| (e, a)));
        let new = |a: &Attribute| {
            a.index && !a.key.is_empty() && !gen.seen.contains_key(&a.value)
        };
        let Some((e, a)) = attributes.find(|(_, a)| new(a)) else {
            return Ok(());
        };
        let mut found = store.positions(&e.kind, &a.key, &a.value, all, true)?;
        assert!(found.any(|p| p.is_ok_and(|p| p.height == *height)));
        Ok(())
    })?;
    let (kind, key, value) = gen.broadest();
    timed(
        "  broad search, one page from a random height",
        QUERIES,
        |i| {
            let page = store
                .positions(&kind, &key, &value, (1, targets[i].0), true)?
                .take(PAGE);
            for p in page {
                p?;
            }
            Ok(())
        },
    )?;
    for (name, scan) in [
        ("exact total", false),
        ("value scan, first 10,000 blocks,", true),
    ] {
        let start = Instant::now();
        let count = if scan {
            store
                .scan(
                    EventsOf::Transactions,
                    &kind,
                    &key,
                    (1, top.min(10_000)),
                    false,
                )?
                .count()
        } else {
            store.positions(&kind, &key, &value, all, false)?.count()
        };
        let rate = count as f64 / start.elapsed().as_secs_f64();
        println!(
            "  {name} of {kind}.{key}: {count} matches, {rate:.0} per second"
        );
    }
    Ok(())
}

fn run(
    mut store: Store<Fjall>,
    gen: &Generator,
    blocks: u64,
    dir: &Path,
) -> Res<()> {
    let (mut events, mut attributes, mut txs) = (0, 0, 0);
    let mut spent = Duration::ZERO;
    let mut part = Duration::ZERO;
    for from in (1..=blocks).step_by(BACKFILL_BATCH as usize) {
        let batch: Vec<_> = (from..=blocks.min(from + BACKFILL_BATCH - 1))
            .map(|h| gen.block(h))
            .collect();
        for e in batch.iter().flat_map(|b| {
            b.txs.iter().flat_map(|t| &t.events).chain(&b.block_events)
        }) {
            events += 1;
            attributes += e.attributes.len();
        }
        txs += batch.iter().map(|b| b.txs.len()).sum::<usize>();
        let start = Instant::now();
        store.append(&batch)?;
        spent += start.elapsed();
        part += start.elapsed();
        let done = from + batch.len() as u64 - 1;
        if done.is_multiple_of((blocks / 5).next_multiple_of(BACKFILL_BATCH)) {
            let rate = (blocks / 5).next_multiple_of(BACKFILL_BATCH) as f64
                / part.as_secs_f64();
            println!("  at {done} blocks: {rate:.0} blocks/s");
            part = Duration::ZERO;
        }
    }
    println!(
        "backfill: {blocks} blocks, {txs} txs, {events} events, {attributes} attributes, {:.0} blocks/s, {:.0} events/s",
        blocks as f64 / spent.as_secs_f64(),
        events as f64 / spent.as_secs_f64(),
    );
    let size = |name: &str| -> Res<()> {
        let bytes = disk(dir)?;
        println!(
            "disk {name}: {} MiB, {:.0} bytes/event",
            bytes >> 20,
            bytes as f64 / events as f64
        );
        Ok(())
    };
    size("after backfill")?;
    println!("reads after backfill:");
    reads(&store, gen, blocks)?;

    let live: Vec<_> = (blocks + 1..=blocks + LIVE_BLOCKS)
        .map(|h| gen.block(h))
        .collect();
    println!("live:");
    timed("  append one block, on disk", live.len(), |i| {
        Ok(store.append(&live[i..=i])?)
    })?;

    let mut times = Vec::new();
    loop {
        let start = Instant::now();
        if !store.tidy()? {
            break;
        }
        times.push(start.elapsed());
    }
    if !times.is_empty() {
        report("  tidy one window", times);
    }

    let start = Instant::now();
    store.engine_mut().compact()?;
    println!("compaction: {:.1} s", start.elapsed().as_secs_f64());
    size("after compaction")?;
    for table in Table::ALL {
        let bytes = store.engine().table_bytes(table)? as f64;
        print!(
            " {} {:.0}",
            table.name(),
            bytes / (blocks + LIVE_BLOCKS) as f64
        );
    }
    println!(" bytes/block");
    println!("reads after compaction:");
    reads(&store, gen, blocks)?;

    let status = std::fs::read_to_string("/proc/self/status")?;
    println!(
        "{}",
        status
            .lines()
            .find(|l| l.starts_with("VmHWM"))
            .unwrap_or_default()
    );
    Ok(())
}

fn main() -> Res<()> {
    let args: Vec<_> = std::env::args().skip(1).collect();
    let [sample, blocks, dir] = args.as_slice() else {
        return Err("usage: speed SAMPLE.jsonl BLOCKS NEW_DIR".into());
    };
    let gen = Generator::load(sample)?;
    let dir = Path::new(dir);
    std::fs::create_dir(dir)?;
    let blocks = blocks.parse()?;
    println!("cache: {} MiB", CACHE >> 20);
    run(
        Store::open_fjall(dir.join("index"), CACHE)?,
        &gen,
        blocks,
        dir,
    )
}
