//! Key layout, byte for byte that of `lib/cosmos-sdk/store/flat/flat.go`.

use nibiru_node_types::{Error, Result};

/// Physical record namespaces: the first byte of every database key.
pub(crate) const LIVE: u8 = 0x01;
pub(crate) const HISTORY: u8 = 0x02;
pub(crate) const CHANGED: u8 = 0x03;
const SUMMARY: u8 = 0x04;
const META: u8 = 0x05;

/// Appends an order-preserving, self-delimiting encoding of `b`: 0x00 becomes
/// 0x00 0xFF, and 0x00 0x01 terminates.
pub fn append_escaped(dst: &mut Vec<u8>, b: &[u8]) {
    for &c in b {
        dst.push(c);
        if c == 0 {
            dst.push(0xFF);
        }
    }
    dst.extend_from_slice(&[0x00, 0x01]);
}

/// Decodes one [`append_escaped`] component and returns the remainder.
pub fn cut_escaped(src: &[u8]) -> Result<(Vec<u8>, &[u8])> {
    let mut out = Vec::new();
    let mut i = 0;
    while let Some(&c) = src.get(i) {
        match (c, src.get(i + 1)) {
            (0, Some(0x01)) => return Ok((out, &src[i + 2..])),
            (0, Some(0xFF)) => i += 1,
            (0, _) => break,
            _ => {}
        }
        out.push(c);
        i += 1;
    }
    Err(Error::Store("corrupt escaped key".into()))
}

/// The state key of `key` in `store`: `escaped(store) | key`, which is Go's
/// `flat.LiveKey` without its namespace byte.
pub fn store_key(store: &str, key: &[u8]) -> Vec<u8> {
    let mut out = Vec::with_capacity(store.len() + 2 + key.len());
    append_escaped(&mut out, store.as_bytes());
    out.extend_from_slice(key);
    out
}

/// The inverse of [`store_key`].
pub fn split_store_key(state_key: &[u8]) -> Result<(String, &[u8])> {
    let (store, key) = cut_escaped(state_key)?;
    let store = String::from_utf8(store)
        .map_err(|_| Error::Store("store name is not UTF-8".into()))?;
    Ok((store, key))
}

/// `LIVE | state key`: the current value.
pub(crate) fn live_key(state_key: &[u8]) -> Vec<u8> {
    [&[LIVE], state_key].concat()
}

/// `HISTORY | escaped(store) | escaped(key)`. Followed by a big-endian height
/// it is the key of the state before that height's change.
pub(crate) fn history_prefix(state_key: &[u8]) -> Result<Vec<u8>> {
    let (store, key) = cut_escaped(state_key)?;
    let mut out = vec![HISTORY];
    append_escaped(&mut out, &store);
    append_escaped(&mut out, key);
    Ok(out)
}

/// The first history key at or after `bound`, a bound on state keys.
///
/// A bound that ends inside the store name sorts against history keys as it
/// is, because both layouts begin with the same escaped store name.
pub(crate) fn history_bound(bound: &[u8]) -> Vec<u8> {
    history_prefix(bound).unwrap_or_else(|_| [&[HISTORY], bound].concat())
}

/// The state key and height of a history key.
pub(crate) fn split_history_key(key: &[u8]) -> Result<(Vec<u8>, u64)> {
    let (store, rest) = cut_escaped(&key[1..])?;
    let (key, height) = cut_escaped(rest)?;
    let mut state_key = Vec::with_capacity(store.len() + 2 + key.len());
    append_escaped(&mut state_key, &store);
    state_key.extend_from_slice(&key);
    Ok((state_key, decode_height(height)?))
}

/// `CHANGED | height | state key`, for pruning.
pub(crate) fn changed_key(height: u64, state_key: &[u8]) -> Vec<u8> {
    [&[CHANGED], &height.to_be_bytes()[..], state_key].concat()
}

pub(crate) fn summary_key(store: &str) -> Vec<u8> {
    [&[SUMMARY], store.as_bytes()].concat()
}

pub(crate) fn meta_key(name: &str) -> Vec<u8> {
    [&[META], name.as_bytes()].concat()
}

/// The commit info of one height.
pub(crate) fn commit_key(height: u64) -> Vec<u8> {
    [&meta_key("commit/")[..], &height.to_be_bytes()].concat()
}

pub(crate) fn decode_height(b: &[u8]) -> Result<u64> {
    let b = b
        .try_into()
        .map_err(|_| Error::Store("corrupt height".into()))?;
    Ok(u64::from_be_bytes(b))
}

/// Encodes a prior state: 0x00 for absent, 0x01 and the bytes for present.
pub(crate) fn encode_prior(value: Option<&[u8]>) -> Vec<u8> {
    value.map_or(vec![0], |v| [&[1], v].concat())
}

pub(crate) fn decode_prior(b: &[u8]) -> Result<Option<Vec<u8>>> {
    match b {
        [0] => Ok(None),
        [1, value @ ..] => Ok(Some(value.to_vec())),
        _ => Err(Error::Store("corrupt prior state".into())),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn store_keys_round_trip_and_keep_order() {
        let parts: [&[u8]; 9] = [
            b"", b"\0", b"\0\0", b"\0\x01", b"\0\xff", b"\x01", b"a", b"a\0",
            b"b",
        ];
        for a in parts {
            for b in parts {
                let (mut x, mut y) = (vec![], vec![]);
                append_escaped(&mut x, a);
                append_escaped(&mut y, b);
                assert_eq!(x.cmp(&y), a.cmp(b), "{a:?} {b:?}");
                x.extend_from_slice(b);
                assert_eq!(cut_escaped(&x).unwrap(), (a.to_vec(), b));
            }
        }
        assert_eq!(store_key("bank", b"\0k"), b"bank\0\x01\0k");
        assert_eq!(
            split_store_key(b"bank\0\x01\0k").unwrap(),
            ("bank".into(), &b"\0k"[..])
        );
    }

    #[test]
    fn malformed_escapes_are_rejected() {
        for bad in [&b""[..], b"bank", b"bank\0", b"bank\0\x02k", b"\0\0"] {
            assert!(cut_escaped(bad).is_err(), "{bad:?}");
        }
    }
}
