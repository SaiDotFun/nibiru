//! Prints bytes per block and table for real blocks, after compaction:
//!
//!     cargo run --release --example sizes -- recent.jsonl older.jsonl

mod sample;

use std::error::Error;

use nibiru_search_store::{Engine, Store, Table};
use nibiru_search_types::{BlockRecord, SearchStore};

fn print<E: Engine>(engine: &E, name: &str, blocks: &[BlockRecord]) -> Result<(), Box<dyn Error>> {
    let mut total = 0.0;
    print!("  {name}:");
    for table in Table::ALL {
        let bytes = engine.table_bytes(table)? as f64 / blocks.len() as f64;
        total += bytes;
        print!(" {} {bytes:.0},", table.name());
    }
    println!(" total {total:.0} bytes/block");
    Ok(())
}

fn main() -> Result<(), Box<dyn Error>> {
    for path in std::env::args().skip(1) {
        let blocks = sample::load(&path)?;
        let txs: usize = blocks.iter().map(|b| b.txs.len()).sum();
        let attributes = |events: &[nibiru_search_types::Event]| -> usize {
            events.iter().map(|e| e.attributes.len()).sum()
        };
        let in_blocks: usize = blocks.iter().map(|b| attributes(&b.block_events)).sum();
        let in_txs: usize = blocks.iter().flat_map(|b| &b.txs).map(|t| attributes(&t.events)).sum();
        let each = |n: usize| n as f64 / blocks.len() as f64;
        println!(
            "{path}: {} blocks from {}, per block {:.2} txs, {:.0} block and {:.0} tx attributes",
            blocks.len(), blocks[0].height, each(txs), each(in_blocks), each(in_txs),
        );
        let dir = tempfile::tempdir()?;
        let mut redb = Store::open_redb(dir.path().join("redb"), 256 << 20)?;
        redb.append(&blocks)?;
        redb.engine_mut().compact()?;
        print(redb.engine(), "redb", &blocks)?;
        let mut fjall = Store::open_fjall(dir.path().join("fjall"), 256 << 20)?;
        fjall.append(&blocks)?;
        fjall.engine_mut().compact()?;
        print(fjall.engine(), "fjall", &blocks)?;
    }
    Ok(())
}
