//! The two header commitments that cover what search stores: `data_hash` over
//! the transactions and `last_results_hash` over their results.

use nibiru_search_types::TxRecord;
use sha2::{Digest, Sha256};

pub type Hash = [u8; 32];

pub fn sha256(bytes: &[u8]) -> Hash {
    Sha256::digest(bytes).into()
}

/// RFC 6962 Merkle root, as in `bft/crypto/merkle`.
pub fn merkle_root(leaves: &[Vec<u8>]) -> Hash {
    match leaves {
        [] => sha256(&[]),
        [leaf] => Sha256::new()
            .chain_update([0])
            .chain_update(leaf)
            .finalize()
            .into(),
        _ => {
            let split = leaves.len().next_power_of_two() / 2;
            Sha256::new()
                .chain_update([1])
                .chain_update(merkle_root(&leaves[..split]))
                .chain_update(merkle_root(&leaves[split..]))
                .finalize()
                .into()
        }
    }
}

/// Header `data_hash`: the leaves are transaction hashes.
pub fn data_hash(txs: &[TxRecord]) -> Hash {
    merkle_root(&txs.iter().map(|tx| tx.hash.to_vec()).collect::<Vec<_>>())
}

/// `last_results_hash` of the next header. The leaves are protobuf
/// `ExecTxResult`s holding only code, data and gas. Logs, codespaces and
/// events are not covered by any commitment.
pub fn results_hash(txs: &[TxRecord]) -> Hash {
    merkle_root(&txs.iter().map(result_leaf).collect::<Vec<_>>())
}

fn result_leaf(tx: &TxRecord) -> Vec<u8> {
    let mut out = Vec::with_capacity(tx.data.len() + 32);
    let mut varint_field = |tag: u8, value: u64, bytes: &[u8]| {
        if value == 0 {
            return;
        }
        out.push(tag);
        let mut rest = value;
        while rest > 0x7f {
            out.push(rest as u8 | 0x80);
            rest >>= 7;
        }
        out.push(rest as u8);
        out.extend_from_slice(bytes);
    };
    varint_field(0x08, tx.code.into(), &[]);
    varint_field(0x12, tx.data.len() as u64, &tx.data);
    varint_field(0x28, tx.gas_wanted as u64, &[]);
    varint_field(0x30, tx.gas_used as u64, &[]);
    out
}
