//! Reads protobuf JSON into the bytes that Go's gogoproto writes for it. This
//! is the reverse of `nibiru_node_grpc::to_json`, and every message, query and
//! transaction file of this client goes through it.

use std::collections::BTreeMap;

use anyhow::{anyhow, bail, ensure, Context, Result};
use base64::prelude::{Engine, BASE64_STANDARD};
use nibiru_node_grpc::POOL;
use prost::encoding::{encode_key, encode_varint, WireType};
use prost_reflect::{FieldDescriptor, Kind, MessageDescriptor};
use serde_json::value::RawValue;

type Fields<'a> = BTreeMap<String, &'a RawValue>;

/// Go stops at the same depth.
const MAX_DEPTH: usize = 100;

pub fn descriptor(name: &str) -> Result<MessageDescriptor> {
    POOL.get_message_by_name(name)
        .ok_or_else(|| anyhow!("unknown message type {name}"))
}

/// Encodes the JSON of a message whose full name is `name`.
pub fn from_json(name: &str, json: &str) -> Result<Vec<u8>> {
    let json = serde_json::from_str(json)?;
    message(&descriptor(name)?, json, 0)
}

/// Encodes JSON with an `@type` as a `google.protobuf.Any`.
pub fn any_from_json(json: &str) -> Result<prost_types::Any> {
    any(serde_json::from_str(json)?, 0)
}

fn fields(json: &RawValue) -> Result<Fields<'_>> {
    Ok(serde_json::from_str(json.get())?)
}

fn any(json: &RawValue, depth: usize) -> Result<prost_types::Any> {
    let mut fields = fields(json)?;
    let url = fields.remove("@type").context("Any JSON doesn't have '@type'")?;
    let type_url: String = serde_json::from_str(url.get())?;
    let name = type_url.rsplit('/').next().unwrap_or_default();
    let descriptor = POOL
        .get_message_by_name(name)
        .ok_or_else(|| anyhow!("unable to resolve type URL {type_url}"))?;
    Ok(prost_types::Any {
        value: encode(&descriptor, fields, depth + 1)?,
        type_url,
    })
}

fn message(descriptor: &MessageDescriptor, json: &RawValue, depth: usize) -> Result<Vec<u8>> {
    match descriptor.full_name() {
        "google.protobuf.Any" => Ok(prost::Message::encode_to_vec(&any(json, depth)?)),
        "google.protobuf.Timestamp" => {
            let time: prost_types::Timestamp = serde_json::from_str::<String>(json.get())?
                .parse()
                .map_err(|e| anyhow!("bad Timestamp: {e}"))?;
            Ok(prost::Message::encode_to_vec(&time))
        }
        "google.protobuf.Duration" => {
            let span: prost_types::Duration = serde_json::from_str::<String>(json.get())?
                .parse()
                .map_err(|e| anyhow!("bad Duration: {e}"))?;
            Ok(prost::Message::encode_to_vec(&span))
        }
        _ => encode(descriptor, fields(json)?, depth),
    }
}

fn encode(descriptor: &MessageDescriptor, mut json: Fields, depth: usize) -> Result<Vec<u8>> {
    ensure!(depth < MAX_DEPTH, "message is nested too deeply");
    let mut out = vec![];
    // In the order of the field numbers.
    for field in descriptor.fields() {
        let value = json.remove(field.name()).or_else(|| json.remove(field.json_name()));
        let value = value.filter(|v| v.get() != "null");
        write_field(&mut out, &field, value, depth).with_context(|| field.name().to_owned())?;
    }
    if let Some(name) = json.keys().next() {
        bail!("unknown field {name:?} in {}", descriptor.full_name());
    }
    Ok(out)
}

fn write_field(
    out: &mut Vec<u8>,
    field: &FieldDescriptor,
    json: Option<&RawValue>,
    depth: usize,
) -> Result<()> {
    let number = field.number();
    let mut write_bytes = |bytes: &[u8]| {
        encode_key(number, WireType::LengthDelimited, out);
        encode_varint(bytes.len() as u64, out);
        out.extend_from_slice(bytes);
    };
    ensure!(!field.is_map(), "maps are not supported");
    if field.is_list() {
        let Some(json) = json else { return Ok(()) };
        let items: Vec<&RawValue> = serde_json::from_str(json.get())?;
        if matches!(field.kind(), Kind::String | Kind::Bytes | Kind::Message(_)) {
            for item in items {
                write_bytes(&length_delimited(field, item, depth)?);
            }
        } else if !items.is_empty() {
            ensure!(!is_fixed(field), "fixed-width lists are not supported");
            let mut packed = vec![];
            for item in items {
                encode_varint(scalar(field, item)?, &mut packed);
            }
            write_bytes(&packed);
        }
        return Ok(());
    }
    // Go writes these fields even when they hold nothing.
    let always = !option(field, "nullable").is_none_or(|v| v == "true")
        && (matches!(field.kind(), Kind::Message(_)) || option(field, "customtype").is_some());
    match field.kind() {
        Kind::String | Kind::Bytes | Kind::Message(_) => {
            let bytes = match json {
                Some(json) => length_delimited(field, json, depth)?,
                None if always => empty(field, depth)?,
                None => return Ok(()),
            };
            let present = matches!(field.kind(), Kind::Message(_))
                || option(field, "customtype").is_some()
                || field.containing_oneof().is_some();
            if present || !bytes.is_empty() {
                write_bytes(&bytes);
            }
        }
        _ => {
            let Some(json) = json else { return Ok(()) };
            let value = scalar(field, json)?;
            if value == 0 && field.containing_oneof().is_none() {
                return Ok(());
            }
            match field.kind() {
                Kind::Fixed32 | Kind::Sfixed32 => {
                    encode_key(number, WireType::ThirtyTwoBit, out);
                    out.extend((value as u32).to_le_bytes());
                }
                Kind::Fixed64 | Kind::Sfixed64 => {
                    encode_key(number, WireType::SixtyFourBit, out);
                    out.extend(value.to_le_bytes());
                }
                _ => {
                    encode_key(number, WireType::Varint, out);
                    encode_varint(value, out);
                }
            }
        }
    }
    Ok(())
}

/// What Go writes for a field that is always present and was not set.
fn empty(field: &FieldDescriptor, depth: usize) -> Result<Vec<u8>> {
    if let Kind::Message(inner) = field.kind() {
        return encode(&inner, Fields::new(), depth + 1);
    }
    Ok(match go_type(field).as_str() {
        "EIP55Addr" => vec![0; 20],
        "Int" | "Uint" | "Dec" | "LegacyDec" => b"0".to_vec(),
        _ => vec![],
    })
}

fn is_fixed(field: &FieldDescriptor) -> bool {
    use Kind::{Fixed32, Fixed64, Sfixed32, Sfixed64};
    matches!(field.kind(), Fixed32 | Fixed64 | Sfixed32 | Sfixed64)
}

fn length_delimited(field: &FieldDescriptor, json: &RawValue, depth: usize) -> Result<Vec<u8>> {
    if let Kind::Message(inner) = field.kind() {
        return message(&inner, json, depth + 1);
    }
    let go_type = go_type(field);
    if go_type == "RawContractMessage" {
        return Ok(json.get().as_bytes().to_vec());
    }
    let text: String = serde_json::from_str(json.get())?;
    match go_type.as_str() {
        "Int" | "Uint" => Ok(integer(&text)?.into_bytes()),
        "Dec" | "LegacyDec" => Ok(decimal(&text)?.into_bytes()),
        "EIP55Addr" => Ok(eth_address(&text)?.to_vec()),
        "HexBytes" => Ok(hex::decode(&text)?),
        _ if matches!(field.kind(), Kind::String) => Ok(text.into_bytes()),
        _ => Ok(BASE64_STANDARD.decode(&text)?),
    }
}

/// A number, boolean or enum as the varint or fixed value on the wire.
fn scalar(field: &FieldDescriptor, json: &RawValue) -> Result<u64> {
    // 64-bit integers may be quoted.
    let text = json.get().trim_matches('"');
    let bad = || anyhow!("invalid value {}", json.get());
    let zigzag = |n: i64| ((n << 1) ^ (n >> 63)) as u64;
    Ok(match field.kind() {
        Kind::Bool => u64::from(text.parse::<bool>().map_err(|_| bad())?),
        Kind::Int32 | Kind::Sfixed32 => i64::from(text.parse::<i32>().map_err(|_| bad())?) as u64,
        Kind::Int64 | Kind::Sfixed64 => text.parse::<i64>().map_err(|_| bad())? as u64,
        Kind::Uint32 | Kind::Fixed32 => u64::from(text.parse::<u32>().map_err(|_| bad())?),
        Kind::Uint64 | Kind::Fixed64 => text.parse().map_err(|_| bad())?,
        Kind::Sint32 => zigzag(i64::from(text.parse::<i32>().map_err(|_| bad())?)),
        Kind::Sint64 => zigzag(text.parse().map_err(|_| bad())?),
        Kind::Enum(names) => {
            let name = match (names.full_name(), text) {
                ("cosmwasm.wasm.v1.AccessType", "Unspecified") => "ACCESS_TYPE_UNSPECIFIED",
                ("cosmwasm.wasm.v1.AccessType", "Nobody") => "ACCESS_TYPE_NOBODY",
                ("cosmwasm.wasm.v1.AccessType", "Everybody") => "ACCESS_TYPE_EVERYBODY",
                ("cosmwasm.wasm.v1.AccessType", "AnyOfAddresses") => {
                    "ACCESS_TYPE_ANY_OF_ADDRESSES"
                }
                (_, name) => name,
            };
            let number = names.get_value_by_name(name).map(|v| v.number());
            let number = number.or_else(|| text.parse().ok()).ok_or_else(bad)?;
            i64::from(number) as u64
        }
        _ => bail!("floats are not supported"),
    })
}

/// The text of a gogoproto option, if the field has it.
fn option(field: &FieldDescriptor, name: &str) -> Option<String> {
    let extension = POOL.get_extension_by_name(&format!("gogoproto.{name}"))?;
    let options = field.options();
    if !options.has_extension(&extension) {
        return None;
    }
    let value = options.get_extension(&extension);
    let text = value.as_str().map(str::to_owned);
    text.or_else(|| value.as_bool().map(|b| b.to_string())).filter(|s| !s.is_empty())
}

/// The Go type of a field that has its own, without the package.
fn go_type(field: &FieldDescriptor) -> String {
    let name = option(field, "customtype").or_else(|| option(field, "casttype"));
    name.and_then(|t| t.rsplit('.').next().map(str::to_owned)).unwrap_or_default()
}

/// `math.Int` in its shortest form.
fn integer(text: &str) -> Result<String> {
    let (sign, digits) = match text.strip_prefix('-') {
        Some(digits) => ("-", digits),
        None => ("", text),
    };
    ensure!(
        !digits.is_empty() && digits.bytes().all(|b| b.is_ascii_digit()),
        "failed to set math/big.Int: {text}"
    );
    Ok(match digits.trim_start_matches('0') {
        "" => "0".into(),
        digits => format!("{sign}{digits}"),
    })
}

/// A decimal as its count of 10^-18.
fn decimal(text: &str) -> Result<String> {
    let (whole, fraction) = text.split_once('.').unwrap_or((text, ""));
    ensure!(fraction.len() <= 18, "{text} exceeds the maximum of 18 decimals");
    integer(&format!("{whole}{fraction:0<18}")).with_context(|| format!("invalid decimal {text}"))
}

/// Reads 20 bytes of hex, with or without `0x`.
pub fn eth_address(text: &str) -> Result<[u8; 20]> {
    let digits = text.strip_prefix("0x").or_else(|| text.strip_prefix("0X")).unwrap_or(text);
    let mut address = [0; 20];
    hex::decode_to_slice(digits, &mut address).map_err(|_| {
        anyhow!(
            "EIP55AddrError: input \"{text}\" is not an ERC55-compliant, 20 byte hex address"
        )
    })?;
    Ok(address)
}

#[cfg(test)]
#[path = "proto_json_test.rs"]
mod tests;
