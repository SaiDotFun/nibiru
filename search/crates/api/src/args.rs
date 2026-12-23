//! Method arguments, decoded with the rules of the Go node.
//!
//! JSON-RPC and URI calls accept different forms. Both write 64-bit integers
//! as strings, and a URI may also give them bare and byte strings as `0x` hex.

use std::collections::HashMap;

use base64::prelude::{Engine as _, BASE64_STANDARD};
use nibiru_search_query::{AttributeFilter, EventGroup, TxFilter};
use serde_json::value::RawValue;
use serde_json::{Map, Value};

use crate::events::EventFilter;

type Result<T> = std::result::Result<T, String>;

/// The arguments of one call, each still as text.
pub struct Args {
    uri: bool,
    values: HashMap<String, String>,
}

impl Args {
    pub fn from_uri(values: HashMap<String, String>) -> Self {
        Args { uri: true, values }
    }

    /// `positional` are the names an array of parameters may fill.
    pub fn from_json(
        params: Option<&RawValue>,
        positional: &[&str],
    ) -> Result<Self> {
        let raw = params.map_or("null", RawValue::get);
        let owned = |v: Box<RawValue>| v.get().to_string();
        type Object = Option<HashMap<String, Box<RawValue>>>;
        let values = if let Ok(map) = serde_json::from_str::<Object>(raw) {
            map.unwrap_or_default()
                .into_iter()
                .map(|(k, v)| (k, owned(v)))
                .collect()
        } else {
            let list: Vec<Box<RawValue>> = serde_json::from_str(raw).map_err(|_| {
                let kind = kind(&serde_json::from_str(raw).unwrap_or_default());
                format!(
                    "unknown type for JSON params: json: cannot unmarshal {kind} into Go value \
                     of type []jsontext.Value. Expected map or array"
                )
            })?;
            if list.len() != positional.len() {
                let given: Vec<_> = list.iter().map(|v| v.get()).collect();
                return Err(format!(
                    "expected {} parameters ([{}]), got {} ([{}])",
                    positional.len(),
                    positional.join(" "),
                    list.len(),
                    given.join(" ")
                ));
            }
            positional
                .iter()
                .map(|n| n.to_string())
                .zip(list.into_iter().map(owned))
                .collect()
        };
        Ok(Args { uri: false, values })
    }

    /// The value of an argument, or `None` if it is missing or null.
    fn json(&self, name: &str) -> Result<Option<Value>> {
        match self.values.get(name).filter(|text| !text.is_empty()) {
            Some(text) => {
                match serde_json::from_str(text).map_err(|e| syntax(text, &e))? {
                    Value::Null => Ok(None),
                    value => Ok(Some(value)),
                }
            }
            None => Ok(None),
        }
    }

    /// The bytes of a `0x` argument, which only URI calls accept.
    fn hex(&self, name: &str) -> Result<Option<Vec<u8>>> {
        let Some(text) = self.values.get(name).filter(|_| self.uri) else {
            return Ok(None);
        };
        match text.get(..2) {
            Some("0x" | "0X") => {
                let invalid = |c: &char| !c.is_ascii_hexdigit();
                if let Some(c) = text[2..].chars().find(invalid) {
                    let code = u32::from(c);
                    return Err(format!(
                        "encoding/hex: invalid byte: U+{code:04X} '{c}'"
                    ));
                }
                let odd = |_| "encoding/hex: odd length hex string".to_string();
                hex::decode(&text[2..]).map(Some).map_err(odd)
            }
            _ => Ok(None),
        }
    }

    fn no_hex(&self, name: &str, expected: &str) -> Result<()> {
        match self.values.get(name).and_then(|text| text.get(..2)) {
            Some("0x" | "0X") if self.uri => {
                Err(format!("got a hex string arg, but expected '{expected}'"))
            }
            _ => Ok(()),
        }
    }

    pub fn string(&self, name: &str) -> Result<Option<String>> {
        if let Some(bytes) = self.hex(name)? {
            return Ok(Some(String::from_utf8_lossy(&bytes).into_owned()));
        }
        self.json(name)?.map(|v| string(&v)).transpose()
    }

    pub fn bytes(&self, name: &str) -> Result<Vec<u8>> {
        if let Some(bytes) = self.hex(name)? {
            return Ok(bytes);
        }
        let Some(value) = self.json(name)? else {
            return Ok(Vec::new());
        };
        let text = match value {
            Value::String(text) => text,
            other => return Err(mismatch(&other, "[]uint8")),
        };
        if self.uri {
            return Ok(text.into_bytes());
        }
        BASE64_STANDARD.decode(text).map_err(|e| {
            let why = match e {
                base64::DecodeError::InvalidByte(at, _) => {
                    format!("illegal base64 data at input byte {at}")
                }
                other => other.to_string(),
            };
            format!("json: cannot unmarshal string into Go value of type []uint8: {why}")
        })
    }

    pub fn bool(&self, name: &str) -> Result<bool> {
        self.no_hex(name, "bool")?;
        self.json(name)?.map_or(Ok(false), |v| bool(&v))
    }

    pub fn int(&self, name: &str) -> Result<Option<i64>> {
        self.no_hex(name, "int")?;
        if let Some(text) = self.values.get(name).filter(|_| self.uri) {
            let digits = text.strip_prefix('-').unwrap_or(text);
            if !digits.is_empty() && digits.bytes().all(|b| b.is_ascii_digit()) {
                return parse_int(text, "int").map(Some);
            }
        }
        match self.values.get(name).map(String::as_str) {
            // Go looks for the quotes before it parses.
            Some(text)
                if !matches!(text, "" | "null") && !text.starts_with('"') =>
            {
                Err(not_a_string(text))
            }
            _ => self.json(name)?.map(|v| int(&v, "int")).transpose(),
        }
    }

    pub fn tx_filter(&self, name: &str) -> Result<Option<TxFilter>> {
        self.no_hex(name, "struct")?;
        let Some(value) = self.json(name)? else {
            return Ok(None);
        };
        let fields = object(&value)?;
        Ok(Some(TxFilter {
            hash: field(fields, "hash", string)?,
            min_height: field(fields, "min_height", height)?,
            max_height: field(fields, "max_height", height)?,
            events: field(fields, "events", |v| {
                list(v, |group| {
                    let fields = object(group)?;
                    Ok(EventGroup {
                        kind: field(fields, "type", string)?,
                        attributes: field(fields, "attributes", attributes)?,
                    })
                })
            })?,
        }))
    }

    pub fn event_filter(&self, name: &str) -> Result<Option<EventFilter>> {
        self.no_hex(name, "struct")?;
        let Some(value) = self.json(name)? else {
            return Ok(None);
        };
        let fields = object(&value)?;
        Ok(Some(EventFilter {
            min_height: field(fields, "min_height", height)?,
            max_height: field(fields, "max_height", height)?,
            phases: field(fields, "phases", |v| list(v, string))?,
            kind: field(fields, "type", string)?,
            attributes: field(fields, "attributes", attributes)?,
        }))
    }
}

fn attributes(value: &Value) -> Result<Vec<AttributeFilter>> {
    list(value, |item| {
        let fields = object(item)?;
        Ok(AttributeFilter {
            key: field(fields, "key", string)?,
            eq: field(fields, "eq", |v| string(v).map(Some))?,
            json_string_eq: field(fields, "json_string_eq", |v| {
                string(v).map(Some)
            })?,
            exists: field(fields, "exists", bool)?,
        })
    })
}

/// A missing or null field has the default value.
fn field<T: Default>(
    fields: &Map<String, Value>,
    name: &str,
    decode: impl Fn(&Value) -> Result<T>,
) -> Result<T> {
    match fields.get(name) {
        None | Some(Value::Null) => Ok(T::default()),
        Some(value) => decode(value),
    }
}

/// Null elements have the default value.
fn list<T: Default>(
    value: &Value,
    decode: impl Fn(&Value) -> Result<T>,
) -> Result<Vec<T>> {
    let Value::Array(items) = value else {
        return Err(mismatch(value, "[]jsontext.Value"));
    };
    items
        .iter()
        .map(|v| {
            if v.is_null() {
                Ok(T::default())
            } else {
                decode(v)
            }
        })
        .collect()
}

fn object(value: &Value) -> Result<&Map<String, Value>> {
    value
        .as_object()
        .ok_or_else(|| mismatch(value, "map[string]jsontext.Value"))
}

fn string(value: &Value) -> Result<String> {
    value
        .as_str()
        .map(String::from)
        .ok_or_else(|| mismatch(value, "string"))
}

fn bool(value: &Value) -> Result<bool> {
    value.as_bool().ok_or_else(|| mismatch(value, "bool"))
}

fn height(value: &Value) -> Result<i64> {
    int(value, "int64")
}

fn int(value: &Value, go_type: &str) -> Result<i64> {
    match value {
        Value::String(text) => parse_int(text, go_type),
        other => Err(not_a_string(&other.to_string())),
    }
}

/// Reads a JSON integer, which has no plus sign and no leading zeros.
fn parse_int(text: &str, go_type: &str) -> Result<i64> {
    let digits = text.strip_prefix('-').unwrap_or(text);
    if digits.is_empty() || !digits.bytes().all(|b| b.is_ascii_digit()) {
        return match serde_json::from_str::<Value>(text) {
            Ok(value) if value.is_number() => Err(format!(
                "json: cannot unmarshal number {text} into Go value of type {go_type}"
            )),
            Ok(value) => Err(mismatch(&value, go_type)),
            Err(e) => Err(syntax(text, &e)),
        };
    }
    if digits.len() > 1 && digits.starts_with('0') {
        let next = digits[1..].chars().next().unwrap_or('0');
        return Err(format!("invalid character '{next}' after top-level value"));
    }
    text.parse().map_err(|_| {
        format!("json: cannot unmarshal number {text} into Go value of type {go_type}")
    })
}

fn not_a_string(text: &str) -> String {
    format!("invalid 64-bit integer encoding {text:?}, expected string")
}

/// Words the common syntax errors as Go does.
fn syntax(text: &str, error: &serde_json::Error) -> String {
    match text.trim_start().chars().next() {
        _ if error.is_eof() => "unexpected end of JSON input".into(),
        Some(c)
            if !matches!(
                c,
                '"' | '-' | '0'..='9' | '[' | '{' | 't' | 'f' | 'n'
            ) =>
        {
            format!("invalid character '{c}' looking for beginning of value")
        }
        _ => error.to_string(),
    }
}

fn kind(value: &Value) -> &'static str {
    match value {
        Value::Null => "null",
        Value::Bool(_) => "bool",
        Value::Number(_) => "number",
        Value::String(_) => "string",
        Value::Array(_) => "array",
        Value::Object(_) => "object",
    }
}

fn mismatch(value: &Value, go_type: &str) -> String {
    format!(
        "json: cannot unmarshal {} into Go value of type {go_type}",
        kind(value)
    )
}

#[cfg(test)]
#[path = "args_test.rs"]
mod tests;
