//! Keys of the `wasm` store, as in x/wasm/types/keys.go.

use nibiru_node_store::store_key;
use sha2::{Digest, Sha256};

use crate::proto::AbsoluteTxPosition;

pub const STORE: &str = "wasm";

fn key(prefix: u8, parts: &[&[u8]]) -> Vec<u8> {
    let mut out = store_key(STORE, &[prefix]);
    parts.iter().for_each(|part| out.extend_from_slice(part));
    out
}

pub fn code(id: u64) -> Vec<u8> {
    key(0x01, &[&id.to_be_bytes()])
}
pub fn contract(addr: &[u8]) -> Vec<u8> {
    key(0x02, &[addr])
}
/// Prefix of one contract's own records.
pub fn contract_store(addr: &[u8]) -> Vec<u8> {
    key(0x03, &[addr])
}
pub fn last_code_id() -> Vec<u8> {
    key(0x04, &[b"lastCodeId"])
}
pub fn last_contract_id() -> Vec<u8> {
    key(0x04, &[b"lastContractId"])
}
pub fn history(addr: &[u8]) -> Vec<u8> {
    key(0x05, &[addr])
}
pub fn by_code(id: u64, updated: &AbsoluteTxPosition, addr: &[u8]) -> Vec<u8> {
    key(0x06, &[&id.to_be_bytes(), &position(updated), addr])
}
pub fn pinned(id: u64) -> Vec<u8> {
    key(0x07, &[&id.to_be_bytes()])
}
pub fn pinned_prefix() -> Vec<u8> {
    key(0x07, &[])
}
pub fn tx_counter() -> Vec<u8> {
    key(0x08, &[])
}
pub fn by_creator(
    creator: &[u8],
    created: &AbsoluteTxPosition,
    addr: &[u8],
) -> Vec<u8> {
    key(
        0x09,
        &[&[creator.len() as u8], creator, &position(created), addr],
    )
}
pub fn params() -> Vec<u8> {
    key(0x10, &[])
}
pub fn x_contract(role: &str) -> Vec<u8> {
    key(0x11, &[role.as_bytes()])
}
pub fn x_role(addr: &[u8]) -> Vec<u8> {
    key(0x12, &[addr])
}

fn position(p: &AbsoluteTxPosition) -> [u8; 16] {
    let mut out = [0; 16];
    out[..8].copy_from_slice(&p.block_height.to_be_bytes());
    out[8..].copy_from_slice(&p.tx_index.to_be_bytes());
    out
}

/// The first key after every key that starts with `prefix`.
pub(crate) fn prefix_end(prefix: &[u8]) -> Vec<u8> {
    let mut end = prefix.to_vec();
    while let Some(last) = end.pop() {
        if last != 0xFF {
            end.push(last + 1);
            break;
        }
    }
    end
}

/// Address of a contract created by a code and instance sequence.
pub fn classic_address(code_id: u64, instance_id: u64) -> Vec<u8> {
    module_address(&[&code_id.to_be_bytes(), &instance_id.to_be_bytes()])
}

/// Address of a contract created by `MsgInstantiateContract2`.
pub fn predictable_address(
    checksum: &[u8],
    creator: &[u8],
    salt: &[u8],
    msg: &[u8],
) -> Vec<u8> {
    let lens =
        [checksum, creator, salt, msg].map(|p| (p.len() as u64).to_be_bytes());
    module_address(&[
        &lens[0], checksum, &lens[1], creator, &lens[2], salt, &lens[3], msg,
    ])
}

fn module_address(parts: &[&[u8]]) -> Vec<u8> {
    let mut hash = Sha256::new()
        .chain_update(Sha256::digest("module"))
        .chain_update(b"wasm\0");
    parts.iter().for_each(|part| hash.update(part));
    hash.finalize().to_vec()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn prefix_end_carries_over_ff() {
        assert_eq!(prefix_end(&[1, 0xFF, 0xFF]), vec![2]);
        assert_eq!(prefix_end(&[1, 2]), vec![1, 3]);
    }
}
