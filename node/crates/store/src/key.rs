//! Key layout, byte for byte that of `lib/cosmos-sdk/store/flat/flat.go`.

use nibiru_node_types::{Error, Result};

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

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn store_keys_round_trip_and_keep_order() {
        let parts: [&[u8]; 9] = [
            b"", b"\0", b"\0\0", b"\0\x01", b"\0\xff", b"\x01", b"a", b"a\0", b"b",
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
