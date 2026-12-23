//! Fills an index from an exporter, newest blocks first:
//!
//! export_import BLOCKS BATCH INDEX EXPORTER [ARG...]
//!
//! It loads the newest BLOCKS heights, BATCH at a time; the store works best with
//! 1024. INDEX is the index directory, or "-" to only read and decode. Heights
//! that the index already has are skipped, so the same command resumes.

use nibiru_search_backfill::Export;
use nibiru_search_store::Store;
use nibiru_search_types::{BlockSource, SearchStore};
use std::time::Instant;

fn main() -> Result<(), Box<dyn std::error::Error>> {
    let args: Vec<String> = std::env::args().skip(1).collect();
    let [blocks, batch, index, exporter, rest @ ..] = &args[..] else {
        return Err(
            "usage: export_import BLOCKS BATCH INDEX EXPORTER [ARG...]".into()
        );
    };
    let (blocks, batch) = (blocks.parse::<u64>()?, batch.parse::<u64>()?.max(1));
    let mut command = std::process::Command::new(exporter);
    command.args(rest);
    let mut export = Export::spawn(command)?;
    let store = match index.as_str() {
        "-" => None,
        path => Some(Store::open_fjall(path, 256 << 20)?),
    };
    let covered = match &store {
        Some(store) => store.coverage()?,
        None => Vec::new(),
    };
    let mut end = export.latest()?;
    let first = export.base().max(end.saturating_sub(blocks) + 1);
    println!("heights {first} to {end}");
    let start = Instant::now();
    let mut reported = start;
    let (mut loaded, mut skipped, mut txs) = (0, 0, 0);
    while end >= first {
        let from = (end - end % batch).max(first);
        if covered
            .iter()
            .any(|&(low, high)| low <= from && end <= high)
        {
            skipped += end - from + 1;
        } else {
            let run = export.fetch(from, (end - from + 1) as usize)?;
            loaded += run.len();
            txs += run.iter().map(|b| b.txs.len()).sum::<usize>();
            if let Some(store) = &store {
                store.append(&run)?;
            }
        }
        if reported.elapsed().as_secs() >= 60 {
            reported = Instant::now();
            println!("at height {from}, {loaded} blocks loaded");
        }
        end = from - 1;
    }
    let seconds = start.elapsed().as_secs_f64();
    println!(
        "{loaded} blocks, {txs} transactions, {skipped} skipped, \
         {seconds:.1} s, {:.0} blocks/s",
        loaded as f64 / seconds
    );
    Ok(())
}
