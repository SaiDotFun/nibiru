//! Fills the EVM index from the blocks that the search store holds.

use std::collections::BTreeSet;
use std::time::Duration;

use nibiru_search_evm::EvmIndex;
use nibiru_search_store::{Engine, Store};
use nibiru_search_types::{Error, Result, SearchStore};

/// Blocks in one commit. They are in memory together.
const BATCH: u64 = 200;

/// Runs until the process ends. A failure does not concern the other searches:
/// `eth_` calls report heights that are not indexed, and `/health` fails.
pub fn follow<E: Engine>(index: &EvmIndex, store: &Store<E>) {
    let mut skipped = BTreeSet::new();
    loop {
        let pause = match advance(index, store, &mut skipped) {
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

fn advance<E: Engine>(
    index: &EvmIndex,
    store: &Store<E>,
    skipped: &mut BTreeSet<u64>,
) -> Result<u64> {
    let known = skipped.len();
    let done = index.catch_up(&store.coverage()?, BATCH, skipped, |height| {
        let lost = || Error::Storage(format!("covered block {height} is missing"));
        store.block(height)?.ok_or_else(lost)
    });
    if skipped.len() > known {
        eprintln!("EVM index: skipped blocks with malformed events: {skipped:?}");
    }
    done
}

#[cfg(test)]
mod tests {
    use nibiru_search_types::{Attribute, BlockRecord, Event, TxRecord};

    use super::*;

    fn block(height: u64, logs: Option<&str>) -> BlockRecord {
        let event = |logs: &str| Event {
            kind: "eth.evm.v1.EventTxLog".into(),
            attributes: vec![Attribute { key: "logs".into(), value: logs.into(), index: true }],
        };
        let tx = |logs| TxRecord {
            index: 0,
            hash: [height as u8; 32],
            bytes: vec![height as u8],
            code: 0,
            codespace: String::new(),
            data: vec![],
            log: String::new(),
            info: String::new(),
            gas_wanted: 0,
            gas_used: 0,
            events: vec![event(logs)],
        };
        BlockRecord {
            chain_id: "test-1".into(),
            height,
            time_unix_nanos: 0,
            hash: [height as u8; 32],
            parent_hash: [height as u8 - 1; 32],
            txs: logs.map(tx).into_iter().collect(),
            block_events: vec![],
        }
    }

    #[test]
    fn a_bad_event_leaves_one_height_out() {
        let dir = tempfile::tempdir().unwrap();
        let store = Store::open_fjall(dir.path().join("db"), 1 << 20).unwrap();
        let index = EvmIndex::open(dir.path().join("evm"), 1).unwrap();
        let mut skipped = BTreeSet::new();
        assert_eq!(advance(&index, &store, &mut skipped).unwrap(), 0);

        store.append(&[block(1, Some("[{}]")), block(2, None)]).unwrap();
        assert_eq!(advance(&index, &store, &mut skipped).unwrap(), 2);
        assert_eq!(advance(&index, &store, &mut skipped).unwrap(), 0);

        store.append(&[block(3, Some("not JSON")), block(4, None)]).unwrap();
        while advance(&index, &store, &mut skipped).unwrap() > 0 {}
        assert_eq!(index.coverage().unwrap(), [(1, 2), (4, 4)]);
        assert_eq!(store.coverage().unwrap(), [(1, 4)]);
    }
}
