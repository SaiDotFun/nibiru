//! Fills the EVM index from the blocks that the search store holds.

use std::time::Duration;

use nibiru_search_evm::EvmIndex;
use nibiru_search_store::{Engine, Store};
use nibiru_search_types::{Error, Result, SearchStore};

/// Blocks in one commit. They are in memory together.
const BATCH: u64 = 200;

/// Runs until the process ends. A failure does not concern the other searches:
/// `eth_` calls report heights that are not indexed, and `/health` fails.
pub fn follow<E: Engine>(index: &EvmIndex, store: &Store<E>) {
    loop {
        let pause = match advance(index, store) {
            Ok(0) => Duration::from_millis(100),
            Ok(_) => continue,
            Err(e) => {
                eprintln!("EVM index: {e}");
                Duration::from_secs(10)
            }
        };
        std::thread::sleep(pause);
    }
}

fn advance<E: Engine>(index: &EvmIndex, store: &Store<E>) -> Result<u64> {
    index.catch_up(&store.coverage()?, BATCH, |height| {
        let lost = || Error::Storage(format!("covered block {height} is missing"));
        store.block(height)?.ok_or_else(lost)
    })
}
