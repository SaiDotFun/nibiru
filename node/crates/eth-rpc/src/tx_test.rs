use alloy_primitives::hex;
use k256::ecdsa::SigningKey;

use super::*;

fn signed(mut tx: EthTx) -> EthTx {
    let key = SigningKey::from_bytes(&[7; 32].into()).unwrap();
    let mut unsigned = tx.clone();
    if tx.kind == EthTxKind::Legacy {
        // EIP-155: the chain ID stands where the signature will be.
        unsigned.v = tx.chain_id.to_be_bytes_trimmed_vec();
    }
    let mut bytes = rlp::encode(&unsigned);
    if tx.kind != EthTxKind::Legacy {
        // The signing payload has no signature fields at all.
        let mut list = &bytes[1..];
        let header = alloy_rlp::Header::decode(&mut list).unwrap();
        let body = &list[..header.payload_length - 3];
        bytes = [vec![bytes[0]], rlp::list(body)].concat();
    }
    let (signature, id) =
        key.sign_prehash_recoverable(&keccak256(bytes)[..]).unwrap();
    let trim = |b: &[u8]| U256::from_be_slice(b).to_be_bytes_trimmed_vec();
    tx.r = trim(&signature.r().to_bytes());
    tx.s = trim(&signature.s().to_bytes());
    let parity = U256::from(id.to_byte());
    tx.v = match tx.kind {
        EthTxKind::Legacy => {
            tx.chain_id * U256::from(2) + U256::from(35) + parity
        }
        _ => parity,
    }
    .to_be_bytes_trimmed_vec();
    tx.hash = keccak256(rlp::encode(&tx)).0;
    tx
}

fn sample(kind: EthTxKind) -> EthTx {
    let accesses = vec![([3; 20], vec![[4; 32], [0; 32]]), ([5; 20], vec![])];
    signed(EthTx {
        kind,
        chain_id: U256::from(6900),
        nonce: 200,
        gas_limit: 90_000,
        gas_fee_cap: U256::from(3_000_000_000_000u64),
        gas_tip_cap: match kind {
            EthTxKind::DynamicFee => U256::from(1),
            _ => U256::from(3_000_000_000_000u64),
        },
        to: (kind != EthTxKind::AccessList).then_some([9; 20]),
        value: U256::from(1) << 80,
        data: vec![0, 1, 2],
        access_list: match kind {
            EthTxKind::Legacy => vec![],
            _ => accesses,
        },
        v: vec![],
        r: vec![],
        s: vec![],
        hash: [0; 32],
    })
}

/// alloy decodes and hashes on its own, n3's crate reads the Cosmos form.
#[test]
fn raw_transactions_survive_the_way_through_a_cosmos_transaction() {
    let key = SigningKey::from_bytes(&[7; 32].into()).unwrap();
    let from = Address::from_private_key(&key);
    for kind in [
        EthTxKind::Legacy,
        EthTxKind::AccessList,
        EthTxKind::DynamicFee,
    ] {
        let tx = sample(kind);
        let decoded = decode_raw(&rlp::encode(&tx)).unwrap();
        assert_eq!(format!("{decoded:?}"), format!("{tx:?}"));

        let cosmos = nibiru_node_tx::decode(&cosmos_tx(&tx)).unwrap();
        assert!(cosmos.is_eth());
        let back = eth_tx(&cosmos, 0).unwrap();
        assert_eq!(format!("{back:?}"), format!("{tx:?}"));
        assert_eq!(back.sender(back.chain_id).unwrap(), from.0 .0);
    }
}

#[test]
fn the_fee_is_the_effective_price_and_at_least_the_base_fee() {
    let fee = |tx: &EthTx| {
        let raw = TxRaw::decode(&cosmos_tx(tx)[..]).unwrap();
        let auth = AuthInfo::decode(&raw.auth_info_bytes[..]).unwrap();
        auth.fee
            .unwrap()
            .amount
            .first()
            .map_or(String::new(), |c| c.amount.clone())
    };
    let mut tx = sample(EthTxKind::Legacy);
    assert_eq!(fee(&tx), "270000");
    // Tip of 1 wei on the base fee of 1 unibi: rounded down.
    assert_eq!(fee(&sample(EthTxKind::DynamicFee)), "90000");
    (tx.gas_fee_cap, tx.gas_tip_cap) = (U256::ZERO, U256::ZERO);
    assert_eq!(fee(&tx), "90000");
    tx.gas_limit = 0;
    assert_eq!(fee(&tx), "");
}

#[test]
fn bad_raw_transactions_are_errors() {
    let good = rlp::encode(&sample(EthTxKind::DynamicFee));
    for end in 0..good.len() {
        assert!(decode_raw(&good[..end]).is_err());
    }
    let long = [&good[..], &[0]].concat();
    assert!(decode_raw(&long).is_err());
    let e = decode_raw(&hex!("03c0")).unwrap_err();
    assert!(e.message.ends_with("transaction type not supported"));
}

/// Go wrapped the transactions of the recorded blocks.
#[test]
fn wraps_transactions_like_go() {
    use base64::prelude::{Engine, BASE64_STANDARD};
    let all: Value =
        serde_json::from_str(include_str!("../testdata/recorded.json")).unwrap();
    let mut checked = 0;
    for (key, reply) in all["bft"].as_object().unwrap() {
        if !key.starts_with("[\"block\"") {
            continue;
        }
        let txs = reply["result"]["block"]["data"]["txs"].as_array();
        for tx in txs.into_iter().flatten() {
            let bytes = BASE64_STANDARD.decode(tx.as_str().unwrap()).unwrap();
            let Ok(cosmos) = nibiru_node_tx::decode(&bytes) else {
                continue;
            };
            if !cosmos.is_eth() {
                continue;
            }
            let eth = eth_tx(&cosmos, 0).unwrap();
            assert_eq!(hex::encode(cosmos_tx(&eth)), hex::encode(&bytes));
            checked += 1;
        }
    }
    assert!(checked >= 6, "only {checked} transactions");
}
