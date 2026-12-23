use std::collections::HashMap;

use nibiru_bft_state::Genesis;
use nibiru_bft_types::{BlockId, Commit, ExtendedCommit, State};
use tokio::sync::broadcast;

use super::*;

/// A block store with one transaction in each block.
struct Chain {
    store: Arc<Blocks>,
    state: State,
}

impl Chain {
    /// The first block follows `synced`, as after state sync.
    fn new(dir: &Path, synced: i64) -> Self {
        let genesis = json!({
            "genesis_time": "2024-01-01T00:00:00Z",
            "chain_id": "nibiru-localnet-0",
            "validators": [{
                "pub_key": {
                    "type": "tendermint/PubKeyEd25519",
                    "value": "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
                },
                "power": "10",
                "name": "",
            }],
        });
        let genesis = Genesis::from_json(genesis.to_string().as_bytes());
        let mut state = genesis.unwrap().state;
        let store = Arc::new(Blocks::open(&dir.join("bft.redb")).unwrap());
        state.last_block_height = synced;
        if synced > 0 {
            state.last_block_id.hash = vec![1; 32].into();
            state.last_block_id.parts.total = 1;
            state.last_block_id.parts.hash = vec![1; 32].into();
        }
        // The store does not read a state with blocks and without them.
        state.last_validators = state.validators.clone();
        match synced {
            0 => store.save_state(&state).unwrap(),
            _ => store.bootstrap(&state).unwrap(),
        }
        Self { store, state }
    }

    fn tx(height: i64) -> Bytes {
        format!("transaction of block {height}").into()
    }

    fn next(&mut self) -> CommittedBlock {
        let height = self.state.last_block_height + 1;
        let commit = |height, block_id| Commit {
            height,
            round: 0,
            block_id,
            signatures: vec![Default::default()],
        };
        let last = commit(height - 1, self.state.last_block_id.clone());
        let proposer = self.state.validators.validators()[0].address.clone();
        // The time of a first block needs no votes.
        self.state.initial_height = height;
        let txs = vec![Self::tx(height)];
        let block = self.state.make_block(height, txs, last, vec![], proposer);
        let block = block.unwrap();
        let parts = block.part_set();
        let id = BlockId {
            hash: block.hash(),
            parts: parts.header().clone(),
        };
        let seen = ExtendedCommit::from(commit(height, id.clone()));
        let results = abci::ResponseFinalizeBlock {
            tx_results: vec![Default::default()],
            ..Default::default()
        };
        self.store.save_block(&block, &parts, &seen, false).unwrap();
        self.store.save_results(height, &results).unwrap();
        self.state.initial_height = 1;
        self.state.last_block_height = height;
        self.state.last_block_id = id.clone();
        self.store.save_state(&self.state).unwrap();
        CommittedBlock {
            block: Arc::new(block),
            id,
            results: Arc::new(results),
        }
    }

    fn open(&self, dir: &Path) -> Result<Index> {
        // Nothing here asks the RPC server for a block.
        let rpc = "127.0.0.1:1".parse().unwrap();
        Index::open(&dir.join("index"), self.store.clone(), rpc)
    }
}

/// Where the index finds the transaction of a block, by hash and by search.
fn find(index: &Index, height: i64) -> Option<i64> {
    let hash = nibiru_node_rpc::tx_hash(&Chain::tx(height));
    let found = index.tx(&hash).unwrap().map(|found| found.height);
    let query = json!(format!("tx.hash='{}'", hex::encode_upper(&hash)));
    let args = Args {
        uri: false,
        values: HashMap::from([("query".into(), query.to_string())]),
    };
    let deadline = Instant::now() + Duration::from_secs(5);
    let search = index.call("tx_search", &args, deadline, &false.into());
    let search: serde_json::Value =
        serde_json::from_str(&search.unwrap()).unwrap();
    let count = if found.is_some() { "1" } else { "0" };
    assert_eq!(search["total_count"], count);
    found
}

#[test]
fn starts_where_the_block_store_does() {
    let dir = tempfile::tempdir().unwrap();
    let dir = dir.path();
    let mut chain = Chain::new(dir, 4);

    // After state sync, before the first block.
    let index = chain.open(dir).unwrap();
    let (blocks, committed) = broadcast::channel(8);
    blocks.send(Arc::new(chain.next())).unwrap();
    drop(blocks);
    index.follow(committed);
    assert_eq!(find(&index, 5), Some(5));
    drop(index);

    // With blocks, and with none of the index.
    std::fs::remove_dir_all(dir.join("index")).unwrap();
    chain.next();
    let index = chain.open(dir).unwrap();
    assert_eq!([4, 5, 6].map(|h| find(&index, h)), [None, Some(5), Some(6)]);
    // Unknown, and not an error about the heights before 5.
    assert_eq!(index.height_of_eth_tx(&[1; 32]).unwrap(), None);
    drop(index);

    // The index keeps what the store prunes.
    chain.next();
    chain.store.prune(7, &chain.state).unwrap();
    assert_eq!(chain.store.base().unwrap(), 7);
    let index = chain.open(dir).unwrap();
    assert_eq!([5, 7].map(|h| find(&index, h)), [Some(5), Some(7)]);
    drop(index);

    // Block 8 is gone before the index has it.
    chain.next();
    chain.next();
    chain.store.prune(9, &chain.state).unwrap();
    let refused = chain.open(dir).err().unwrap().to_string();
    assert!(refused.contains("ends at block 7"), "{refused}");
    std::fs::remove_dir_all(dir.join("index")).unwrap();
    let index = chain.open(dir).unwrap();
    assert_eq!([5, 9].map(|h| find(&index, h)), [None, Some(9)]);
}

#[test]
fn an_error_ends_only_the_index() {
    let dir = tempfile::tempdir().unwrap();
    let mut chain = Chain::new(dir.path(), 0);
    let index = chain.open(dir.path()).unwrap();
    let (blocks, committed) = broadcast::channel(8);
    blocks.send(Arc::new(chain.next())).unwrap();
    // It does not link to the block before.
    let mut other = chain.next();
    let mut block = (*other.block).clone();
    block.header.last_block_id.hash = vec![9; 32].into();
    other.block = Arc::new(block);
    blocks.send(Arc::new(other)).unwrap();

    // Returns although the executor is still there.
    index.follow(committed);
    let start = Instant::now();
    let failed = index.tx(&[1; 32]).unwrap_err().to_string();
    assert!(failed.contains("index has stopped"), "{failed}");
    index.height_of_eth_tx(&[1; 32]).unwrap_err();
    assert!(start.elapsed() < Duration::from_secs(1));
    drop(index);

    // The next start reads the block from the store.
    let index = chain.open(dir.path()).unwrap();
    assert_eq!([1, 2].map(|h| find(&index, h)), [Some(1), Some(2)]);
}
