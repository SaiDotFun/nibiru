//! Times searches on the fjall store with real blocks:
//!
//!     cargo run --release --example timing -- mainnet.jsonl 100 /path/to/new/dir
//!
//! `sample_blocks.py` writes `mainnet.jsonl`. The blocks are
//! repeated the given number of times at rising heights to get a longer chain.
//! Events and receipts stay as they were, so a value that is in one transaction
//! of the sample has one match in each copy.

mod sample;

use std::cell::Cell;
use std::collections::HashMap;
use std::error::Error;
use std::path::Path;
use std::time::{Duration, Instant};

use nibiru_search_query::{Engine, PageRequest};
use nibiru_search_store::Store;
use nibiru_search_types::{BlockRecord, SearchStore};

type Res<T> = Result<T, Box<dyn Error>>;

const CACHE: u64 = 256 << 20;
/// One index window, so that the store needs no tidying.
const BATCH: usize = 1024;
/// Repeats per query. The first run is reported alone, the rest as a median.
const RUNS: usize = 3;
/// The service stops a search after this time.
const LIMIT: Duration = Duration::from_secs(5);

fn copy(block: &BlockRecord, height: u64) -> BlockRecord {
    let mut block = block.clone();
    block.height = height;
    block.hash = sample::block_hash(height);
    block.parent_hash = sample::block_hash(height - 1);
    for tx in &mut block.txs {
        // The same bytes again would be a repeated transaction.
        tx.hash[..8].copy_from_slice(&height.to_be_bytes());
    }
    block
}

/// The attribute values of all transactions, rarest first, with the number of
/// transactions that have each.
fn values(blocks: &[BlockRecord]) -> Vec<(usize, String, String)> {
    let mut counts: HashMap<(String, String), (usize, usize)> = HashMap::new();
    let txs = blocks.iter().flat_map(|b| &b.txs);
    for (i, tx) in txs.enumerate() {
        for e in &tx.events {
            for a in e.attributes.iter().filter(|a| a.index) {
                let usable = !a.value.is_empty()
                    && !a.value.contains('\'')
                    && a.value.len() < 200
                    && !e.kind.is_empty()
                    && !a.key.is_empty();
                if usable {
                    let tag = format!("{}.{}", e.kind, a.key);
                    let count =
                        counts.entry((tag, a.value.clone())).or_insert((0, usize::MAX));
                    if count.1 != i {
                        *count = (count.0 + 1, i);
                    }
                }
            }
        }
    }
    let mut values: Vec<_> =
        counts.into_iter().map(|((tag, value), (n, _))| (n, tag, value)).collect();
    values.sort();
    values
}

fn milliseconds(d: Duration) -> f64 {
    d.as_secs_f64() * 1e3
}

fn main() -> Res<()> {
    let args: Vec<_> = std::env::args().skip(1).collect();
    let [sample, copies, dir] = args.as_slice() else {
        return Err("usage: timing SAMPLE.jsonl COPIES NEW_DIR".into());
    };
    let blocks = sample::load(sample)?;
    let latest = blocks.len() as u64 * copies.parse::<u64>()?;
    let txs: usize = blocks.iter().map(|b| b.txs.len()).sum();
    println!(
        "{} real blocks with {txs} transactions, repeated to {latest} heights",
        blocks.len()
    );

    std::fs::create_dir(dir)?;
    let mut store = Store::open_fjall(Path::new(dir).join("index"), CACHE)?;
    let start = Instant::now();
    let heights: Vec<u64> = (1..=latest).collect();
    // Windows start at multiples of the batch, so the first one is shorter.
    for batch in heights.chunk_by(|_, b| b % BATCH as u64 != 0) {
        let at = |h: &u64| copy(&blocks[(h - 1) as usize % blocks.len()], *h);
        store.append(&batch.iter().map(at).collect::<Vec<_>>())?;
    }
    store.engine_mut().compact()?;
    println!("indexed and compacted in {:.0} s", start.elapsed().as_secs_f64());

    let values = values(&blocks);
    let (_, broad_tag, broad_value) = values.last().ok_or("no attributes in the sample")?;
    let (_, rare_tag, rare) = values.first().ok_or("no attributes in the sample")?;
    let numeric = values
        .iter()
        .rev()
        .find(|(_, _, v)| v.parse::<u64>().is_ok_and(|n| n > 1))
        .ok_or("no numbers in the sample")?;
    // The sender with the most transactions, as in the example of `nibid q txs`.
    let of = |tag: &str| {
        let found = values.iter().rev().find(|(_, t, _)| t == tag);
        found.map(|(_, t, v)| format!("{t}='{v}'")).ok_or("tag is not in the sample")
    };
    let (sender, action) = (of("message.sender")?, of("message.action")?);
    let broad = format!("{broad_tag}='{broad_value}'");
    let rare = format!("{rare_tag}='{rare}'");
    let (recent, tenth) = (latest - 1000, latest / 10);
    let number = &numeric.1;
    let queries = [
        ("rare value", rare.clone(), 1),
        ("broad value", broad.clone(), 1),
        ("broad, a tenth of the heights", format!("{broad} AND tx.height<={tenth}"), 1),
        ("broad, page 1,000", broad.clone(), 1000),
        ("two broad values", format!("{sender} AND {action}"), 1),
        ("two broad, a tenth of the heights", format!("{sender} AND {action} AND tx.height<={tenth}"), 1),
        ("broad and rare", format!("{broad} AND {rare}"), 1),
        ("every transaction", "tx.height>0".into(), 1),
        ("range, last 1,000 heights", format!("{number}>1 AND tx.height>{recent}"), 1),
        ("range, all heights", format!("{number}>1"), 1),
        ("exists, all heights", format!("{broad_tag} EXISTS"), 1),
    ];
    // Reading the postings of one value, without the engine.
    let (kind, key) = broad_tag.split_once('.').ok_or("tag without a dot")?;
    let start = Instant::now();
    let postings = store.positions(kind, key, broad_value, (1, latest), false)?.count();
    println!("{postings} postings of the broad value read in {:.1} ms", milliseconds(start.elapsed()));
    println!("times in ms: first run, then the slower of {} more", RUNS - 1);
    for (name, query, page) in &queries {
        for reverse in [false, true] {
            let mut times = Vec::new();
            let mut outcome = String::new();
            let before = store.scanned();
            for _ in 0..RUNS {
                let start = Instant::now();
                let late = Cell::new(false);
                let check = || {
                    if start.elapsed() > LIMIT {
                        late.set(true);
                        return Err(nibiru_search_types::Error::Query("deadline".into()));
                    }
                    Ok(())
                };
                let engine = Engine { store: &store, first: 1, latest, check: &check };
                let found = engine.tx_search(query, PageRequest { page: Some(*page), reverse, ..Default::default() });
                times.push(start.elapsed());
                outcome = match found {
                    Ok(page) => format!("{} matches", page.total),
                    Err(_) if late.get() => "stopped at the limit".into(),
                    Err(e) => return Err(format!("{query}: {e}").into()),
                };
                if late.get() {
                    break;
                }
            }
            let reads = (store.scanned() - before) / times.len() as u64;
            let first = milliseconds(times.remove(0));
            times.sort();
            let rest = times.get(times.len() / 2).map(|t| milliseconds(*t));
            let rest = rest.map_or("-".into(), |ms| format!("{ms:.2}"));
            let order = if reverse { "desc" } else { "asc" };
            println!("{name}, {order}: {first:.2}, {rest}; {outcome}, {reads} rows read");
        }
        println!("    {query}");
    }
    let status = std::fs::read_to_string("/proc/self/status")?;
    println!("{}", status.lines().find(|l| l.starts_with("VmHWM")).unwrap_or_default());
    Ok(())
}
