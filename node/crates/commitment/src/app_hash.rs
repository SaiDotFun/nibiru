use std::collections::BTreeMap;

use sha2::{Digest, Sha256};

/// The app hash: a Merkle root over (store name, checksum) in name order, as
/// Go's `CommitInfo.Hash` computes it.
///
/// # Panics
/// If `stores` is empty, which has no root.
pub fn app_hash(stores: &BTreeMap<String, [u8; 32]>) -> [u8; 32] {
    let leaves: Vec<[u8; 32]> = stores
        .iter()
        .map(|(name, checksum)| {
            let mut leaf = vec![0];
            put_uvarint(&mut leaf, name.len());
            leaf.extend_from_slice(name.as_bytes());
            put_uvarint(&mut leaf, 32);
            leaf.extend_from_slice(&Sha256::digest(checksum));
            Sha256::digest(leaf).into()
        })
        .collect();
    root(&leaves)
}

fn root(nodes: &[[u8; 32]]) -> [u8; 32] {
    match nodes {
        [] => panic!("app hash needs at least one store"),
        [leaf] => *leaf,
        _ => {
            // The largest power of two below the length goes left.
            let split = nodes.len().next_power_of_two() / 2;
            Sha256::new()
                .chain_update([1])
                .chain_update(root(&nodes[..split]))
                .chain_update(root(&nodes[split..]))
                .finalize()
                .into()
        }
    }
}

fn put_uvarint(dst: &mut Vec<u8>, mut n: usize) {
    while n >= 0x80 {
        dst.push(n as u8 | 0x80);
        n >>= 7;
    }
    dst.push(n as u8);
}

#[cfg(test)]
mod tests {
    use super::*;

    #[derive(serde::Deserialize)]
    struct Store {
        name: String,
        checksum: String,
    }
    #[derive(serde::Deserialize)]
    struct Vector {
        stores: Vec<Store>,
        app_hash: String,
    }

    #[test]
    fn matches_the_go_commit_info_hash() {
        let vectors: Vec<Vector> =
            serde_json::from_str(include_str!("../testdata/app_hash.json"))
                .unwrap();
        assert_eq!(vectors.len(), 9);
        for v in vectors {
            let stores = v
                .stores
                .into_iter()
                .map(|s| {
                    let sum = hex::decode(s.checksum).unwrap();
                    (s.name, sum.try_into().unwrap())
                })
                .collect();
            assert_eq!(hex::encode(app_hash(&stores)), v.app_hash);
        }
    }
}
