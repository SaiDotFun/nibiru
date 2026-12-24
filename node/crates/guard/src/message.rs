//! JSON-RPC messages.

use std::fmt;
use std::sync::Arc;

use serde::de::{self, IgnoredAny, MapAccess, Visitor};
use serde::{Deserialize, Deserializer};
use serde_json::value::RawValue;
use serde_json::Value;

use crate::gojson;
use crate::rules::{CachePolicy, CachedErrors};

#[derive(Clone, Debug, PartialEq, Eq, Hash)]
pub enum Id {
    /// Written as `null`. Without any ID, a request is a notification.
    Null,
    Number(i64),
    Text(Arc<str>),
}

impl Id {
    fn read(raw: &RawValue) -> Option<Self> {
        match raw.get() {
            "null" => Some(Self::Null),
            text if text.starts_with('"') => {
                serde_json::from_str::<String>(text)
                    .ok()
                    .map(|text| Self::Text(text.into()))
            }
            number => number.parse().ok().map(Self::Number),
        }
    }
}

impl fmt::Display for Id {
    fn fmt(&self, f: &mut fmt::Formatter) -> fmt::Result {
        match self {
            Self::Null => f.write_str("null"),
            Self::Number(n) => n.fmt(f),
            Self::Text(text) => f.write_str(text),
        }
    }
}

/// A request, an answer or a notification. What it does not have is empty.
#[derive(Clone, Debug, Default)]
pub struct Message {
    pub version: String,
    pub id: Option<Id>,
    pub method: String,
    pub params: Option<Box<RawValue>>,
    pub result: Option<Box<RawValue>>,
    pub error: Option<RpcError>,
}

#[derive(Clone, Debug, Default, Deserialize)]
#[serde(default)]
pub struct RpcError {
    pub code: i64,
    pub message: String,
    pub data: Value,
}

/// Why something is not a message.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Bad {
    Json,
    Message,
}

pub const PARSE_ERROR: (i64, &str) = (-32700, "Parse error");
pub const INVALID: (i64, &str) = (-32600, "Invalid Request");
pub const UNAUTHORIZED: (i64, &str) = (401, "unauthorized access");
pub const RATE_LIMITED: (i64, &str) = (-32005, "rate limit exceeded");
pub const UPSTREAM_ERROR: (i64, &str) = (-32603, "upstream error");

const RESERVED: [&str; 4] = ["jsonrpc", "id", "method", "params"];

/// Whether another reader could take `key` for `name`. Go does so for these
/// letters too.
fn looks_like(key: &str, name: &str) -> bool {
    let mut letters = key.chars().map(|c| match c {
        '\u{17f}' => 's',
        '\u{212a}' => 'k',
        c => c.to_ascii_lowercase(),
    });
    name.chars().all(|c| letters.next() == Some(c)) && letters.next().is_none()
}

impl<'de> Deserialize<'de> for Message {
    fn deserialize<D: Deserializer<'de>>(d: D) -> Result<Self, D::Error> {
        struct Fields;

        impl<'de> Visitor<'de> for Fields {
            type Value = Message;

            fn expecting(&self, f: &mut fmt::Formatter) -> fmt::Result {
                f.write_str("a JSON-RPC message")
            }

            fn visit_map<A: MapAccess<'de>>(
                self,
                mut map: A,
            ) -> Result<Message, A::Error> {
                let mut message = Message::default();
                let mut seen = [false; RESERVED.len()];
                let text = |t: Option<String>| t.unwrap_or_default();
                let some =
                    |raw: Box<RawValue>| (raw.get() != "null").then_some(raw);
                while let Some(key) = map.next_key::<String>()? {
                    // Two readers must not see two different requests.
                    let at = RESERVED.iter().position(|r| looks_like(&key, r));
                    if let Some(at) = at {
                        if key != RESERVED[at] || seen[at] {
                            return Err(de::Error::custom("ambiguous key"));
                        }
                        seen[at] = true;
                    }
                    match key.as_str() {
                        "jsonrpc" => message.version = text(map.next_value()?),
                        "method" => message.method = text(map.next_value()?),
                        "params" => message.params = some(map.next_value()?),
                        "result" => message.result = Some(map.next_value()?),
                        "error" => message.error = map.next_value()?,
                        "id" => {
                            let id = Id::read(map.next_value()?);
                            let bad = || de::Error::custom("bad id");
                            message.id = Some(id.ok_or_else(bad)?);
                        }
                        _ => {
                            map.next_value::<IgnoredAny>()?;
                        }
                    }
                }
                Ok(message)
            }
        }

        d.deserialize_map(Fields)
    }
}

/// One message or a list. A list may have members that are no messages.
pub enum Parsed {
    One(Message),
    Many(Vec<Option<Message>>),
}

fn is_list(text: &str) -> bool {
    text.trim_start_matches([' ', '\t', '\r', '\n'])
        .starts_with('[')
}

impl Message {
    pub fn read(text: &str) -> Result<Self, Bad> {
        match serde_json::from_str::<Option<Self>>(text) {
            Ok(message) => Ok(message.unwrap_or_default()),
            Err(_) => match serde_json::from_str::<IgnoredAny>(text) {
                Ok(_) => Err(Bad::Message),
                Err(_) => Err(Bad::Json),
            },
        }
    }

    pub fn write(&self, id: Option<&Id>, out: &mut String) {
        out.push_str("{\"jsonrpc\":");
        gojson::write_str(&self.version, out);
        if let Some(id) = id {
            out.push_str(",\"id\":");
            match id {
                Id::Text(text) => gojson::write_str(text, out),
                id => out.push_str(&id.to_string()),
            }
        }
        if !self.method.is_empty() {
            out.push_str(",\"method\":");
            gojson::write_str(&self.method, out);
        }
        for (name, value) in [("params", &self.params), ("result", &self.result)]
        {
            if let Some(value) = value {
                out.push_str(",\"");
                out.push_str(name);
                out.push_str("\":");
                out.push_str(value.get());
            }
        }
        if let Some(error) = &self.error {
            out.push_str(",\"error\":{\"code\":");
            out.push_str(&error.code.to_string());
            out.push_str(",\"message\":");
            gojson::write_str(&error.message, out);
            if !error.data.is_null() {
                out.push_str(",\"data\":");
                gojson::write(&error.data, out);
            }
            out.push('}');
        }
        out.push('}');
    }

    /// The message with another ID.
    pub fn text(&self, id: Option<&Id>) -> String {
        let result = self.result.as_ref().map_or(0, |r| r.get().len());
        let mut out = String::with_capacity(result + 64);
        self.write(id, &mut out);
        out
    }

    pub fn failure(error: (i64, &str), data: Value) -> Self {
        Self {
            version: "2.0".into(),
            error: Some(RpcError {
                code: error.0,
                message: error.1.into(),
                data,
            }),
            ..Self::default()
        }
    }

    pub fn success(result: String) -> Self {
        Self {
            version: "2.0".into(),
            result: RawValue::from_string(result).ok(),
            ..Self::default()
        }
    }

    /// The bytes that it holds.
    pub fn size(&self) -> usize {
        let raw =
            |v: &Option<Box<RawValue>>| v.as_ref().map_or(0, |v| v.get().len());
        let error = self
            .error
            .as_ref()
            .map_or(0, |e| e.message.len() + gojson::to_string(&e.data).len());
        128 + self.method.len() + raw(&self.params) + raw(&self.result) + error
    }
}

impl Parsed {
    pub fn read(text: &str) -> Result<Self, Bad> {
        if !is_list(text) {
            return Message::read(text).map(Self::One);
        }
        let members: Vec<&RawValue> =
            serde_json::from_str(text).map_err(|_| Bad::Json)?;
        let read = |m: &&RawValue| {
            let object = m.get().starts_with('{');
            object.then(|| Message::read(m.get()).ok()).flatten()
        };
        Ok(Self::Many(members.iter().map(read).collect()))
    }
}

/// A request of a client. Its params are read, for rules and cache keys.
#[derive(Clone, Debug)]
pub struct Call {
    pub message: Message,
    pub params: Value,
}

const MAX_METHOD: usize = 256;

impl Call {
    /// The error has the ID for the answer. Without one, nothing is answered.
    pub fn new(message: Message) -> Result<Self, Option<Id>> {
        if message.method.len() > MAX_METHOD {
            return Err(message.id);
        }
        let params = match &message.params {
            None => Value::Null,
            // Too deep, or with numbers that do not fit.
            Some(raw) => {
                serde_json::from_str(raw.get()).map_err(|_| Some(Id::Null))?
            }
        };
        Ok(Self { message, params })
    }

    pub fn method(&self) -> &str {
        &self.message.method
    }

    /// Whether it changes the subscriptions of a connection.
    pub fn subscribes(&self) -> bool {
        matches!(
            self.method(),
            "subscribe"
                | "unsubscribe"
                | "unsubscribe_all"
                | "eth_subscribe"
                | "eth_unsubscribe"
        )
    }

    /// The parts of a cache key.
    pub fn key(&self, rule: u64, origin: bool) -> (u64, bool, &str, &Value) {
        (rule, origin, self.method(), &self.params)
    }
}

/// Whether the rule wants this answer in the cache.
pub fn wanted(answer: &Message, policy: &CachePolicy) -> bool {
    let classes = match policy.errors {
        CachedErrors::Deterministic => Some(false),
        CachedErrors::NodeConfig => Some(true),
        CachedErrors::None | CachedErrors::All => None,
    };
    match (&answer.error, classes) {
        (Some(error), Some(node_config)) => is_revert(error, node_config),
        (error, _) => {
            let empty = answer.result.as_ref().is_none_or(|r| r.get() == "null");
            (error.is_none() || policy.errors == CachedErrors::All)
                && (!empty || policy.empty_result)
        }
    }
}

/// Like `wanted`, for an answer that came with an HTTP status.
pub fn wanted_with_status(
    answer: &Message,
    policy: &CachePolicy,
    status: u16,
) -> bool {
    let by_class = matches!(
        policy.errors,
        CachedErrors::Deterministic | CachedErrors::NodeConfig
    );
    (status < 500 || (!by_class && policy.cooldown.is_zero()))
        && (status != 429 || !by_class)
        && wanted(answer, policy)
}

fn is_revert(error: &RpcError, node_config: bool) -> bool {
    let message = error.message.as_str();
    let starts = |start| message.starts_with(start);
    match error.code {
        3 => message == "execution reverted" || starts("execution reverted: "),
        -32000 => match message {
            "execution reverted" => true,
            "out of gas"
            | "contract creation code storage out of gas"
            | "rpc error: code = Internal desc = out of gas"
            | "rpc error: code = Internal desc = contract creation code \
               storage out of gas" => node_config,
            _ => {
                starts("execution reverted with reason \"")
                    || starts(
                        "execution reverted with undecodable reason (raw \
                         hex: ",
                    )
            }
        },
        _ => false,
    }
}

/// Whether the node gave up on a request.
pub fn timed_out(method: &str, answer: &Message) -> bool {
    let limit =
        |e: &RpcError| e.code == -32002 && e.message == "request timed out";
    execution_timed_out(method, answer)
        || answer.error.as_ref().is_some_and(limit)
}

/// Whether running this one request took too long.
pub fn execution_timed_out(method: &str, answer: &Message) -> bool {
    let Some(error) = &answer.error else {
        return false;
    };
    match (error.code, error.message.as_str()) {
        (-32603, message) => {
            method == "tx_search"
                && message == "Internal error"
                && error.data == "context deadline exceeded"
        }
        (
            -32000,
            "context deadline exceeded"
            | "rpc error: code = DeadlineExceeded desc = context deadline \
               exceeded",
        ) => true,
        (
            -32000,
            "rpc error: code = DeadlineExceeded desc = execution timeout"
            | "rpc error: code = Internal desc = execution timeout",
        ) => matches!(
            method,
            "debug_traceCall"
                | "debug_traceTransaction"
                | "debug_traceBlockByNumber"
                | "debug_traceBlockByHash"
        ),
        (-32000, message) => message
            .strip_prefix("execution aborted (timeout = ")
            .and_then(|m| m.strip_suffix(')'))
            .is_some_and(|d| crate::config::parse_duration(d).is_ok()),
        _ => false,
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn messages_are_read_strictly() {
        let ok = |text| Message::read(text).unwrap();
        assert_eq!(ok(r#"{"id":5}"#).id, Some(Id::Number(5)));
        assert_eq!(ok(r#"{"id":null}"#).id, Some(Id::Null));
        assert_eq!(ok(r#"{"method":"a"}"#).id, None);
        assert_eq!(ok(" null ").id, None);
        assert!(ok(r#"{"params":null}"#).params.is_none());
        for invalid in [
            r#"{"id":1.5}"#,
            r#"{"id":true}"#,
            r#"{"id":[1]}"#,
            r#"{"id":99999999999999999999}"#,
            r#"{"method":"a","method":"b"}"#,
            r#"{"Method":"a"}"#,
            r#"{"param\u017f":[]}"#,
            r#"{"method":5}"#,
            "5",
            r#""a""#,
        ] {
            let bad = Message::read(invalid).map(|_| ());
            assert_eq!(bad, Err(Bad::Message), "{invalid}");
        }
        for broken in ["", "{", r#"{"id":1.5,"#, "{} {}", "{'a':1}"] {
            assert_eq!(Message::read(broken).map(|_| ()), Err(Bad::Json));
        }
    }

    #[test]
    fn lists_keep_the_place_of_bad_members() {
        let Ok(Parsed::Many(list)) =
            Parsed::read(r#" [{"id":1}, 5, null, {"id":{}}, {"id":"a"}]"#)
        else {
            panic!("a list");
        };
        let ids: Vec<_> = list
            .iter()
            .map(|m| m.as_ref().map(|m| m.id.clone()))
            .collect();
        assert_eq!(ids[0], Some(Some(Id::Number(1))));
        assert_eq!(&ids[1..4], &[None, None, None]);
        assert_eq!(ids[4], Some(Some(Id::Text("a".into()))));
        assert!(matches!(Parsed::read("[1,"), Err(Bad::Json)));
    }

    #[test]
    fn deep_params_do_not_reach_the_rules() {
        let deep = format!(
            r#"{{"id":1,"params":{}{}}}"#,
            "[".repeat(5000),
            "]".repeat(5000)
        );
        let message = Message::read(&deep).unwrap();
        assert_eq!(Call::new(message).unwrap_err(), Some(Id::Null));
    }

    #[test]
    fn text_is_like_that_of_go() {
        let text = r#"{"error":{"code":3,"message":"a<b","data":"0x"},"id":7,"result":{"b": 1.0},"jsonrpc":"2.0"}"#;
        let message = Message::read(text).unwrap();
        assert_eq!(
            message.text(Some(&Id::Text("x".into()))),
            r#"{"jsonrpc":"2.0","id":"x","result":{"b": 1.0},"error":{"code":3,"message":"a\u003cb","data":"0x"}}"#
        );
        assert_eq!(
            Message::failure(INVALID, Value::Null).text(Some(&Id::Null)),
            r#"{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"Invalid Request"}}"#
        );
    }

    #[test]
    fn only_some_answers_are_wanted() {
        let policy = |errors, empty_result| CachePolicy {
            errors,
            empty_result,
            ..CachePolicy::default()
        };
        let wants = |text: &str, errors, empty| {
            wanted(&Message::read(text).unwrap(), &policy(errors, empty))
        };
        let error = |code: i64, message: &str| {
            let error = Message::failure((code, message), Value::Null);
            error.text(Some(&Id::Null))
        };
        use CachedErrors::*;
        assert!(wants(r#"{"result":1}"#, None, false));
        assert!(!wants(r#"{"result":null}"#, None, false));
        assert!(wants(r#"{"result":null}"#, None, true));
        assert!(!wants(&error(1, "x"), None, true));
        assert!(wants(&error(1, "x"), All, true));
        assert!(!wants(&error(1, "x"), All, false));
        assert!(wants(
            &error(3, "execution reverted: a"),
            Deterministic,
            false
        ));
        assert!(!wants(&error(3, "execution"), Deterministic, false));
        assert!(!wants(&error(-32000, "out of gas"), Deterministic, false));
        assert!(wants(&error(-32000, "out of gas"), NodeConfig, false));
    }

    #[test]
    fn timeouts_are_known_by_their_text() {
        let failed =
            |code, message: &str| Message::failure((code, message), Value::Null);
        let aborted = failed(-32000, "execution aborted (timeout = 5s)");
        assert!(execution_timed_out("eth_call", &aborted));
        let not = failed(-32000, "execution aborted (timeout = soon)");
        assert!(!execution_timed_out("eth_call", &not));
        let limit = failed(-32002, "request timed out");
        assert!(timed_out("a", &limit) && !execution_timed_out("a", &limit));
        let trace = failed(
            -32000,
            "rpc error: code = Internal desc = execution timeout",
        );
        assert!(execution_timed_out("debug_traceCall", &trace));
        assert!(!execution_timed_out("eth_call", &trace));
    }
}
