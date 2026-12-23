//! The recorded Go chain in a store, and the evidence vectors about it.

use std::path::Path;
use std::sync::Arc;

use nibiru_bft_state::{init_chain_state, next_state, Store};
use nibiru_bft_types::proto::{
    abci, evidence as pbe, state as state_pb, types as pb, Message,
};
use nibiru_bft_types::*;

use crate::Pool;

pub struct Chain {
    pub dir: tempfile::TempDir,
    pub store: Arc<Store>,
    pub state: State,
}

fn read(path: &str) -> Vec<u8> {
    let path = format!("{}/{path}", env!("CARGO_MANIFEST_DIR"));
    std::fs::read(&path).unwrap_or_else(|e| panic!("{path}: {e}"))
}

pub fn chain() -> Chain {
    let dir = tempfile::tempdir().unwrap();
    let store = Store::open(&dir.path().join("bft.redb")).unwrap();
    let mut file = Bytes::from(read("../bft/testdata/chain/blocks"));
    let first = pb::Block::decode_length_delimited(&mut file.clone()).unwrap();
    let first = first.header.unwrap();
    let genesis = read("../bft/testdata/chain/genesis_state");
    let genesis = state_pb::State::decode(&genesis[..]).unwrap();
    let mut state = State::try_from(genesis).unwrap();
    state.version = first.version.into();
    let answer = abci::ResponseInitChain {
        app_hash: first.app_hash,
        ..Default::default()
    };
    state = init_chain_state(state, &answer).unwrap();
    store.save_state(&state).unwrap();
    while !file.is_empty() {
        let block = pb::Block::decode_length_delimited(&mut file).unwrap();
        let seen = pb::Commit::decode_length_delimited(&mut file).unwrap();
        let results =
            abci::ResponseFinalizeBlock::decode_length_delimited(&mut file)
                .unwrap();
        let block = Block::try_from(block).unwrap();
        let seen = Commit::try_from(seen).unwrap();
        let id = seen.block_id.clone();
        store
            .save_block(&block, &block.part_set(), &seen.into(), false)
            .unwrap();
        state = next_state(&state, id, &block.header, block.txs.len(), &results)
            .unwrap();
        store.save_state(&state).unwrap();
    }
    let store = Arc::new(store);
    Chain { dir, store, state }
}

impl Chain {
    /// The pool in the file `name`, new or as it was left.
    pub fn pool(&self, name: &str) -> Pool {
        Pool::open(&self.path().join(name), self.store.clone()).unwrap()
    }

    fn path(&self) -> &Path {
        self.dir.path()
    }
}

pub struct Vector {
    pub name: String,
    pub limits: EvidenceParams,
    /// Whether Go's pool accepts it.
    pub accepted: bool,
    pub bytes: Vec<u8>,
}

/// What `testdata/gen` wrote.
pub fn vectors(chain: &Chain) -> Vec<Vector> {
    let mut limits = chain.state.consensus_params.evidence;
    let mut vectors = Vec::new();
    for line in String::from_utf8(read("testdata/vectors")).unwrap().lines() {
        let [name, second, third] =
            line.split(' ').collect::<Vec<_>>().try_into().unwrap();
        if name == "limits" {
            limits.max_age_num_blocks = second.parse().unwrap();
            limits.max_age_nanos = third.parse().unwrap();
            continue;
        }
        vectors.push(Vector {
            name: name.into(),
            limits,
            accepted: second.parse().unwrap(),
            bytes: hex::decode(third).unwrap(),
        });
    }
    vectors
}

pub fn decode(bytes: &[u8]) -> Result<Evidence> {
    pbe::Evidence::decode(bytes).unwrap().try_into()
}

/// The valid evidence with this name.
pub fn evidence(chain: &Chain, name: &str) -> Evidence {
    let vector = vectors(chain).into_iter().find(|v| v.name == name);
    decode(&vector.unwrap().bytes).unwrap()
}
