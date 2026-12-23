//! JSON-RPC 2.0 messages, without transport and without methods.

use serde::{Deserialize, Serialize};
use serde_json::value::RawValue;
use serde_json::Value;

/// One call. A call without an ID is a notification and gets no reply.
#[derive(Debug, Deserialize)]
pub struct Call {
    /// Exactly as the client wrote it. `null` counts as missing.
    #[serde(default)]
    pub id: Option<Box<RawValue>>,
    #[serde(default)]
    pub method: String,
    #[serde(default)]
    pub params: Option<Box<RawValue>>,
}

#[derive(Debug)]
pub enum Request {
    Single(Call),
    /// Answered by an array, in the same order.
    Batch(Vec<Call>),
}

#[derive(Debug, PartialEq, Eq)]
pub enum BadRequest {
    /// The reason, for the error's `data`.
    Json(String),
    BatchTooLong,
}

impl Request {
    /// Reads a request body. `max_batch` bounds the calls that are kept, so a
    /// long batch costs no more memory than its body.
    pub fn parse(
        body: &[u8],
        max_batch: usize,
    ) -> std::result::Result<Self, BadRequest> {
        let first = body.iter().find(|b| !b.is_ascii_whitespace());
        let json = |e: serde_json::Error| {
            BadRequest::Json(match e.is_eof() {
                true => "unexpected end of JSON input".into(),
                false => e.to_string(),
            })
        };
        // Go reads it as an empty batch.
        if body.trim_ascii() == b"null" {
            return Ok(Self::Batch(Vec::new()));
        }
        if first != Some(&b'[') {
            return serde_json::from_slice(body).map(Self::Single).map_err(json);
        }
        let calls: Vec<&RawValue> =
            serde_json::from_slice(body).map_err(json)?;
        if calls.len() > max_batch {
            return Err(BadRequest::BatchTooLong);
        }
        calls
            .into_iter()
            .map(|call| serde_json::from_str(call.get()))
            .collect::<std::result::Result<_, _>>()
            .map(Self::Batch)
            .map_err(json)
    }
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
pub struct RpcError {
    pub code: i64,
    pub message: String,
    /// The reason. Text, except in a few errors such as an overload.
    #[serde(skip_serializing_if = "Value::is_null")]
    pub data: Value,
}

impl RpcError {
    /// Leaves out an empty `data`, as Go does.
    pub fn new(code: i64, message: &str, data: impl ToString) -> Self {
        Self {
            code,
            message: message.into(),
            data: match data.to_string() {
                text if text.is_empty() => Value::Null,
                text => text.into(),
            },
        }
    }

    pub fn parse(why: impl ToString) -> Self {
        Self::new(-32700, "Parse error. Invalid JSON", why)
    }

    pub fn invalid_request(why: impl ToString) -> Self {
        Self::new(-32600, "Invalid Request", why)
    }

    pub fn method_not_found() -> Self {
        Self::new(-32601, "Method not found", "")
    }

    pub fn invalid_params(why: impl ToString) -> Self {
        Self::new(-32602, "Invalid params", why)
    }

    pub fn internal(why: impl ToString) -> Self {
        Self::new(-32603, "Internal error", why)
    }

    pub fn server(why: impl ToString) -> Self {
        Self::new(-32000, "Server error", why)
    }
}

/// One reply. `result` is JSON already.
pub fn reply(
    id: Option<&RawValue>,
    result: std::result::Result<&RawValue, &RpcError>,
) -> String {
    #[derive(Serialize)]
    struct Reply<'a> {
        jsonrpc: &'static str,
        #[serde(skip_serializing_if = "Option::is_none")]
        id: Option<&'a RawValue>,
        #[serde(skip_serializing_if = "Option::is_none")]
        result: Option<&'a RawValue>,
        #[serde(skip_serializing_if = "Option::is_none")]
        error: Option<&'a RpcError>,
    }
    encode(&Reply {
        jsonrpc: "2.0",
        id,
        result: result.ok(),
        error: result.err(),
    })
}

/// Serializes like Go's `encoding/json`, which also escapes the characters that
/// are special in HTML. Escaping twice changes nothing.
pub fn encode(value: &impl Serialize) -> String {
    let plain = serde_json::to_string(value).expect("keys are strings");
    let mut out = String::with_capacity(plain.len());
    let mut copied = 0;
    // These characters occur only inside strings.
    for (at, found) in
        plain.match_indices(['<', '>', '&', '\u{2028}', '\u{2029}'])
    {
        out.push_str(&plain[copied..at]);
        let c = u32::from(found.chars().next().expect("a match has one"));
        out.push_str(&format!("\\u{c:04x}"));
        copied = at + found.len();
    }
    out.push_str(&plain[copied..]);
    out
}

#[cfg(test)]
#[path = "jsonrpc_test.rs"]
mod tests;
