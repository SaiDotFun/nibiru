//! Writes an encoded message as the JSON of Go's REST server: gogoproto's
//! `jsonpb` with `EmitDefaults` and `OrigName`.
//!
//! It reads the wire format itself, because the result depends on details that
//! a decoded message loses: absent bytes are `null` and empty ones are `""`,
//! and Go accepts text that is not UTF-8.

use std::collections::{BTreeMap, HashMap};
use std::sync::LazyLock;

use base64::prelude::{Engine, BASE64_STANDARD};
use prost::encoding::{decode_key, decode_varint, WireType};
use prost_reflect::{FieldDescriptor, Kind, MessageDescriptor, Value};
use serde::de::IgnoredAny;
use sha3::{Digest, Keccak256};

use crate::methods::POOL;

/// Deeper messages are refused. Go has no limit here, but its decoder does.
pub const MAX_DEPTH: usize = 100;

pub type Result<T> = std::result::Result<T, String>;

pub fn to_json(message: &MessageDescriptor, bytes: &[u8]) -> Result<String> {
    let mut out = String::with_capacity(bytes.len() * 2);
    write_message(&mut out, message, bytes, Style::Proto, None, 0)?;
    Ok(out)
}

/// Two staking responses are written by Go's `encoding/json` instead, which
/// leaves out empty fields and does not quote integers.
#[derive(Clone, Copy, PartialEq)]
enum Style {
    Proto,
    Go,
}

enum Wire<'a> {
    Varint(u64),
    Bits64(u64),
    Bits32(u32),
    Bytes(&'a [u8]),
}

type Fields<'a> = BTreeMap<u32, Vec<Wire<'a>>>;

fn read(mut buf: &[u8]) -> Result<Fields<'_>> {
    let mut fields = Fields::new();
    let bad = |e: prost::DecodeError| e.to_string();
    while !buf.is_empty() {
        let (number, wire) = decode_key(&mut buf).map_err(bad)?;
        let value = match wire {
            WireType::Varint => Wire::Varint(decode_varint(&mut buf).map_err(bad)?),
            WireType::SixtyFourBit => {
                Wire::Bits64(u64::from_le_bytes(take(&mut buf, 8)?.try_into().expect("8 bytes")))
            }
            WireType::ThirtyTwoBit => {
                Wire::Bits32(u32::from_le_bytes(take(&mut buf, 4)?.try_into().expect("4 bytes")))
            }
            WireType::LengthDelimited => {
                let len = decode_varint(&mut buf).map_err(bad)?;
                Wire::Bytes(take(&mut buf, len)?)
            }
            _ => return Err("groups are not supported".into()),
        };
        fields.entry(number).or_default().push(value);
    }
    Ok(fields)
}

fn take<'a>(buf: &mut &'a [u8], len: u64) -> Result<&'a [u8]> {
    let len = usize::try_from(len).ok().filter(|n| *n <= buf.len());
    let (head, tail) = buf.split_at(len.ok_or("unexpected EOF")?);
    *buf = tail;
    Ok(head)
}

fn write_message(
    out: &mut String,
    message: &MessageDescriptor,
    bytes: &[u8],
    style: Style,
    type_url: Option<&str>,
    depth: usize,
) -> Result<()> {
    if depth > MAX_DEPTH {
        return Err("message is nested too deeply".into());
    }
    let style = match message.full_name() {
        "cosmos.staking.v1beta1.DelegationResponse"
        | "cosmos.staking.v1beta1.RedelegationResponse" => Style::Go,
        _ => style,
    };
    let fields = read(bytes)?;
    let well_known = message.package_name() == "google.protobuf";
    if well_known {
        if let Some(url) = type_url {
            out.push_str("{\"@type\":");
            write_string(out, url.as_bytes());
            out.push_str(",\"value\":");
            write_message(out, message, bytes, style, None, depth + 1)?;
            out.push('}');
            return Ok(());
        }
        match message.name() {
            "Any" => return write_any(out, &fields, depth),
            "Timestamp" => return write_timestamp(out, &fields, style),
            "Duration" => return write_duration(out, &fields),
            _ => {}
        }
    }
    out.push('{');
    let start = out.len();
    if let Some(url) = type_url {
        out.push_str("\"@type\":");
        write_string(out, url.as_bytes());
    }
    for field in message.fields() {
        let values = fields.get(&field.number()).map_or(&[][..], Vec::as_slice);
        let in_oneof = field.containing_oneof().is_some();
        if values.is_empty() && in_oneof {
            continue;
        }
        if style == Style::Go && is_omitted(&field, values) {
            continue;
        }
        if out.len() > start {
            out.push(',');
        }
        out.push('"');
        out.push_str(field.name());
        out.push_str("\":");
        if field.is_map() {
            return Err(format!("{}: maps are not supported", field.full_name()));
        }
        if field.is_list() {
            write_list(out, &field, values, style, depth)?;
        } else {
            write_value(out, &field, values, style, depth)?;
        }
    }
    out.push('}');
    Ok(())
}

/// The effect of `omitempty`, which gogoproto adds to the JSON tag of every
/// field that can be absent and has no tag of its own.
fn is_omitted(field: &FieldDescriptor, values: &[Wire]) -> bool {
    let zero = values.iter().all(|v| match v {
        Wire::Varint(n) | Wire::Bits64(n) => *n == 0,
        Wire::Bits32(n) => *n == 0,
        Wire::Bytes(b) => b.is_empty(),
    });
    let rule = rule(field);
    zero && rule.nullable && !rule.json_tag
}

fn write_list(
    out: &mut String,
    field: &FieldDescriptor,
    values: &[Wire],
    style: Style,
    depth: usize,
) -> Result<()> {
    if values.is_empty() && style == Style::Go {
        out.push_str("null");
        return Ok(());
    }
    out.push('[');
    let start = out.len();
    let mut item = |value: Wire| {
        if out.len() > start {
            out.push(',');
        }
        write_value(out, field, &[value], style, depth)
    };
    let packable = !matches!(field.kind(), Kind::String | Kind::Bytes | Kind::Message(_));
    let fixed = matches!(
        field.kind(),
        Kind::Fixed32
            | Kind::Fixed64
            | Kind::Sfixed32
            | Kind::Sfixed64
            | Kind::Float
            | Kind::Double
    );
    for value in values {
        match value {
            Wire::Varint(n) => item(Wire::Varint(*n))?,
            Wire::Bits64(n) => item(Wire::Bits64(*n))?,
            Wire::Bits32(n) => item(Wire::Bits32(*n))?,
            Wire::Bytes(b) if !packable => item(Wire::Bytes(b))?,
            Wire::Bytes(_) if fixed => {
                return Err(format!("{}: not supported", field.full_name()));
            }
            Wire::Bytes(mut packed) => {
                while !packed.is_empty() {
                    let n = decode_varint(&mut packed).map_err(|e| e.to_string())?;
                    item(Wire::Varint(n))?;
                }
            }
        }
    }
    out.push(']');
    Ok(())
}

/// Writes one value. Without any, writes what Go has for an absent field.
fn write_value(
    out: &mut String,
    field: &FieldDescriptor,
    values: &[Wire],
    style: Style,
    depth: usize,
) -> Result<()> {
    let last = values.last();
    let bytes = match last {
        Some(Wire::Bytes(b)) => Some(*b),
        _ => None,
    };
    let number = match last {
        Some(Wire::Varint(n) | Wire::Bits64(n)) => *n,
        Some(Wire::Bits32(n)) => u64::from(*n),
        _ => 0,
    };
    let rule = rule(field);
    let quote = if style == Style::Go { "" } else { "\"" };
    match field.kind() {
        Kind::Message(message) => {
            let absent = values.is_empty();
            if absent && rule.nullable {
                out.push_str("null");
                return Ok(());
            }
            if absent && rule.std_time {
                out.push_str("\"0001-01-01T00:00:00Z\"");
                return Ok(());
            }
            // Repeated copies of one message merge, and so do their bytes.
            let parts: Vec<&[u8]> = values
                .iter()
                .map(|v| match v {
                    Wire::Bytes(b) => Ok(*b),
                    _ => Err(wrong_wire(field)),
                })
                .collect::<Result<_>>()?;
            match parts[..] {
                [one] => write_message(out, &message, one, style, None, depth + 1)?,
                _ => write_message(out, &message, &parts.concat(), style, None, depth + 1)?,
            }
        }
        _ if last.is_some() && bytes.is_some() != is_text(field) => return Err(wrong_wire(field)),
        Kind::String | Kind::Bytes => return write_text(out, field, bytes, rule),
        Kind::Bool => out.push_str(if number != 0 { "true" } else { "false" }),
        Kind::Int32 | Kind::Sfixed32 => out.push_str(&(number as i32).to_string()),
        Kind::Uint32 | Kind::Fixed32 => out.push_str(&(number as u32).to_string()),
        Kind::Sint32 => out.push_str(&(zigzag(number) as i32).to_string()),
        Kind::Int64 | Kind::Sfixed64 => {
            out.push_str(&format!("{quote}{}{quote}", number as i64));
        }
        Kind::Uint64 | Kind::Fixed64 => out.push_str(&format!("{quote}{number}{quote}")),
        Kind::Sint64 => out.push_str(&format!("{quote}{}{quote}", zigzag(number))),
        Kind::Enum(names) if names.full_name() == "cosmwasm.wasm.v1.AccessType" => {
            out.push_str(match number {
                1 => "\"Nobody\"",
                3 => "\"Everybody\"",
                4 => "\"AnyOfAddresses\"",
                _ => "\"Unspecified\"",
            });
        }
        Kind::Enum(names) => match names.get_value(number as i32) {
            Some(value) => out.push_str(&format!("\"{}\"", value.name())),
            None => out.push_str(&(number as i32).to_string()),
        },
        Kind::Double => write_double(out, f64::from_bits(number)),
        Kind::Float => return Err(format!("{}: not supported", field.full_name())),
    }
    Ok(())
}

/// As `encoding/json` does. The only such field is the retired size of an
/// Ethereum transaction.
fn write_double(out: &mut String, n: f64) {
    let size = n.abs();
    if n.is_nan() {
        out.push_str("\"NaN\"");
    } else if n.is_infinite() {
        out.push_str(if n > 0.0 { "\"Infinity\"" } else { "\"-Infinity\"" });
    } else if size != 0.0 && !(1e-6..1e21).contains(&size) {
        let text = format!("{n:e}");
        out.push_str(&if text.contains("e-") { text } else { text.replace('e', "e+") });
    } else {
        out.push_str(&n.to_string());
    }
}

fn is_text(field: &FieldDescriptor) -> bool {
    matches!(field.kind(), Kind::String | Kind::Bytes)
}

fn wrong_wire(field: &FieldDescriptor) -> String {
    format!("{}: wrong wire type", field.full_name())
}

fn zigzag(n: u64) -> i64 {
    (n >> 1) as i64 ^ -((n & 1) as i64)
}

/// Text and bytes, in the form that the field's Go type gives them.
fn write_text(
    out: &mut String,
    field: &FieldDescriptor,
    bytes: Option<&[u8]>,
    rule: &Rule,
) -> Result<()> {
    if rule.custom && rule.nullable && bytes.is_none() {
        out.push_str("null");
        return Ok(());
    }
    let value = bytes.unwrap_or_default();
    match rule.go_type.as_str() {
        "Int" | "Uint" if value.is_empty() => out.push_str("\"0\""),
        "Dec" | "LegacyDec" => write_string(out, decimal(value).as_bytes()),
        "EIP55Addr" => write_eth_address(out, value)?,
        "HexBytes" => out.push_str(&format!("\"{}\"", hex::encode_upper(value))),
        "RawContractMessage" => match bytes {
            Some(json) => write_compact(out, json)?,
            None => out.push_str("null"),
        },
        _ if matches!(field.kind(), Kind::String) => write_string(out, value),
        _ => match bytes {
            Some(bytes) => out.push_str(&format!("\"{}\"", BASE64_STANDARD.encode(bytes))),
            None => out.push_str("null"),
        },
    }
    Ok(())
}

/// Mixed-case hex with the EIP-55 checksum. A transaction may hold the address
/// as hex text instead of bytes.
fn write_eth_address(out: &mut String, value: &[u8]) -> Result<()> {
    let text = || {
        let text = std::str::from_utf8(value).ok()?.trim();
        let digits = text.strip_prefix("0x").or_else(|| text.strip_prefix("0X"));
        hex::decode(digits.unwrap_or(text)).ok()
    };
    let address = match value.len() {
        0 => vec![0; 20], // absent
        20 => value.to_vec(),
        _ => text().filter(|a| a.len() == 20).ok_or("invalid Ethereum address")?,
    };
    let digits = hex::encode(address);
    let hash = hex::encode(Keccak256::digest(&digits));
    out.push_str("\"0x");
    for (digit, hash) in digits.chars().zip(hash.chars()) {
        out.push(if hash >= '8' { digit.to_ascii_uppercase() } else { digit });
    }
    out.push('"');
    Ok(())
}

/// A `Dec` travels as an integer count of 10^-18.
fn decimal(wire: &[u8]) -> String {
    let text = String::from_utf8_lossy(wire);
    let (sign, digits) = match text.strip_prefix('-') {
        Some(digits) => ("-", digits),
        None => ("", &text[..]),
    };
    if digits.is_empty() {
        return "0".into();
    }
    let digits = format!("{digits:0>19}");
    let (whole, fraction) = digits.split_at_checked(digits.len() - 18).unwrap_or((&digits, ""));
    format!("{sign}{whole}.{fraction}")
}

fn write_any(out: &mut String, fields: &Fields, depth: usize) -> Result<()> {
    let bytes = |number: u32| match fields.get(&number).and_then(|v| v.last()) {
        Some(Wire::Bytes(b)) => *b,
        _ => &[],
    };
    let url = String::from_utf8_lossy(bytes(1));
    let name = url.rsplit('/').next().unwrap_or_default();
    let message = POOL
        .get_message_by_name(name)
        .ok_or_else(|| format!("unable to resolve type URL {url}"))?;
    write_message(out, &message, bytes(2), Style::Proto, Some(&url), depth + 1)
}

fn seconds_and_nanos(fields: &Fields) -> (i64, i64) {
    let number = |n: u32| match fields.get(&n).and_then(|v| v.last()) {
        Some(Wire::Varint(v)) => *v as i64,
        _ => 0,
    };
    (number(1), number(2))
}

fn write_timestamp(out: &mut String, fields: &Fields, style: Style) -> Result<()> {
    let (seconds, nanos) = seconds_and_nanos(fields);
    let date = date(seconds).ok_or(format!("timestamp out of range: {seconds}"))?;
    let nanos = u32::try_from(nanos)
        .ok()
        .filter(|n| *n < 1_000_000_000)
        .ok_or("ns out of range [0, 1000000000)")?;
    let mut fraction = format!(".{nanos:09}");
    if style == Style::Go {
        fraction.truncate(fraction.trim_end_matches('0').len());
    } else {
        while let Some(shorter) = fraction.strip_suffix("000") {
            fraction.truncate(shorter.len());
        }
    }
    out.push_str(&format!("\"{date}{}Z\"", fraction.trim_end_matches('.')));
    Ok(())
}

/// `2006-01-02T15:04:05` in UTC, for the years 1 to 9999.
pub fn date(seconds: i64) -> Option<String> {
    if !(-62_135_596_800..=253_402_300_799).contains(&seconds) {
        return None;
    }
    let (days, time) = (seconds.div_euclid(86_400), seconds.rem_euclid(86_400));
    // Howard Hinnant's civil_from_days, with years that start in March.
    let z = days + 719_468;
    let era = z.div_euclid(146_097);
    let day_of_era = z.rem_euclid(146_097);
    let year_of_era =
        (day_of_era - day_of_era / 1460 + day_of_era / 36_524 - day_of_era / 146_096) / 365;
    let day_of_year = day_of_era - (365 * year_of_era + year_of_era / 4 - year_of_era / 100);
    let shifted = (5 * day_of_year + 2) / 153;
    let day = day_of_year - (153 * shifted + 2) / 5 + 1;
    let month = if shifted < 10 { shifted + 3 } else { shifted - 9 };
    let year = year_of_era + era * 400 + i64::from(month <= 2);
    let (hour, minute, second) = (time / 3600, time / 60 % 60, time % 60);
    Some(format!("{year:04}-{month:02}-{day:02}T{hour:02}:{minute:02}:{second:02}"))
}

fn write_duration(out: &mut String, fields: &Fields) -> Result<()> {
    let (seconds, nanos) = seconds_and_nanos(fields);
    if nanos.abs() >= 1_000_000_000 || seconds.signum() * nanos.signum() < 0 {
        return Err("invalid duration".into());
    }
    let sign = if seconds < 0 || nanos < 0 { "-" } else { "" };
    let mut text = format!("{}.{:09}", seconds.unsigned_abs(), nanos.abs());
    while let Some(shorter) = text.strip_suffix("000") {
        text.truncate(shorter.len());
        if text.ends_with('.') {
            text.pop();
            break;
        }
    }
    out.push_str(&format!("\"{sign}{text}s\""));
    Ok(())
}

/// A string as Go's `encoding/json` writes it, with one U+FFFD for each byte
/// that is not UTF-8.
fn write_string(out: &mut String, bytes: &[u8]) {
    out.push('"');
    for chunk in bytes.utf8_chunks() {
        for c in chunk.valid().chars() {
            match c {
                '"' => out.push_str("\\\""),
                '\\' => out.push_str("\\\\"),
                '\n' => out.push_str("\\n"),
                '\r' => out.push_str("\\r"),
                '\t' => out.push_str("\\t"),
                '\u{8}' => out.push_str("\\b"),
                '\u{c}' => out.push_str("\\f"),
                c => push_char(out, c),
            }
        }
        for _ in chunk.invalid() {
            out.push_str("\\ufffd");
        }
    }
    out.push('"');
}

fn push_char(out: &mut String, c: char) {
    match c {
        '<' | '>' | '&' | '\u{2028}' | '\u{2029}' | '\0'..='\u{1f}' => {
            out.push_str(&format!("\\u{:04x}", c as u32));
        }
        c => out.push(c),
    }
}

/// JSON made by a contract, without the space between its tokens. Go refuses
/// the whole response when it is not valid.
pub fn write_compact(out: &mut String, json: &[u8]) -> Result<()> {
    serde_json::from_slice::<IgnoredAny>(json)
        .map_err(|e| format!("json: error calling MarshalJSON: {e}"))?;
    let (mut quoted, mut escaped) = (false, false);
    for c in String::from_utf8_lossy(json).chars() {
        match c {
            _ if escaped => escaped = false,
            '\\' => escaped = true,
            '"' => quoted = !quoted,
            ' ' | '\t' | '\r' | '\n' if !quoted => continue,
            _ => {}
        }
        push_char(out, c);
    }
    Ok(())
}

/// What the gogoproto options of a field change in its JSON.
pub struct Rule {
    pub nullable: bool,
    pub std_time: bool,
    pub json_tag: bool,
    /// `go_type` is a type with its own JSON, not only another name for bytes.
    pub custom: bool,
    /// Without its package.
    pub go_type: String,
}

const DEFAULT_RULE: &Rule = &Rule {
    nullable: true,
    std_time: false,
    json_tag: false,
    custom: false,
    go_type: String::new(),
};

/// Only the fields that have such options, because reading options is slow.
static RULES: LazyLock<HashMap<String, Rule>> = LazyLock::new(|| {
    let extensions = ["nullable", "stdtime", "jsontag", "customtype", "casttype"].map(|name| {
        POOL.get_extension_by_name(&format!("gogoproto.{name}"))
            .expect("gogo.proto is compiled in")
    });
    let mut rules = HashMap::new();
    for field in POOL.all_messages().flat_map(|m| m.fields().collect::<Vec<_>>()) {
        let options = field.options();
        let [nullable, std_time, json_tag, custom, cast] = extensions
            .each_ref()
            .map(|e| options.has_extension(e).then(|| options.get_extension(e).into_owned()));
        if [&nullable, &std_time, &json_tag, &custom, &cast].iter().all(|v| v.is_none()) {
            continue;
        }
        let is_true = |v: Option<Value>| v.and_then(|v| v.as_bool());
        let custom = custom.filter(|v| v.as_str() != Some(""));
        let go_type = custom.as_ref().or(cast.as_ref()).and_then(|v| v.as_str());
        let go_type = go_type.and_then(|t| t.rsplit('.').next()).unwrap_or_default();
        let rule = Rule {
            nullable: is_true(nullable).unwrap_or(true),
            std_time: is_true(std_time).unwrap_or(false),
            json_tag: json_tag.is_some(),
            go_type: go_type.into(),
            custom: custom.is_some(),
        };
        rules.insert(field.full_name().to_owned(), rule);
    }
    rules
});

pub fn rule(field: &FieldDescriptor) -> &'static Rule {
    RULES.get(field.full_name()).unwrap_or(DEFAULT_RULE)
}

#[cfg(test)]
mod tests {
    use super::*;
    use prost::Message;
    use prost_types::Any;

    #[test]
    fn refuses_deep_nesting() {
        let body = POOL.get_message_by_name("cosmos.tx.v1beta1.TxBody").unwrap();
        let nested = |depth: usize| {
            (0..depth).fold(Vec::new(), |value, _| {
                let type_url = "/cosmos.tx.v1beta1.TxBody".into();
                let any = Any { type_url, value }.encode_to_vec();
                // Field 1, `messages`.
                let mut body = vec![0x0a];
                prost::encoding::encode_varint(any.len() as u64, &mut body);
                body.extend(any);
                body
            })
        };
        assert!(to_json(&body, &nested(10)).is_ok());
        let error = to_json(&body, &nested(5000)).unwrap_err();
        assert_eq!(error, "message is nested too deeply");
    }
}
