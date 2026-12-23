//! Follows a chain that Go validators made (`bft/testdata/record/main.go`).

use nibiru_bft_types::proto::{abci, state as state_pb, types as pb, Message};
use nibiru_bft_types::*;

use crate::{init_chain_state, next_state, validate_block, Store};

fn read(name: &str) -> Bytes {
    let path = format!(
        "{}/../bft/testdata/chain/{name}",
        env!("CARGO_MANIFEST_DIR")
    );
    std::fs::read(&path)
        .unwrap_or_else(|e| panic!("{path}: {e}"))
        .into()
}

fn read_state(name: &str) -> State {
    let bytes = read(name);
    let state = State::try_from(state_pb::State::decode(bytes.clone()).unwrap())
        .unwrap();
    assert_eq!(
        state_pb::State::from(&state).encode_to_vec(),
        bytes,
        "{name} encodes as in Go"
    );
    state
}

/// Every hash, signature, proposer and block time that Go computed comes out
/// the same here, and so does the state after the last block.
#[test]
fn follows_a_recorded_go_chain() {
    let dir = tempfile::tempdir().unwrap();
    let store = Store::open(&dir.path().join("bft.redb")).unwrap();
    let mut file = read("blocks");
    // The recording has no `InitChain` answer, but the first header shows it.
    let first = pb::Block::decode_length_delimited(&mut file.clone()).unwrap();
    let first = first.header.unwrap();
    let mut state = read_state("genesis_state");
    state.version = first.version.into();
    let answer = abci::ResponseInitChain {
        app_hash: first.app_hash,
        ..Default::default()
    };
    state = init_chain_state(state, &answer).unwrap();
    store.save_state(&state).unwrap();

    let (mut later_rounds, mut power_changes) = (0, 0);

    while !file.is_empty() {
        let block_pb = pb::Block::decode_length_delimited(&mut file).unwrap();
        let seen = pb::Commit::decode_length_delimited(&mut file).unwrap();
        let results =
            abci::ResponseFinalizeBlock::decode_length_delimited(&mut file)
                .unwrap();

        let block = Block::try_from(block_pb.clone()).unwrap();
        assert_eq!(block.encode(), block_pb.encode_to_vec());
        let seen = Commit::try_from(seen).unwrap();
        let height = block.header.height;
        let parts = block.part_set();
        let id = BlockId {
            hash: block.hash(),
            parts: parts.header().clone(),
        };
        assert_eq!(id, seen.block_id, "block ID at height {height}");
        state
            .validators
            .verify_commit(&state.chain_id, &id, height, &seen)
            .unwrap();
        validate_block(&state, &block, None, true).unwrap();

        // Each block was decided in the round that first proposed it, so this
        // node would have proposed the same block.
        let mut validators = state.validators.clone();
        if seen.round > 0 {
            validators.increment_proposer_priority(seen.round as u32);
            later_rounds += 1;
        }
        let proposer = validators.proposer().unwrap().address.clone();
        let own = state
            .make_block(
                height,
                block.txs.clone(),
                block.last_commit.clone(),
                vec![],
                proposer,
            )
            .unwrap();
        assert_eq!(own, block, "block at height {height}");

        power_changes += results.validator_updates.len();
        store
            .save_block(&block, &parts, &seen.into(), false)
            .unwrap();
        state = next_state(&state, id, &block.header, block.txs.len(), &results)
            .unwrap();
        store.save_state(&state).unwrap();
        assert_eq!(store.block(height).unwrap(), Some(block));
    }
    assert_eq!(state, read_state("state"));
    assert!(
        later_rounds > 0 && power_changes > 0,
        "the recording covers both"
    );
}
