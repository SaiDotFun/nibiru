//! Protobuf wire format. The `consume_*` functions follow
//! `google.golang.org/protobuf/encoding/protowire`, and `lax_varint` follows
//! the loops in gogoproto's generated code, which drop overflowing bits.

pub(crate) type Res<T> = std::result::Result<T, String>;

pub(crate) const VARINT: u8 = 0;
pub(crate) const FIXED64: u8 = 1;
pub(crate) const BYTES: u8 = 2;
pub(crate) const START_GROUP: u8 = 3;
pub(crate) const END_GROUP: u8 = 4;
pub(crate) const FIXED32: u8 = 5;

/// Returns the value and its length.
pub(crate) fn consume_varint(b: &[u8]) -> Res<(u64, usize)> {
    let mut v = 0u64;
    for (i, &byte) in b.iter().take(10).enumerate() {
        if i == 9 && byte > 1 {
            return Err("variable length integer overflow".into());
        }
        v |= u64::from(byte & 0x7f) << (7 * i);
        if byte < 0x80 {
            return Ok((v, i + 1));
        }
    }
    Err("unexpected end of varint".into())
}

pub(crate) fn lax_varint(b: &[u8]) -> Res<(u64, usize)> {
    let mut v = 0u64;
    for (i, &byte) in b.iter().take(10).enumerate() {
        v |= u64::from(byte & 0x7f) << (7 * i);
        if byte < 0x80 {
            return Ok((v, i + 1));
        }
    }
    Err("bad varint".into())
}

/// Returns the field number, wire type and length of a tag.
pub(crate) fn consume_tag(b: &[u8]) -> Res<(u32, u8, usize)> {
    let (v, n) = consume_varint(b)?;
    let num = v >> 3;
    if num == 0 || num > i32::MAX as u64 {
        return Err("invalid field number".into());
    }
    Ok((num as u32, (v & 7) as u8, n))
}

/// Splits a length-prefixed value into its content and total length.
pub(crate) fn consume_bytes(b: &[u8]) -> Res<(&[u8], usize)> {
    let (len, n) = consume_varint(b)?;
    let end = usize::try_from(len).ok().and_then(|l| l.checked_add(n));
    match end {
        Some(end) if end <= b.len() => Ok((&b[n..end], end)),
        _ => Err("unexpected end of bytes".into()),
    }
}

/// [`consume_bytes`] by the rules of gogoproto's generated code.
pub(crate) fn lax_bytes(b: &[u8]) -> Res<(&[u8], usize)> {
    let (len, n) = lax_varint(b)?;
    let end = usize::try_from(len).ok().and_then(|l| l.checked_add(n));
    match end {
        Some(end) if end <= b.len() => Ok((&b[n..end], end)),
        _ => Err("unexpected end of bytes".into()),
    }
}

/// Length of an unknown field with its tag. Like gogoproto's generated code,
/// it does not compare the number that ends a group with the one that began it.
pub(crate) fn lax_skip(b: &[u8]) -> Res<usize> {
    let (mut at, mut groups) = (0, 0u64);
    while at < b.len() {
        let (tag, n) = lax_varint(&b[at..])?;
        at += n;
        match (tag & 7) as u8 {
            VARINT => at += lax_varint(&b[at..])?.1,
            FIXED64 => at += 8,
            BYTES => at += lax_bytes(&b[at..])?.1,
            START_GROUP => groups += 1,
            END_GROUP if groups > 0 => groups -= 1,
            FIXED32 => at += 4,
            wire => return Err(format!("bad wire type {wire}")),
        }
        if groups == 0 && at <= b.len() {
            return Ok(at);
        }
    }
    Err("unexpected end of an unknown field".into())
}

/// Length of the value that follows a tag, including any group end tag.
pub(crate) fn consume_value(num: u32, wire: u8, b: &[u8]) -> Res<usize> {
    let mut at = 0;
    let mut groups: Vec<u32> = vec![];
    let (mut num, mut wire) = (num, wire);
    loop {
        let rest = &b[at..];
        match wire {
            VARINT => at += consume_varint(rest)?.1,
            BYTES => at += consume_bytes(rest)?.1,
            FIXED64 if rest.len() >= 8 => at += 8,
            FIXED32 if rest.len() >= 4 => at += 4,
            START_GROUP if groups.len() <= 10_000 => groups.push(num),
            END_GROUP if groups.pop() == Some(num) => {}
            _ => return Err(format!("bad value for wire type {wire}")),
        }
        if groups.is_empty() {
            return Ok(at);
        }
        let (next, next_wire, n) = consume_tag(&b[at..])?;
        (num, wire) = (next, next_wire);
        at += n;
    }
}

pub(crate) fn put_varint(out: &mut Vec<u8>, mut v: u64) {
    while v >= 0x80 {
        out.push(v as u8 | 0x80);
        v >>= 7;
    }
    out.push(v as u8);
}

pub(crate) fn put_bytes(out: &mut Vec<u8>, num: u32, value: &[u8]) {
    put_varint(out, u64::from(num) << 3 | u64::from(BYTES));
    put_varint(out, value.len() as u64);
    out.extend_from_slice(value);
}

/// Writes a scalar as proto3 does, leaving out zero.
pub(crate) fn put_uint(out: &mut Vec<u8>, num: u32, value: u64) {
    if value != 0 {
        put_varint(out, u64::from(num) << 3);
        put_varint(out, value);
    }
}
