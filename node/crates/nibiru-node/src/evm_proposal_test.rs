use base64::{engine::general_purpose::STANDARD, Engine};
use nibiru_node_store::store_key;
use nibiru_node_types::{KvWrite, MemStore};

use super::*;

/// The Ethereum transactions of the recorded block, and the state before it.
fn recorded() -> (MemStore, String, Vec<Bytes>) {
    let json = include_str!("../testdata/evm_block.json");
    let file: serde_json::Value = serde_json::from_str(json).unwrap();
    let b64 = |v: &serde_json::Value| STANDARD.decode(v.as_str().unwrap());
    let mut state = MemStore::default();
    for (key, value) in file["state"].as_object().unwrap() {
        let (store, key) = key.split_once('/').unwrap();
        let key = store_key(store, &STANDARD.decode(key).unwrap());
        state.set(&key, &b64(value).unwrap()).unwrap();
    }
    let header = b64(&file["header"]).unwrap();
    let header: nibiru_bft_proto::types::Header =
        prost::Message::decode(&header[..]).unwrap();
    let txs = file["txs"].as_array().unwrap().iter();
    let txs = txs.map(|tx| b64(&tx["tx"]).unwrap().into()).collect();
    (
        state,
        String::from_utf8(header.chain_id.to_vec()).unwrap(),
        txs,
    )
}

/// Sender and nonce of what is offered while everything is taken.
fn offered(
    state: &MemStore,
    chain: &str,
    txs: &[Bytes],
) -> Vec<([u8; 20], u64)> {
    let chain_id = U256::from(eth_chain_id(chain));
    let mut all = vec![];
    let take = |bytes: &Bytes, gas| {
        let tx = nibiru_node_tx::decode(bytes).unwrap();
        let tx = tx.eth_msg().unwrap().tx().unwrap();
        assert_eq!(gas, tx.gas_limit);
        all.push((tx.sender(chain_id).unwrap(), tx.nonce));
        Ok(true)
    };
    order(state, chain, txs).unwrap().offer(take).unwrap();
    all
}

#[test]
fn a_senders_transactions_follow_its_nonces_up_to_a_gap() {
    let (state, chain, mut txs) = recorded();
    txs.reverse();
    let all = offered(&state, &chain, &txs);
    let mut next = HashMap::new();
    for (sender, nonce) in &all {
        let expected = next.entry(*sender).or_insert_with(|| {
            let account = Accounts::get(&state, sender).unwrap();
            account.map_or(0, |a| a.base().sequence)
        });
        assert_eq!(nonce, expected);
        *expected += 1;
    }
    let (sender, last) = next.into_iter().max_by_key(|(_, n)| *n).unwrap();
    let mine = all.iter().filter(|(s, _)| *s == sender).count() as u64;
    assert!(mine > 2, "{mine} transactions of one sender");

    // Without its second transaction, only the first one can run.
    let missing = last - mine + 1;
    let chain_id = U256::from(eth_chain_id(&chain));
    txs.retain(|bytes| {
        let tx = nibiru_node_tx::decode(bytes).and_then(|tx| tx.eth_msg());
        let Ok(tx) = tx.and_then(|msg| msg.tx()) else {
            return true;
        };
        (tx.sender(chain_id).ok(), tx.nonce) != (Some(sender), missing)
    });
    let left = offered(&state, &chain, &txs);
    let left: Vec<_> = left.iter().filter(|(s, _)| *s == sender).collect();
    assert_eq!(left, [&(sender, missing - 1)]);
}

#[test]
fn the_highest_priority_goes_first_and_a_declined_one_ends_its_sender() {
    let head = |name: &'static str, sender, nonce, priority, arrival| Head {
        priority,
        arrival: std::cmp::Reverse(arrival),
        gas: 1,
        bytes: Bytes::from_static(name.as_bytes()),
        sender: [sender; 20],
        nonce,
    };
    let order = || Order {
        heads: BinaryHeap::from([
            head("a0", 1, 0, 5, 3),
            head("b0", 2, 0, 7, 1),
            head("c0", 3, 0, 5, 2),
        ]),
        senders: HashMap::from([
            ([1; 20], BTreeMap::from([(1, head("a1", 1, 1, 9, 0))])),
            ([2; 20], BTreeMap::from([(1, head("b1", 2, 1, 6, 4))])),
            ([3; 20], BTreeMap::new()),
        ]),
    };
    let run = |declined: &str| {
        let mut seen = vec![];
        let take = |bytes: &Bytes, _| {
            let name = String::from_utf8(bytes.to_vec()).unwrap();
            let taken = name != declined;
            seen.push(name);
            Ok(taken)
        };
        order().offer(take).unwrap();
        seen
    };
    // `a1` pays most, but waits for `a0`. Of `a0` and `c0`, `c0` came first.
    assert_eq!(run(""), ["b0", "b1", "c0", "a0", "a1"]);
    assert_eq!(run("a0"), ["b0", "b1", "c0", "a0"]);
}
