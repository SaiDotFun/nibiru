//! Fills the EVM index from the blocks that the search store holds.

use std::sync::atomic::{AtomicBool, Ordering};
use std::time::Duration;

use nibiru_search_evm::EvmIndex;
use nibiru_search_store::{Engine, Store};
use nibiru_search_types::{Error, Result, SearchStore};

/// Blocks in one commit. They are in memory together.
const BATCH: u64 = 200;

/// Runs until `stop` is set or an index fails.
pub fn follow<E: Engine>(index: &EvmIndex, store: &Store<E>, stop: &AtomicBool) -> Result<()> {
    while !stop.load(Ordering::Relaxed) {
        let indexed = index.catch_up(&store.coverage()?, BATCH, |height| {
            let lost = || Error::Storage(format!("covered block {height} is missing"));
            store.block(height)?.ok_or_else(lost)
        })?;
        if indexed == 0 {
            std::thread::sleep(Duration::from_millis(100));
        }
    }
    Ok(())
}
