//! Measures how fast history loads from an exporter:
//!
//! export_rate BLOCKS BATCH INDEX EXPORTER [ARG...]
//!
//! INDEX is a new directory for the index, or "-" to only read and decode.

use nibiru_search_backfill::Export;
use nibiru_search_store::Store;
use nibiru_search_types::{BlockSource, SearchStore};
use std::time::Instant;

fn main() -> Result<(), Box<dyn std::error::Error>> {
    let args: Vec<String> = std::env::args().skip(1).collect();
    let [blocks, batch, index, exporter, rest @ ..] = &args[..] else {
        return Err(
            "usage: export_rate BLOCKS BATCH INDEX EXPORTER [ARG...]".into()
        );
    };
    let (blocks, batch) = (blocks.parse::<u64>()?, batch.parse::<u64>()?);
    let mut command = std::process::Command::new(exporter);
    command.args(rest);
    let mut export = Export::spawn(command)?;
    let store = match index.as_str() {
        "-" => None,
        path => Some(Store::open_fjall(path, 256 << 20)?),
    };
    let mut end = export.latest()?;
    let stop = end.saturating_sub(blocks);
    let start = Instant::now();
    let (mut loaded, mut txs) = (0, 0);
    // Newest first, as the backfill reads.
    while end > stop {
        let from = (end + 1).saturating_sub(batch).max(stop + 1);
        let run = export.fetch(from, (end - from + 1) as usize)?;
        loaded += run.len();
        txs += run.iter().map(|b| b.txs.len()).sum::<usize>();
        if let Some(store) = &store {
            store.append(&run)?;
        }
        end = from - 1;
    }
    let seconds = start.elapsed().as_secs_f64();
    println!(
        "{loaded} blocks, {txs} transactions, {seconds:.1} s, {:.0} blocks/s",
        loaded as f64 / seconds
    );
    Ok(())
}
