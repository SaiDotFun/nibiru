//! Fills the EVM index from the blocks that the search store holds.

use std::path::Path;
use std::time::Duration;

use nibiru_search_evm::EvmIndex;
use nibiru_search_store::{Engine, Store};
use nibiru_search_types::{Error, Result, SearchStore};

/// Blocks in one commit. They are in memory together.
const BATCH: u64 = 100;

/// Opens the EVM index that is filled from this store, or fails if it was filled
/// from another one, for example because only the store was deleted. A store of
/// another chain is refused first, so that a mistyped `--chain-id` changes
/// nothing on disk.
pub fn open<E: Engine>(
    path: &Path,
    store: &Store<E>,
    chain_id: &str,
    first_height: u64,
) -> std::result::Result<EvmIndex, String> {
    let covered = store.coverage().map_err(|e| e.to_string())?;
    let newest = covered
        .last()
        .map(|(_, to)| store.block_head(*to))
        .transpose();
    if let Some(block) = newest.map_err(|e| e.to_string())?.flatten() {
        if block.chain_id != chain_id {
            return Err(format!(
                "the main index is of chain {}, not {chain_id}",
                block.chain_id
            ));
        }
    }
    let named = |e: Error| format!("{}: {e}", path.display());
    let index = EvmIndex::open(path, chain_id, first_height).map_err(named)?;
    index
        .verify(&covered, |height| {
            Ok(store.block_head(height)?.map(|block| block.hash))
        })
        .map_err(named)?;
    Ok(index)
}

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
    let known = index.skipped().len();
    let done = index.catch_up(&store.coverage()?, BATCH, |height| {
        let lost =
            || Error::Storage(format!("covered block {height} is missing"));
        store.block(height)?.ok_or_else(lost)
    });
    let skipped = index.skipped();
    if skipped.len() > known {
        eprintln!(
            "EVM index: skipped blocks with malformed events: {skipped:?}"
        );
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
            attributes: vec![Attribute {
                key: "logs".into(),
                value: logs.into(),
                index: true,
            }],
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
        let index = EvmIndex::open(dir.path().join("evm"), "test-1", 1).unwrap();
        assert_eq!(advance(&index, &store).unwrap(), 0);

        store
            .append(&[block(1, Some("[{}]")), block(2, None)])
            .unwrap();
        assert_eq!(advance(&index, &store).unwrap(), 2);
        assert_eq!(advance(&index, &store).unwrap(), 0);

        store
            .append(&[block(3, Some("not JSON")), block(4, None)])
            .unwrap();
        while advance(&index, &store).unwrap() > 0 {}
        assert_eq!(index.coverage().unwrap(), [(1, 2), (4, 4)]);
        assert_eq!(index.skipped(), [3]);

        drop(index);
        let path = dir.path().join("evm");
        // A mistyped chain ID leaves the index as it is.
        let refused = open(&path, &store, "tset-1", 1).err().unwrap();
        assert_eq!(refused, "the main index is of chain test-1, not tset-1");
        assert_eq!(
            open(&path, &store, "test-1", 1)
                .unwrap()
                .coverage()
                .unwrap(),
            [(1, 2), (4, 4)]
        );
        // The store was deleted, and the index beside it was not.
        let new = Store::open_fjall(dir.path().join("new"), 1 << 20).unwrap();
        let refused = open(&path, &new, "test-1", 1).err().unwrap();
        assert!(refused.starts_with(path.to_str().unwrap()), "{refused}");
        assert!(refused.contains("Delete the Ethereum index"), "{refused}");
    }
}
