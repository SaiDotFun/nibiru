use super::*;
use serde_json::Value;

/// The root a client computes from the leaf, its position and the aunts, as
/// `computeHashFromAunts` in `bft/crypto/merkle/proof.go` does.
fn verify(
    index: usize,
    total: usize,
    leaf: Hash,
    aunts: &[Hash],
) -> Option<Hash> {
    if total == 1 {
        return aunts.is_empty().then_some(leaf);
    }
    let (last, rest) = aunts.split_last()?;
    let mut left = 1;
    while left * 2 < total {
        left *= 2;
    }
    Some(if index < left {
        inner(verify(index, left, leaf, rest)?, *last)
    } else {
        inner(*last, verify(index - left, total - left, leaf, rest)?)
    })
}

fn decode(value: &Value) -> Hash {
    BASE64_STANDARD
        .decode(value.as_str().unwrap())
        .unwrap()
        .try_into()
        .unwrap()
}

fn check(txs: &[Vec<u8>], root: Option<&str>) {
    let mut roots = Vec::new();
    for index in 0..txs.len() {
        let proof = serde_json::to_value(TxProof::new(txs, index)).unwrap();
        let path = &proof["proof"];
        assert_eq!(path["index"], index.to_string());
        assert_eq!(path["total"], txs.len().to_string());
        assert_eq!(proof["data"], BASE64_STANDARD.encode(&txs[index]));
        let leaf = Sha256::new()
            .chain_update([0])
            .chain_update(Sha256::digest(&txs[index]));
        let leaf: Hash = leaf.finalize().into();
        assert_eq!(decode(&path["leaf_hash"]), leaf);
        let aunts: Vec<Hash> = path["aunts"]
            .as_array()
            .unwrap()
            .iter()
            .map(decode)
            .collect();
        let computed = verify(index, txs.len(), leaf, &aunts)
            .expect("as many aunts as levels");
        assert_eq!(
            proof["root_hash"],
            hash(&computed),
            "{index} of {}",
            txs.len()
        );
        roots.push(proof["root_hash"].as_str().unwrap().to_string());
    }
    let root = root.unwrap_or(&roots[0]);
    assert!(
        roots.iter().all(|r| r == root),
        "{roots:?}, expected {root}"
    );
}

#[test]
fn every_position_in_blocks_of_every_shape_has_a_valid_proof() {
    for total in 1..=17 {
        let txs: Vec<Vec<u8>> =
            (0..total).map(|n| vec![n as u8; n + 1]).collect();
        check(&txs, None);
    }
}

/// Blocks from mainnet, against the `data_hash` in their headers.
#[test]
fn proofs_lead_to_the_data_hash_of_real_blocks() {
    for text in [
        include_str!("../../feed/fixtures/2.block.json"),
        include_str!("../../feed/fixtures/52553460.block.json"),
    ] {
        let reply: Value = serde_json::from_str(text).unwrap();
        let block = reply
            .pointer("/result/block")
            .or(reply.get("block"))
            .unwrap();
        let txs = block["data"]["txs"].as_array().unwrap();
        let txs: Vec<Vec<u8>> = txs
            .iter()
            .map(|tx| BASE64_STANDARD.decode(tx.as_str().unwrap()).unwrap())
            .collect();
        check(&txs, Some(block["header"]["data_hash"].as_str().unwrap()));
    }
}
