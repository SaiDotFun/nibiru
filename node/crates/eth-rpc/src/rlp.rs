//! The canonical encoding of Ethereum transactions.

use alloy_rlp::{Encodable, Header};
use nibiru_node_tx::{EthTx, EthTxKind};

/// Wraps encoded items in a list.
pub fn list(items: &[u8]) -> Vec<u8> {
    let mut out = Vec::with_capacity(items.len() + 9);
    let header = Header {
        list: true,
        payload_length: items.len(),
    };
    header.encode(&mut out);
    out.extend_from_slice(items);
    out
}

/// The EIP-2718 encoding. Its Keccak-256 hash is the transaction's hash.
pub fn encode(tx: &EthTx) -> Vec<u8> {
    let mut f = Vec::new();
    if tx.kind != EthTxKind::Legacy {
        tx.chain_id.encode(&mut f);
    }
    tx.nonce.encode(&mut f);
    if tx.kind == EthTxKind::DynamicFee {
        tx.gas_tip_cap.encode(&mut f);
    }
    tx.gas_fee_cap.encode(&mut f);
    tx.gas_limit.encode(&mut f);
    tx.to.as_ref().map_or(&[][..], |a| &a[..]).encode(&mut f);
    tx.value.encode(&mut f);
    tx.data[..].encode(&mut f);
    if tx.kind != EthTxKind::Legacy {
        let mut tuples = Vec::new();
        for (address, keys) in &tx.access_list {
            let mut slots = Vec::new();
            for key in keys {
                key[..].encode(&mut slots);
            }
            let mut tuple = Vec::new();
            address[..].encode(&mut tuple);
            tuple.extend(list(&slots));
            tuples.extend(list(&tuple));
        }
        f.extend(list(&tuples));
    }
    for part in [&tx.v, &tx.r, &tx.s] {
        part[..].encode(&mut f);
    }
    let mut out = match tx.kind {
        EthTxKind::Legacy => vec![],
        _ => vec![super::tx::type_id(tx)],
    };
    out.extend(list(&f));
    out
}
