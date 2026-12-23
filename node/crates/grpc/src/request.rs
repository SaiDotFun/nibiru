//! Builds an encoded request from a REST path, its query and its body, by the
//! rules of Go's grpc-gateway.

use std::collections::BTreeMap;

use base64::prelude::{Engine, BASE64_STANDARD, BASE64_URL_SAFE};
use prost::Message;
use prost_reflect::{
    DynamicMessage, FieldDescriptor, FileDescriptor, Kind, MessageDescriptor, ReflectMessage, Value,
};

type Result<T> = std::result::Result<T, String>;

/// `path` holds the fields bound by the route. The query cannot change them.
pub fn from_query(
    message: MessageDescriptor,
    path: &[(&str, String)],
    query: &str,
) -> Result<Vec<u8>> {
    let mut request = DynamicMessage::new(message);
    for (name, value) in path {
        set(&mut request, &[name], 0, &[value.clone()])
            .map_err(|e| format!("type mismatch, parameter: {name}, error: {e}"))?;
    }
    let mut fields = BTreeMap::<String, Vec<String>>::new();
    for (key, value) in form_urlencoded::parse(query.as_bytes()) {
        let first = key.split('.').next();
        if !path.iter().any(|(name, _)| first == Some(name)) {
            fields.entry(key.into()).or_default().push(value.into());
        }
    }
    for (key, values) in &fields {
        set(&mut request, &key.split('.').collect::<Vec<_>>(), 0, values)?;
    }
    Ok(request.encode_to_vec())
}

pub fn from_body(message: MessageDescriptor, body: &[u8]) -> Result<Vec<u8>> {
    // Go reads an empty body as an empty request.
    if body.is_empty() {
        return Ok(Vec::new());
    }
    let mut json = serde_json::Deserializer::from_slice(body);
    DynamicMessage::deserialize(message, &mut json)
        .map(|m| m.encode_to_vec())
        .map_err(|e| e.to_string())
}

/// Sets the field at `path`, of which `message` holds the part from `at` on. Go
/// ignores a name that the request does not have.
fn set(
    message: &mut DynamicMessage,
    path: &[&str],
    at: usize,
    values: &[String],
) -> Result<()> {
    let (name, rest) = (path[at], &path[at + 1..]);
    let descriptor = message.descriptor();
    let field = descriptor
        .get_field_by_name(name)
        .or_else(|| descriptor.get_field_by_json_name(name));
    let Some(field) = field else { return Ok(()) };
    if let (Kind::Message(inner), false) = (field.kind(), field.is_list()) {
        return match rest {
            [] => {
                let go_type = go_name(&inner.parent_file(), inner.name());
                Err(format!("field type *{go_type} is not supported in query parameters"))
            }
            _ => {
                let value = message.get_field_mut(&field).as_message_mut();
                set(value.expect("a message field"), path, at + 1, values)
            }
        };
    }
    if let [nested, ..] = rest {
        let parent = path[..=at].join(".");
        return Err(format!("unexpected nested field {nested} in {parent}"));
    }
    let value = if field.is_list() {
        Value::List(values.iter().map(|v| parse(&field, v)).collect::<Result<_>>()?)
    } else {
        parse(&field, values.first().map_or("", String::as_str))?
    };
    message.set_field(&field, value);
    Ok(())
}

/// The type's name in Go's error messages, such as `query.PageRequest`.
fn go_name(file: &FileDescriptor, name: &str) -> String {
    let options = file.file_descriptor_proto().options.as_ref();
    let package = options.and_then(|o| o.go_package.as_deref()).unwrap_or_default();
    format!("{}.{name}", package.rsplit(['/', ';']).next().unwrap_or_default())
}

/// Go names the first bad character, or the start of an incomplete last group.
/// shortcut: the position of a wrong `=` can differ, compare more with Go if a
/// client reads it.
fn base64_error(text: &str) -> String {
    let good = |b: u8| b.is_ascii_alphanumeric() || matches!(b, b'-' | b'_' | b'=');
    let at = text.bytes().position(|b| !good(b)).unwrap_or(text.len() / 4 * 4);
    format!("illegal base64 data at input byte {at}")
}

fn parse(field: &FieldDescriptor, text: &str) -> Result<Value> {
    fn number<T: std::str::FromStr>(go: &str, text: &str) -> Result<T> {
        text.parse()
            .map_err(|_| format!("strconv.{go}: parsing {text:?}: invalid syntax"))
    }
    Ok(match field.kind() {
        Kind::String => Value::String(text.into()),
        Kind::Bytes => {
            let bytes = BASE64_STANDARD
                .decode(text)
                .or_else(|_| BASE64_URL_SAFE.decode(text))
                .map_err(|_| base64_error(text))?;
            Value::Bytes(bytes.into())
        }
        Kind::Bool => match text {
            "1" | "t" | "T" | "true" | "TRUE" | "True" => Value::Bool(true),
            "0" | "f" | "F" | "false" | "FALSE" | "False" => Value::Bool(false),
            _ => return Err(format!("strconv.ParseBool: parsing {text:?}: invalid syntax")),
        },
        Kind::Int32 | Kind::Sint32 | Kind::Sfixed32 => Value::I32(number("ParseInt", text)?),
        Kind::Int64 | Kind::Sint64 | Kind::Sfixed64 => Value::I64(number("ParseInt", text)?),
        Kind::Uint32 | Kind::Fixed32 => Value::U32(number("ParseUint", text)?),
        Kind::Uint64 | Kind::Fixed64 => Value::U64(number("ParseUint", text)?),
        Kind::Enum(names) => {
            let known = names.get_value_by_name(text).map(|v| v.number());
            let number = known.or_else(|| text.parse().ok().filter(|n| names.get_value(*n).is_some()));
            Value::EnumNumber(number.ok_or_else(|| {
                let go_type = go_name(&names.parent_file(), names.name());
                format!("{text} is not a valid {go_type}")
            })?)
        }
        Kind::Float | Kind::Double | Kind::Message(_) => {
            return Err(format!("{} cannot be set in a query", field.name()));
        }
    })
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::methods::POOL;

    #[test]
    fn a_long_query_is_read_in_time() {
        let name = "cosmos.bank.v1beta1.QueryAllBalancesRequest";
        let message = POOL.get_message_by_name(name).unwrap();
        let mut query: String = (0..150_000).map(|n| format!("{n}&")).collect();
        query += "pagination.limit=3&address=other";
        let path = [("address", "a".to_owned())];
        let start = std::time::Instant::now();
        let request = from_query(message, &path, &query).unwrap();
        assert_eq!(request, b"\x0a\x01a\x12\x02\x18\x03");
        // Comparing each key with all others takes minutes.
        assert!(start.elapsed().as_secs() < 10);
    }
}
