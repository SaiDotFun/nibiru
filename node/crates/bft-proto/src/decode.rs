//! Decodes messages by the rules of the Go code. It rewrites them in canonical
//! form for prost.

use prost::bytes::Bytes;
use prost::{DecodeError, Message, Name};
use prost_types::{Duration, Timestamp};

type Result<T> = std::result::Result<T, DecodeError>;
type Fields = &'static [Field];

struct Field {
    number: i32,
    kind: Kind,
    repeat: Repeat,
}

/// What to do if the field comes again.
#[derive(Clone, Copy, PartialEq)]
enum Repeat {
    /// Leave it to prost: a list, or a number or string that is replaced.
    Keep,
    /// Of all fields with the same number here, only the last one counts.
    Last(i32),
    /// Read the messages as one.
    Merge,
}

enum Kind {
    Varint,
    /// Repeated numbers, packed or not.
    Packed,
    Bytes,
    String,
    Time,
    Duration,
    Message(Fields),
}

include!(concat!(env!("OUT_DIR"), "/fields.rs"));

const SECONDS_AND_NANOS: Fields = &[
    Field {
        number: 1,
        kind: Kind::Varint,
        repeat: Repeat::Keep,
    },
    Field {
        number: 2,
        kind: Kind::Varint,
        repeat: Repeat::Keep,
    },
];

const BYTES_VALUE: Fields = &[Field {
    number: 1,
    kind: Kind::Bytes,
    repeat: Repeat::Keep,
}];

/// `google.protobuf.BytesValue`. prost has only `Vec<u8>` for it, which has no
/// name to find the rules by.
#[derive(Clone, PartialEq, Eq, Message)]
pub struct BytesValue {
    #[prost(bytes = "vec", tag = "1")]
    pub value: Vec<u8>,
}

impl Name for BytesValue {
    const PACKAGE: &'static str = "google.protobuf";
    const NAME: &'static str = "BytesValue";
}

/// Use this instead of `M::decode` for everything that another node sent or
/// that a Go node also reads. Invalid UTF-8 in a string becomes U+FFFD.
pub fn decode<M: Message + Name + Default>(data: impl AsRef<[u8]>) -> Result<M> {
    let name = M::full_name();
    let fields =
        fields(&name).ok_or_else(|| error(format!("no fields for {name}")))?;
    M::decode(Bytes::from(canonical(&[data.as_ref()], fields)?))
}

fn error(reason: impl Into<String>) -> DecodeError {
    DecodeError::new(reason.into())
}

/// The message whose encoding is split into `parts`, each of whole fields.
fn canonical(parts: &[&[u8]], fields: Fields) -> Result<Vec<u8>> {
    let mut out = Vec::new();
    let mut last: Vec<(Repeat, Vec<u8>)> = Vec::new();
    let mut merged: Vec<(i32, Fields, Vec<&[u8]>)> = Vec::new();
    for part in parts {
        let mut data = *part;
        while !data.is_empty() {
            let start = data;
            let key = varint(&mut data)?;
            // Field numbers have 32 bits.
            let (number, wire_type) = ((key >> 3) as i32, key & 7);
            if wire_type == 4 || number <= 0 {
                return Err(error(format!("bad key for field {number}")));
            }
            let Some(field) = fields.iter().find(|f| f.number == number) else {
                data = start;
                skip(&mut data)?;
                continue;
            };
            match (field.repeat, &field.kind) {
                (Repeat::Merge, Kind::Message(fields)) if wire_type == 2 => {
                    let len = varint(&mut data)?;
                    let value = take(&mut data, len)?;
                    match merged.iter_mut().find(|m| m.0 == number) {
                        Some((_, _, parts)) => parts.push(value),
                        None => merged.push((number, *fields, vec![value])),
                    }
                }
                (Repeat::Last(_), _) => {
                    let mut encoded = Vec::new();
                    value(&mut encoded, field, wire_type, &mut data)?;
                    last.retain(|(repeat, _)| *repeat != field.repeat);
                    last.push((field.repeat, encoded));
                }
                _ => value(&mut out, field, wire_type, &mut data)?,
            }
        }
    }
    for (_, encoded) in last {
        out.extend(encoded);
    }
    for (number, fields, parts) in merged {
        put_bytes(&mut out, number, &canonical(&parts, fields)?);
    }
    Ok(out)
}

/// Moves one field from `data` to `out`.
fn value(
    out: &mut Vec<u8>,
    field: &Field,
    wire_type: u64,
    data: &mut &[u8],
) -> Result<()> {
    let number = field.number;
    match (&field.kind, wire_type) {
        (Kind::Varint | Kind::Packed, 0) => {
            put_varint(out, (number as u64) << 3);
            put_varint(out, varint(data)?);
            return Ok(());
        }
        (Kind::Varint, _) | (_, 0 | 1 | 3..) => {
            return Err(error(format!(
                "field {number} has wire type {wire_type}"
            )))
        }
        _ => {}
    }
    let len = varint(data)?;
    if let Kind::Packed = field.kind {
        // The last number may reach past the end of the list.
        let rest = data.len() - take(&mut &**data, len)?.len();
        let mut numbers = Vec::new();
        while data.len() > rest {
            put_varint(&mut numbers, varint(data)?);
        }
        put_bytes(out, number, &numbers);
        return Ok(());
    }
    let value = take(data, len)?;
    match field.kind {
        Kind::Message(fields) => {
            put_bytes(out, number, &canonical(&[value], fields)?)
        }
        Kind::String => {
            put_bytes(out, number, String::from_utf8_lossy(value).as_bytes())
        }
        Kind::Time => {
            let value = canonical(&[value], SECONDS_AND_NANOS)?;
            let t = Timestamp::decode(&value[..])?;
            // Years 1 to 9999.
            if !(-62_135_596_800..253_402_300_800).contains(&t.seconds)
                || !(0..1_000_000_000).contains(&t.nanos)
            {
                return Err(error("timestamp is out of range"));
            }
            put_bytes(out, number, &value);
        }
        Kind::Duration => {
            let value = canonical(&[value], SECONDS_AND_NANOS)?;
            let d = Duration::decode(&value[..])?;
            let nanos = i64::from(d.nanos);
            // Go keeps the total in 64 bits.
            if nanos.abs() >= 1_000_000_000
                || d.seconds.signum() * nanos.signum() < 0
                || d.seconds
                    .checked_mul(1_000_000_000)
                    .and_then(|n| n.checked_add(nanos))
                    .is_none()
            {
                return Err(error("duration is out of range"));
            }
            put_bytes(out, number, &value);
        }
        Kind::Varint | Kind::Packed | Kind::Bytes => {
            put_bytes(out, number, value)
        }
    }
    Ok(())
}

/// Skips one unknown field. A group ends at the matching depth, whatever its
/// number.
/// Reads past one field, its key included, by the same rules as [`decode`].
pub fn skip(data: &mut &[u8]) -> Result<()> {
    let mut depth = 0u32;
    loop {
        match varint(data)? & 7 {
            0 => drop(varint(data)?),
            1 => drop(take(data, 8)?),
            2 => {
                let len = varint(data)?;
                take(data, len)?;
            }
            3 => depth += 1,
            4 if depth > 0 => depth -= 1,
            5 => drop(take(data, 4)?),
            other => return Err(error(format!("bad wire type {other}"))),
        }
        if depth == 0 {
            return Ok(());
        }
    }
}

/// At most ten bytes. Bits above 64 are dropped.
/// Reads a varint by the same rules as [`decode`]: bits that do not fit are
/// dropped.
pub fn varint(data: &mut &[u8]) -> Result<u64> {
    let mut value = 0;
    for shift in (0..64).step_by(7) {
        let byte = take(data, 1)?[0];
        value |= u64::from(byte & 0x7f) << shift;
        if byte < 0x80 {
            return Ok(value);
        }
    }
    Err(error("varint is too long"))
}

fn take<'a>(data: &mut &'a [u8], len: u64) -> Result<&'a [u8]> {
    if len > data.len() as u64 {
        return Err(error("message is cut off"));
    }
    let (value, rest) = data.split_at(len as usize);
    *data = rest;
    Ok(value)
}

fn put_varint(out: &mut Vec<u8>, mut value: u64) {
    while value >= 0x80 {
        out.push(value as u8 | 0x80);
        value >>= 7;
    }
    out.push(value as u8);
}

fn put_bytes(out: &mut Vec<u8>, number: i32, value: &[u8]) {
    put_varint(out, (number as u64) << 3 | 2);
    put_varint(out, value.len() as u64);
    out.extend_from_slice(value);
}

#[cfg(test)]
#[path = "decode_test.rs"]
mod decode_test;
