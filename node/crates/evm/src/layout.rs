//! Where the Go node keeps contract code and storage slots, byte for byte.

use nibiru_node_fees::Account;
use nibiru_node_store::store_key;
use nibiru_node_types::{Error, KvRead, KvWrite, Result};
use revm::primitives::{hex, Address, B256, KECCAK_EMPTY, U256};

pub const EVM: &str = "evm";
pub const WASM: &str = "wasm";

pub fn code_key(hash: &B256) -> Vec<u8> {
    store_key(EVM, &[&[1], &hash[..]].concat())
}

pub fn slot_key(addr: &Address, slot: U256) -> Vec<u8> {
    store_key(EVM, &[&[2], &addr[..], &slot.to_be_bytes::<32>()].concat())
}

pub fn load_slot(kv: &dyn KvRead, addr: &Address, slot: U256) -> Result<U256> {
    kv.get(&slot_key(addr, slot)).map(slot_value)
}

/// Like geth's BytesToHash: keep the last 32 bytes, pad on the left.
pub fn slot_value(record: Option<Vec<u8>>) -> U256 {
    let v = record.unwrap_or_default();
    U256::from_be_slice(&v[v.len().saturating_sub(32)..])
}

pub fn store_slot(
    kv: &mut dyn KvWrite,
    addr: &Address,
    slot: U256,
    value: U256,
) -> Result<()> {
    let key = slot_key(addr, slot);
    if value.is_zero() {
        kv.delete(&key)
    } else {
        kv.set(&key, &value.to_be_bytes::<32>())
    }
}

/// `KECCAK_EMPTY` for account types that cannot hold code.
pub fn code_hash(account: &Account) -> B256 {
    match account {
        Account::Eth(a) => hex_to_hash(&a.code_hash),
        _ => KECCAK_EMPTY,
    }
}

/// `common.HexToHash`, which accepts any text: it stops at the first bad pair
/// of digits, keeps the last 32 bytes, and pads on the left.
fn hex_to_hash(text: &str) -> B256 {
    let digits = text
        .strip_prefix("0x")
        .or_else(|| text.strip_prefix("0X"))
        .unwrap_or(text);
    let digits = if digits.len() % 2 == 1 {
        format!("0{digits}")
    } else {
        digits.to_string()
    };
    let raw: Vec<u8> = digits
        .as_bytes()
        .chunks(2)
        .map_while(|pair| hex::decode(pair).ok()?.pop())
        .collect();
    B256::left_padding_from(&raw[raw.len().saturating_sub(32)..])
}

pub fn set_code_hash(account: &mut Account, hash: B256) {
    if let Account::Eth(a) = account {
        a.code_hash = hex::encode_prefixed(hash);
    }
}

/// The account whose coins back `addr`: a registered alias stands for its
/// 32-byte Wasm contract. Code, nonce and storage keep the EVM address.
pub fn bank_address(
    kv: &dyn KvRead,
    registry: Option<&[u8]>,
    addr: Address,
) -> Result<Vec<u8>> {
    if let Some(registry) = registry {
        match kv.get(&alias_key(registry, 2, &addr[..]))? {
            Some(a) if a.len() == 32 => return Ok(a),
            Some(a) if !a.is_empty() => return Err(corrupt("wasm alias")),
            _ => {}
        }
    }
    Ok(addr.to_vec())
}

/// A record of the alias registry contract: 1 maps contract to alias, 2 back.
pub fn alias_key(registry: &[u8], map: u8, addr: &[u8]) -> Vec<u8> {
    store_key(WASM, &[&[3], registry, &[map], addr].concat())
}

pub(crate) fn corrupt(what: &str) -> Error {
    Error::Store(format!("corrupt record: {what}"))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn code_hashes_read_like_gos_hex_to_hash() {
        let last = |b| B256::with_last_byte(b);
        assert_eq!(hex_to_hash(""), B256::ZERO);
        assert_eq!(hex_to_hash("0x5"), last(5));
        assert_eq!(hex_to_hash("0X05zz07"), last(5));
        assert_eq!(
            hex_to_hash(&hex::encode_prefixed(KECCAK_EMPTY)),
            KECCAK_EMPTY
        );
        assert_eq!(
            hex_to_hash(&format!("0xff{}", hex::encode(last(9)))),
            last(9)
        );
    }
}
