//! Method arguments, decoded with the rules of the Go node.
//!
//! JSON-RPC and URI calls accept different forms. Both write 64-bit integers
//! as strings. A URI may also give them bare, and bytes as `0x` hex or as plain
//! text in quotes.

use std::collections::HashMap;

use base64::{prelude::BASE64_STANDARD, Engine};
use nibiru_bft_types::{Bytes, Evidence};
use serde_json::value::RawValue;
use serde_json::Value;

use crate::json::Go;

type Result<T> = std::result::Result<T, String>;

/// The arguments of one call, each still as text.
#[derive(Clone, Debug)]
pub struct Args {
    /// Whether they come from a URI. They are JSON values otherwise.
    pub uri: bool,
    pub values: HashMap<String, String>,
}

impl Args {
    pub fn from_uri(values: HashMap<String, String>) -> Self {
        Self { uri: true, values }
    }

    /// `positional` are the names that an array of parameters fills.
    pub fn from_json(
        params: Option<&RawValue>,
        positional: &[&str],
    ) -> Result<Self> {
        let raw = params.map_or("null", RawValue::get);
        let text = |v: Box<RawValue>| v.get().to_string();
        type Object = Option<HashMap<String, Box<RawValue>>>;
        if let Ok(map) = serde_json::from_str::<Object>(raw) {
            let map = map.unwrap_or_default().into_iter();
            let values = map.map(|(name, v)| (name, text(v))).collect();
            return Ok(Self { uri: false, values });
        }
        let list: Vec<Box<RawValue>> =
            serde_json::from_str(raw).map_err(|_| {
                let kind = kind(&serde_json::from_str(raw).unwrap_or_default());
                format!(
                    "unknown type for JSON params: json: cannot unmarshal \
                     {kind} into Go value of type []jsontext.Value. Expected \
                     map or array"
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
        let names = positional.iter().map(|name| name.to_string());
        let values = names.zip(list.into_iter().map(text)).collect();
        Ok(Self { uri: false, values })
    }

    /// The text of an argument, or `None` if it is missing or null.
    pub fn text(&self, name: &str) -> Option<&str> {
        let text = self.values.get(name)?;
        (!matches!(text.as_str(), "" | "null")).then_some(text)
    }

    fn json(&self, name: &str) -> Result<Option<Value>> {
        let Some(text) = self.text(name) else {
            return Ok(None);
        };
        serde_json::from_str(text)
            .map(Some)
            .map_err(|e| syntax(text, &e))
    }

    /// The bytes of a `0x` argument, which only a URI may have, and only for
    /// text and bytes.
    fn hex(&self, name: &str) -> Result<Option<Vec<u8>>> {
        let digits = self.text(name).filter(|_| self.uri).and_then(|text| {
            text.strip_prefix("0x").or(text.strip_prefix("0X"))
        });
        digits.map(decode_hex).transpose()
    }

    fn no_hex(&self, name: &str, expected: &str) -> Result<()> {
        match self.text(name).and_then(|text| text.get(..2)) {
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
        match self.json(name)? {
            None => Ok(None),
            Some(Value::String(text)) => Ok(Some(text)),
            Some(other) => Err(mismatch(&other, "string")),
        }
    }

    /// `[]byte` in Go: base64 in JSON.
    pub fn bytes(&self, name: &str) -> Result<Bytes> {
        let go_type = if name == "tx" { "types.Tx" } else { "[]uint8" };
        if let Some(bytes) = self.uri_bytes(name)? {
            return Ok(bytes);
        }
        match self.json(name)? {
            None => Ok(Bytes::new()),
            Some(Value::String(text)) => {
                let bytes = BASE64_STANDARD.decode(text);
                bytes.map(Into::into).map_err(|e| {
                    let why = match e {
                        base64::DecodeError::InvalidByte(at, _) => {
                            format!("illegal base64 data at input byte {at}")
                        }
                        other => other.to_string(),
                    };
                    format!(
                        "json: cannot unmarshal string into Go value of type \
                         {go_type}: {why}"
                    )
                })
            }
            Some(other) => Err(mismatch(&other, go_type)),
        }
    }

    /// `HexBytes` in Go: hex in JSON.
    pub fn hex_bytes(&self, name: &str) -> Result<Bytes> {
        if let Some(bytes) = self.uri_bytes(name)? {
            return Ok(bytes);
        }
        let Some(text) = self.text(name) else {
            return Ok(Bytes::new());
        };
        let digits = text.strip_prefix('"').and_then(|t| t.strip_suffix('"'));
        match digits {
            Some(digits) => decode_hex(digits).map(Into::into),
            None => Err(format!("invalid hex string: {text}")),
        }
    }

    /// The forms of bytes that only a URI may have.
    fn uri_bytes(&self, name: &str) -> Result<Option<Bytes>> {
        if let Some(bytes) = self.hex(name)? {
            return Ok(Some(bytes.into()));
        }
        let quoted =
            |t: &&str| t.len() > 1 && t.starts_with('"') && t.ends_with('"');
        match self.text(name).filter(|_| self.uri).filter(quoted) {
            Some(_) => Ok(self.string(name)?.map(Into::into)),
            None => Ok(None),
        }
    }

    pub fn bool(&self, name: &str) -> Result<bool> {
        self.no_hex(name, "bool")?;
        match self.json(name)? {
            None => Ok(false),
            Some(Value::Bool(value)) => Ok(value),
            Some(other) => Err(mismatch(&other, "bool")),
        }
    }

    /// `kind` is the type in Go: `int`, `int64` or `uint`.
    pub fn int<T: std::str::FromStr>(
        &self,
        name: &str,
        kind: &str,
    ) -> Result<Option<T>> {
        self.no_hex(name, kind)?;
        let Some(text) = self.text(name) else {
            return Ok(None);
        };
        let quoted = text.strip_prefix('"').and_then(|t| t.strip_suffix('"'));
        let digits = match quoted {
            Some(digits) => digits,
            None if self.uri && is_int(text) => text,
            None => {
                return Err(format!(
                    "invalid 64-bit integer encoding {text:?}, expected string"
                ))
            }
        };
        let value = match serde_json::from_str::<Value>(digits) {
            Ok(value) => value,
            Err(e) => return Err(syntax(digits, &e)),
        };
        if !value.is_number() {
            // Go leaves the number at zero for a null in quotes.
            return match value.is_null() {
                true => Ok("0".parse().ok()),
                false => Err(mismatch(&value, kind)),
            };
        }
        digits.parse().map(Some).map_err(|_| {
            format!(
                "json: cannot unmarshal number {digits} into Go value of type \
                 {kind}"
            )
        })
    }

    pub fn evidence(&self, name: &str) -> Result<Option<Evidence>> {
        self.no_hex(name, "interface")?;
        let Some(text) = self.text(name) else {
            return Ok(None);
        };
        let evidence = serde_json::from_str::<Go<Evidence>>(text);
        evidence.map(|e| Some(e.0)).map_err(|e| e.to_string())
    }
}

fn is_int(text: &str) -> bool {
    let digits = text.strip_prefix('-').unwrap_or(text);
    !digits.is_empty() && digits.bytes().all(|b| b.is_ascii_digit())
}

fn decode_hex(digits: &str) -> Result<Vec<u8>> {
    if let Some(c) = digits.chars().find(|c| !c.is_ascii_hexdigit()) {
        let code = u32::from(c);
        return Err(format!("encoding/hex: invalid byte: U+{code:04X} '{c}'"));
    }
    let odd = |_| "encoding/hex: odd length hex string".to_string();
    hex::decode(digits).map_err(odd)
}

/// Words the common syntax errors as Go does.
fn syntax(text: &str, error: &serde_json::Error) -> String {
    let mut chars = text.trim_start().chars();
    match chars.next() {
        // A number ends after a leading zero.
        Some('0') if text.len() > 1 => {
            let c = chars.next().unwrap_or_default();
            format!("invalid character '{c}' after top-level value")
        }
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
    let kind = kind(value);
    format!("json: cannot unmarshal {kind} into Go value of type {go_type}")
}
