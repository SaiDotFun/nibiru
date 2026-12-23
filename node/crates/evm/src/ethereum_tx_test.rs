//! Replays `MsgEthereumTx` messages and an end block recorded from the Go
//! keeper, and compares response bytes, events and state.

use crate::vectors_test::{
    batch, config, go_json, show, vectors, Block, Event, Records, Tx,
};
use crate::{
    end_block, execute_ethereum_tx, BlockProgress, EthereumTx, EthereumTxError,
    FunToken, Message, Precompile,
};
use nibiru_node_fees::Accounts;
use nibiru_node_store::{apply, store_key, Overlay};
use nibiru_node_types::{KvRead, KvWrite, MemStore};
use revm::primitives::{hex, Address, B256, U256};
use serde::Deserialize;

#[derive(Deserialize)]
struct File {
    block: Block,
    block_hash: String,
    state: Records,
    start_delta: String,
    txs: Vec<EthTx>,
    end_events: Vec<Event>,
    end_diff: Records,
}

#[derive(Deserialize)]
struct EthTx {
    #[serde(flatten)]
    tx: Tx,
    tx_type: u8,
    eth_hash: String,
    cosmos_hash: String,
    ante_events: usize,
    response: String,
}

fn events(events: Vec<nibiru_node_types::Event>) -> Vec<Event> {
    events
        .into_iter()
        .map(|e| Event {
            kind: e.kind,
            attributes: e.attributes,
        })
        .collect()
}

#[test]
fn ethereum_txs_match_go() {
    assert_replays(&vectors("ethereum_tx.json"));
}

#[test]
fn random_ethereum_txs_match_go() {
    assert_replays(&vectors("random_ethereum_tx.json"));
}

pub(crate) fn assert_replays(text: &str) {
    let file: File = serde_json::from_str(text).unwrap();
    let mut state = MemStore::default();
    apply(batch(&file.state), &mut state).unwrap();
    let delta = U256::from_str_radix(&file.start_delta, 10).unwrap();
    let key = store_key("transient_bank", &[&[16][..], &[0; 8]].concat());
    state.set(&key, &delta.to_be_bytes::<32>()).unwrap();
    let precompiles: [&dyn Precompile; 1] = [&FunToken];
    let block = config(&file.block, &precompiles, true);
    let mut progress = BlockProgress::default();
    for t in &file.txs {
        let name = &t.tx.name;
        apply(batch(&t.tx.before), &mut state).unwrap();
        let tx = EthereumTx {
            msg: t.tx.message(),
            hash: t.eth_hash.parse().unwrap(),
            tx_type: t.tx_type,
            paid_per_gas: Some(U256::from(t.tx.gas_price)),
            cosmos_hash: hex::decode(&t.cosmos_hash)
                .unwrap()
                .try_into()
                .unwrap(),
            block_hash: file.block_hash.parse().unwrap(),
            ante_events: t.ante_events,
        };
        let out =
            execute_ethereum_tx(&state, &block, &mut progress, &tx).unwrap();
        assert_eq!(go_json(&out.vm_error), t.tx.vm_error, "{name}");
        assert_eq!(out.gas_used, t.tx.gas_used, "{name}");
        assert_eq!(events(out.events), t.tx.events, "{name}");
        assert_eq!(hex::encode_prefixed(&out.response), t.response, "{name}");
        let mut writes = out.writes.clone();
        writes.retain(|k, v| {
            !k.starts_with(b"transient_") && state.get(k).unwrap() != *v
        });
        assert_eq!(show(&writes), show(&batch(&t.tx.diff)), "{name}");
        apply(out.writes, &mut state).unwrap();
    }
    let mut store = Overlay::new(&state);
    let got = end_block(&mut store, &progress.bloom).unwrap();
    assert_eq!(events(got), file.end_events);
    let mut writes = store.into_batch();
    writes.retain(|k, _| !k.starts_with(b"transient_"));
    assert_eq!(show(&writes), show(&batch(&file.end_diff)));
}

#[test]
fn a_failed_refund_leaves_the_block_progress_alone() {
    let text = vectors("ethereum_tx.json");
    let file: File = serde_json::from_str(&text).unwrap();
    let precompiles: [&dyn Precompile; 1] = [&FunToken];
    let block = config(&file.block, &precompiles, true);
    let from = Address::repeat_byte(7);
    let mut state = MemStore::default();
    Accounts::create(&mut state, &from[..]).unwrap();
    // PUSH0 PUSH0 LOG0 as init code: it succeeds and emits a log.
    let msg = Message {
        from,
        gas_limit: 100_000,
        data: vec![0x5f, 0x5f, 0xa0].into(),
        ..Default::default()
    };
    let mut tx = EthereumTx {
        msg,
        hash: B256::ZERO,
        tx_type: 0,
        paid_per_gas: Some(U256::ONE),
        cosmos_hash: [0; 32],
        block_hash: B256::ZERO,
        ante_events: 0,
    };
    let start = BlockProgress {
        tx_index: 3,
        log_count: 5,
        ..Default::default()
    };
    let mut progress = start.clone();
    // The fee collector holds nothing to refund from.
    let failed = execute_ethereum_tx(&state, &block, &mut progress, &tx);
    assert!(matches!(failed, Err(EthereumTxError::Refund(a, _)) if a == from));
    assert_eq!(progress, start);

    // The same transaction without a refund moves all three.
    tx.paid_per_gas = None;
    execute_ethereum_tx(&state, &block, &mut progress, &tx).unwrap();
    assert_eq!((progress.tx_index, progress.log_count), (4, 6));
    assert_ne!(progress.bloom, start.bloom);
}
