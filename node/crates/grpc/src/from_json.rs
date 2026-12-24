//! Reads the JSON of [`crate::to_json`] by the rules of Go's `jsonpb`, and
//! encodes it as Go does, so that a signature over the result stays valid.

use std::collections::BTreeMap;

use base64::prelude::{Engine, BASE64_STANDARD};
use prost::encoding::{encode_key, encode_varint, WireType};
use prost_reflect::{FieldDescriptor, Kind, MessageDescriptor};
use serde::Deserialize;
use serde_json::value::RawValue;

use crate::json::{date, rule, write_compact, Result, Rule, MAX_DEPTH};
use crate::methods::POOL;
use crate::request::go_name;

type Object<'a> = BTreeMap<String, &'a RawValue>;

/// Encodes a message from its JSON. A name or type that is not in the `.proto`
/// files is an error.
///
/// Go changes a contract message that it reads: spaces between tokens go, and
/// `<`, `>` and `&` in strings become escapes. This does the same.
pub fn from_json(message: &MessageDescriptor, json: &str) -> Result<Vec<u8>> {
    read_message(message, parse(json)?, Context { in_any: false, depth: 0 })
}

#[derive(Clone, Copy)]
struct Context {
    in_any: bool,
    depth: usize,
}

fn parse<'a, T: Deserialize<'a>>(json: &'a str) -> Result<T> {
    serde_json::from_str(json).map_err(|e| e.to_string())
}

fn is_null(json: &RawValue) -> bool {
    json.get() == "null"
}

fn read_message(
    message: &MessageDescriptor,
    json: &RawValue,
    context: Context,
) -> Result<Vec<u8>> {
    if context.depth > MAX_DEPTH {
        return Err("message is nested too deeply".into());
    }
    let context = Context { depth: context.depth + 1, ..context };
    match message.full_name() {
        "google.protobuf.Any" => return read_any(json, context),
        "google.protobuf.Timestamp" => {
            let text: String = parse(json.get())?;
            let (seconds, nanos) = timestamp(&text)
                .ok_or_else(|| format!("bad Timestamp, should be RFC 3339 encoded: {text:?}"))?;
            return Ok(seconds_and_nanos(seconds, nanos));
        }
        "google.protobuf.Duration" => {
            let text: String = parse(json.get())?;
            let nanos = duration(&text).ok_or_else(|| format!("bad Duration: {text:?}"))?;
            return Ok(seconds_and_nanos(nanos / 1_000_000_000, nanos % 1_000_000_000));
        }
        _ => {}
    }
    let mut values = parse::<Option<Object>>(json.get())?.unwrap_or_default();
    // By number, which is the order in which Go encodes them.
    let mut encoded = BTreeMap::new();
    for field in message.fields() {
        let named = values.remove(field.name());
        let value = values.remove(field.json_name()).or(named);
        let bytes = read_field(&field, value, context)
            .map_err(|e| format!("{}: {e}", field.name()))?;
        if bytes.is_empty() {
            continue;
        }
        // Go puts a oneof where the last of its fields belongs.
        let place = field.containing_oneof().map_or(field.number(), |oneof| {
            oneof.fields().map(|f| f.number()).max().unwrap_or_default()
        });
        if encoded.insert(place, bytes).is_some() {
            return Err(format!("{}: another field of its oneof is set", field.name()));
        }
    }
    if let Some(name) = values.keys().next() {
        let go_type = go_name(&message.parent_file(), message.name());
        return Err(format!("unknown field {name:?} in {go_type}"));
    }
    Ok(encoded.into_values().flatten().collect())
}

fn read_any(json: &RawValue, context: Context) -> Result<Vec<u8>> {
    let mut values: Object = parse(json.get())?;
    let url = values.remove("@type").ok_or("Any JSON doesn't have '@type'")?;
    let url: String = parse(url.get())?;
    let message = POOL
        .get_message_by_name(url.rsplit('/').next().unwrap_or_default())
        .ok_or_else(|| format!("unable to resolve type URL {url}"))?;
    let context = Context { in_any: true, ..context };
    let value = if message.package_name() == "google.protobuf" {
        let value = values.remove("value").ok_or("Any JSON doesn't have 'value'")?;
        read_message(&message, value, context)?
    } else {
        let rest = serde_json::value::to_raw_value(&values).map_err(|e| e.to_string())?;
        read_message(&message, &rest, context)?
    };
    let mut out = Vec::new();
    for (number, bytes) in [(1, url.as_bytes()), (2, &value)] {
        if !bytes.is_empty() {
            write_bytes(&mut out, number, bytes);
        }
    }
    Ok(out)
}

/// The field with its keys. Empty if Go leaves the field out.
fn read_field(
    field: &FieldDescriptor,
    json: Option<&RawValue>,
    context: Context,
) -> Result<Vec<u8>> {
    if field.is_map() {
        return Err("maps are not supported".into());
    }
    let rule = rule(field);
    let mut out = Vec::new();
    if field.is_list() {
        let items: Option<Vec<&RawValue>> = json.map_or(Ok(None), |j| parse(j.get()))?;
        let items = items.unwrap_or_default();
        // `FieldDescriptor::is_packed` does not know the default of proto3.
        let packed = field.field_descriptor_proto().options.as_ref().and_then(|o| o.packed);
        let text = matches!(field.kind(), Kind::String | Kind::Bytes | Kind::Message(_));
        if text || packed == Some(false) {
            for item in items {
                // Go cannot encode a list with a missing message.
                if is_null(item) && matches!(field.kind(), Kind::Message(_)) {
                    return Err("a list holds null".into());
                }
                write_key(&mut out, field);
                read_value(&mut out, field, rule, item, context)?;
            }
        } else if !items.is_empty() {
            let mut packed = Vec::new();
            for item in items {
                read_value(&mut packed, field, rule, item, context)?;
            }
            write_bytes(&mut out, field.number(), &packed);
        }
        return Ok(out);
    }
    // In Go this field is a pointer, and otherwise it always has a value.
    let pointer = rule.nullable && (rule.custom || matches!(field.kind(), Kind::Message(_)));
    let json = json.filter(|j| !(pointer && is_null(j)));
    let Some(json) = json else {
        if !rule.nullable {
            write_key(&mut out, field);
            write_missing(&mut out, field, rule, context)?;
        }
        return Ok(out);
    };
    write_key(&mut out, field);
    let start = out.len();
    read_value(&mut out, field, rule, json, context)?;
    let always = pointer || !rule.nullable || field.containing_oneof().is_some();
    if !always && out[start..].iter().all(|b| *b == 0) {
        out.clear();
    }
    Ok(out)
}

/// What Go encodes for a field that is not a pointer and was not in the JSON.
fn write_missing(
    out: &mut Vec<u8>,
    field: &FieldDescriptor,
    rule: &Rule,
    context: Context,
) -> Result<()> {
    let value = match (field.kind(), rule.go_type.as_str()) {
        (Kind::Message(_), _) if rule.std_time => seconds_and_nanos(YEAR_ONE, 0),
        (Kind::Message(message), _) if message.package_name() != "google.protobuf" => {
            read_message(&message, parse("{}")?, context)?
        }
        (Kind::Message(_), _) => Vec::new(),
        (_, "Int" | "Uint" | "Dec" | "LegacyDec") => b"0".to_vec(),
        (_, "EIP55Addr") => vec![0; 20],
        _ => Vec::new(),
    };
    write_length(out, &value);
    Ok(())
}

/// One value without its key.
fn read_value(
    out: &mut Vec<u8>,
    field: &FieldDescriptor,
    rule: &Rule,
    json: &RawValue,
    context: Context,
) -> Result<()> {
    // Go takes a number with or without quotes.
    let number = json.get().trim_matches('"');
    fn scalar<T: serde::de::DeserializeOwned + Default>(text: &str) -> Result<T> {
        Ok(parse::<Option<T>>(text)?.unwrap_or_default())
    }
    let zigzag = |n: i64| ((n << 1) ^ (n >> 63)) as u64;
    match field.kind() {
        Kind::Message(message) => {
            write_length(out, &read_message(&message, json, context)?);
        }
        Kind::String | Kind::Bytes => {
            write_length(out, &read_text(field, rule, json, context)?);
        }
        Kind::Bool => encode_varint(scalar::<bool>(json.get())?.into(), out),
        Kind::Int32 => encode_varint(scalar::<i32>(number)? as u64, out),
        Kind::Int64 => encode_varint(scalar::<i64>(number)? as u64, out),
        Kind::Uint32 => encode_varint(scalar::<u32>(number)?.into(), out),
        Kind::Uint64 => encode_varint(scalar(number)?, out),
        Kind::Sint32 => encode_varint(zigzag(scalar::<i32>(number)?.into()), out),
        Kind::Sint64 => encode_varint(zigzag(scalar(number)?), out),
        Kind::Fixed32 => out.extend(scalar::<u32>(number)?.to_le_bytes()),
        Kind::Fixed64 => out.extend(scalar::<u64>(number)?.to_le_bytes()),
        Kind::Sfixed32 => out.extend(scalar::<i32>(number)?.to_le_bytes()),
        Kind::Sfixed64 => out.extend(scalar::<i64>(number)?.to_le_bytes()),
        Kind::Double => {
            let value = match number {
                "NaN" => f64::NAN,
                "Infinity" => f64::INFINITY,
                "-Infinity" => f64::NEG_INFINITY,
                _ => scalar(number)?,
            };
            out.extend(value.to_le_bytes());
        }
        Kind::Float => return Err("not supported".into()),
        Kind::Enum(names) if names.full_name() == "cosmwasm.wasm.v1.AccessType" => {
            let name: Option<String> = parse(json.get())?;
            encode_varint(
                match name.as_deref() {
                    Some("Nobody") => 1,
                    Some("Everybody") => 3,
                    Some("AnyOfAddresses") => 4,
                    _ => 0,
                },
                out,
            );
        }
        Kind::Enum(names) => {
            let value = if json.get().starts_with('"') {
                let value = names.get_value_by_name(number);
                value
                    .ok_or_else(|| format!("unknown value {number:?} for enum {}", names.full_name()))?
                    .number()
            } else {
                scalar::<i32>(number)?
            };
            encode_varint(value as u64, out);
        }
    }
    Ok(())
}

/// Text and bytes, from the form that the field's Go type gives them.
fn read_text(
    field: &FieldDescriptor,
    rule: &Rule,
    json: &RawValue,
    context: Context,
) -> Result<Vec<u8>> {
    if rule.go_type == "RawContractMessage" {
        if !context.in_any {
            return Ok(json.get().into());
        }
        let mut compact = String::new();
        write_compact(&mut compact, json.get().as_bytes())?;
        return Ok(compact.into());
    }
    let text = parse::<Option<String>>(json.get())?.unwrap_or_default();
    match rule.go_type.as_str() {
        "Int" | "Uint" => {
            let digits = text.strip_prefix(['-', '+']).unwrap_or(&text);
            // Go reads 010 as octal, which nobody means. That is an error here.
            let octal = digits.len() > 1 && digits.starts_with('0');
            integer(digits)
                .filter(|d| !octal && !is_above(d, MAX_INT))
                .ok_or_else(|| format!("{text:?} is not an integer of 256 bits"))?;
            let sign = if text.starts_with('-') { "-" } else { "" };
            Ok(canonical(sign, digits))
        }
        "Dec" | "LegacyDec" => {
            decimal(&text).ok_or_else(|| format!("{text:?} is not a decimal"))
        }
        "EIP55Addr" => {
            let digits = text.strip_prefix("0x").or_else(|| text.strip_prefix("0X"));
            let address = hex::decode(digits.unwrap_or(&text)).ok();
            address
                .filter(|a| a.len() == 20)
                .ok_or_else(|| format!("{text:?} is not a 20 byte hex address"))
        }
        "HexBytes" => hex::decode(&text).map_err(|e| e.to_string()),
        _ if matches!(field.kind(), Kind::String) => Ok(text.into_bytes()),
        _ => BASE64_STANDARD
            .decode(text)
            .map_err(|e| format!("illegal base64 data: {e}")),
    }
}

fn integer(digits: &str) -> Option<&str> {
    let good = !digits.is_empty() && digits.bytes().all(|b| b.is_ascii_digit());
    good.then_some(digits)
}

/// Without leading zeros or a negative zero.
fn canonical(sign: &str, digits: &str) -> Vec<u8> {
    match digits.trim_start_matches('0') {
        "" => b"0".to_vec(),
        digits => format!("{sign}{digits}").into(),
    }
}

/// 2^256 - 1.
const MAX_INT: &str =
    "115792089237316195423570985008687907853269984665640564039457584007913129639935";

/// The largest `Dec` in units of 10^-18: `MAX_INT` with 18 decimals of 9.
const MAX_DEC: &str = concat!(
    "115792089237316195423570985008687907853269984665640564039457584007913129639935",
    "999999999999999999",
);

fn is_above(digits: &str, max: &str) -> bool {
    let digits = digits.trim_start_matches('0');
    (digits.len(), digits) > (max.len(), max)
}

/// A `Dec` travels as an integer count of 10^-18.
fn decimal(text: &str) -> Option<Vec<u8>> {
    let digits = text.strip_prefix('-').unwrap_or(text);
    let sign = &text[..text.len() - digits.len()];
    let digits = digits.strip_prefix('+').unwrap_or(digits);
    let (whole, fraction) = match digits.split_once('.') {
        Some((whole, fraction)) => (whole, integer(fraction)?),
        None => (digits, ""),
    };
    integer(whole)?;
    let zeros = 18usize.checked_sub(fraction.len())?;
    let number = format!("{whole}{fraction}{}", "0".repeat(zeros));
    (!is_above(&number, MAX_DEC)).then(|| canonical(sign, &number))
}

/// `0001-01-01T00:00:00Z`, Go's zero time.
const YEAR_ONE: i64 = -62_135_596_800;

/// Seconds since 1970 and nanoseconds, from RFC 3339.
fn timestamp(text: &str) -> Option<(i64, i64)> {
    let (whole, rest) = text.split_at_checked(19)?;
    let number = |from: usize, to: usize| integer(whole.get(from..to)?)?.parse::<i64>().ok();
    let (year, month, day) = (number(0, 4)?, number(5, 7)?, number(8, 10)?);
    let (hour, minute, second) = (number(11, 13)?, number(14, 16)?, number(17, 19)?);
    // The inverse of `date`, with years that start in March.
    let shifted_year = year - i64::from(month <= 2);
    let day_of_year = (153 * ((month + 9) % 12) + 2) / 5 + day - 1;
    let days = 365 * shifted_year + shifted_year.div_euclid(4) - shifted_year.div_euclid(100)
        + shifted_year.div_euclid(400)
        + day_of_year
        - 719_468;
    let seconds = days * 86_400 + hour * 3600 + minute * 60 + second;
    // Refuses separators and dates that do not exist.
    if date(seconds)? != whole {
        return None;
    }
    let (nanos, zone) = match rest.strip_prefix('.') {
        Some(rest) => {
            let end = rest.find(|c: char| !c.is_ascii_digit())?;
            let digits = integer(&rest[..end])?;
            (format!("{digits:0<9}")[..9].parse().ok()?, &rest[end..])
        }
        None => (0, rest),
    };
    let offset = match zone.as_bytes() {
        b"Z" => 0,
        [sign @ (b'+' | b'-'), _, _, b':', _, _] => {
            let hours: i64 = integer(&zone[1..3])?.parse().ok()?;
            let minutes: i64 = integer(&zone[4..6])?.parse().ok()?;
            let seconds = hours * 3600 + minutes * 60;
            let valid = hours <= 24 && minutes < 60;
            valid.then_some(if *sign == b'+' { seconds } else { -seconds })?
        }
        _ => return None,
    };
    let seconds = seconds - offset;
    (seconds >= YEAR_ONE).then_some((seconds, nanos))
}

/// Nanoseconds from the form of Go's `time.ParseDuration`, such as `1h30.5s`.
fn duration(text: &str) -> Option<i64> {
    let mut rest = text.strip_prefix(['-', '+']).unwrap_or(text);
    if rest == "0" {
        return Some(0);
    }
    let mut total = 0i128;
    if rest.is_empty() {
        return None;
    }
    while !rest.is_empty() {
        let end = rest.find(|c: char| c != '.' && !c.is_ascii_digit())?;
        let (number, tail) = rest.split_at(end);
        let end = tail
            .find(|c: char| c == '.' || c.is_ascii_digit())
            .unwrap_or(tail.len());
        let (unit, tail) = tail.split_at(end);
        let unit: i128 = match unit {
            "ns" => 1,
            "us" | "µs" | "μs" => 1_000,
            "ms" => 1_000_000,
            "s" => 1_000_000_000,
            "m" => 60_000_000_000,
            "h" => 3_600_000_000_000,
            _ => return None,
        };
        let (whole, fraction) = number.split_once('.').unwrap_or((number, ""));
        if whole.is_empty() && fraction.is_empty() {
            return None;
        }
        // More digits than that are below a nanosecond.
        let fraction: String = fraction.chars().take(18).collect();
        let part = |digits: &str| match digits {
            "" => Some(0),
            _ => integer(digits)?.parse::<i64>().ok().map(i128::from),
        };
        let scale = 10i128.pow(fraction.len() as u32);
        total += part(whole)? * unit + part(&fraction)? * unit / scale;
        rest = tail;
    }
    i64::try_from(if text.starts_with('-') { -total } else { total }).ok()
}

fn seconds_and_nanos(seconds: i64, nanos: i64) -> Vec<u8> {
    let mut out = Vec::new();
    for (number, value) in [(1, seconds), (2, nanos)] {
        if value != 0 {
            encode_key(number, WireType::Varint, &mut out);
            encode_varint(value as u64, &mut out);
        }
    }
    out
}

fn write_key(out: &mut Vec<u8>, field: &FieldDescriptor) {
    let wire = match field.kind() {
        Kind::String | Kind::Bytes | Kind::Message(_) => WireType::LengthDelimited,
        Kind::Double | Kind::Fixed64 | Kind::Sfixed64 => WireType::SixtyFourBit,
        Kind::Float | Kind::Fixed32 | Kind::Sfixed32 => WireType::ThirtyTwoBit,
        _ => WireType::Varint,
    };
    encode_key(field.number(), wire, out);
}

fn write_bytes(out: &mut Vec<u8>, number: u32, bytes: &[u8]) {
    encode_key(number, WireType::LengthDelimited, out);
    write_length(out, bytes);
}

fn write_length(out: &mut Vec<u8>, bytes: &[u8]) {
    encode_varint(bytes.len() as u64, out);
    out.extend_from_slice(bytes);
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn refuses_what_go_reads_in_another_way() {
        let coin = POOL.get_message_by_name("cosmos.base.v1beta1.Coin").unwrap();
        let read = |amount: &str| from_json(&coin, &format!(r#"{{"amount":"{amount}"}}"#));
        assert_eq!(read("10").unwrap(), b"\x12\x0210");
        for amount in ["010", "0x10", "1_0", "0b1"] {
            assert!(read(amount).is_err(), "{amount}");
        }
        let two = r#"{"single":{"mode":1},"multi":{}}"#;
        let mode = POOL.get_message_by_name("cosmos.tx.v1beta1.ModeInfo").unwrap();
        assert!(from_json(&mode, two).unwrap_err().contains("oneof"));
    }

    #[test]
    fn refuses_deep_nesting() {
        let body = POOL.get_message_by_name("cosmos.tx.v1beta1.TxBody").unwrap();
        let open = r#"{"messages":[{"@type":"/cosmos.tx.v1beta1.TxBody","messages":["#;
        let json = open.repeat(5000) + &"]}]}".repeat(5000);
        assert!(from_json(&body, &json).is_err());
    }
}
