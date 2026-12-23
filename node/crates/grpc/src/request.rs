//! Builds an encoded request from a REST path, its query and its body, by the
//! rules of Go's grpc-gateway.

use base64::prelude::{Engine, BASE64_STANDARD, BASE64_URL_SAFE};
use prost::Message;
use prost_reflect::{
    DynamicMessage, FieldDescriptor, Kind, MessageDescriptor, ReflectMessage, Value,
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
        set(&mut request, &[name], &[value.clone()])
            .map_err(|e| format!("type mismatch, parameter: {name}, error: {e}"))?;
    }
    let mut query: Vec<(String, Vec<String>)> = form_urlencoded::parse(query.as_bytes())
        .fold(Vec::new(), |mut all, (key, value)| {
            match all.iter_mut().find(|(k, _)| *k == key) {
                Some((_, values)) => values.push(value.into()),
                None => all.push((key.into(), vec![value.into()])),
            }
            all
        });
    query.retain(|(key, _)| !path.iter().any(|(name, _)| key.split('.').next() == Some(name)));
    for (key, values) in &query {
        set(&mut request, &key.split('.').collect::<Vec<_>>(), values)?;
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

/// Go ignores a name that the request does not have.
fn set(message: &mut DynamicMessage, path: &[&str], values: &[String]) -> Result<()> {
    let [name, rest @ ..] = path else { return Ok(()) };
    let descriptor = message.descriptor();
    let field = descriptor
        .get_field_by_name(name)
        .or_else(|| descriptor.get_field_by_json_name(name));
    let Some(field) = field else { return Ok(()) };
    if let (Kind::Message(_), false) = (field.kind(), field.is_list()) {
        let inner = message.get_field_mut(&field).as_message_mut();
        return match rest {
            [] => Err(format!("{name} is not a single value")),
            _ => set(inner.expect("a message field"), rest, values),
        };
    }
    if let [nested, ..] = rest {
        return Err(format!("unexpected nested field {nested} in {name}"));
    }
    let value = if field.is_list() {
        Value::List(values.iter().map(|v| parse(&field, v)).collect::<Result<_>>()?)
    } else {
        parse(&field, values.first().map_or("", String::as_str))?
    };
    message.set_field(&field, value);
    Ok(())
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
                .map_err(|e| format!("illegal base64 data: {e}"))?;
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
            Value::EnumNumber(number.ok_or_else(|| format!("{text} is not a valid {}", names.name()))?)
        }
        Kind::Float | Kind::Double | Kind::Message(_) => {
            return Err(format!("{} cannot be set in a query", field.name()));
        }
    })
}
