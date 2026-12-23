//! Protobuf messages by name. `nibiru_node_grpc::from_json` does the encoding.

use anyhow::{anyhow, Result};
use nibiru_node_grpc::POOL;
use prost::Message;
use prost_reflect::MessageDescriptor;
use prost_types::Any;

use crate::output::object;

pub fn descriptor(name: &str) -> Result<MessageDescriptor> {
    POOL.get_message_by_name(name).ok_or_else(|| anyhow!("unknown message type {name}"))
}

/// Encodes the JSON of a message whose full name is `name`.
pub fn from_json(name: &str, json: &str) -> Result<Vec<u8>> {
    nibiru_node_grpc::from_json(&descriptor(name)?, json).map_err(|e| anyhow!(e))
}

/// Encodes JSON with an `@type`, such as a public key.
pub fn any_from_json(json: &str) -> Result<Any> {
    Ok(Any::decode(&*from_json("google.protobuf.Any", json)?)?)
}

/// A message made of fields whose values are JSON. Unlike `any_from_json`, this
/// keeps the spaces in a contract message, as Go's commands do.
pub fn any(name: &str, fields: &[(&str, String)]) -> Result<Any> {
    Ok(Any { type_url: format!("/{name}"), value: from_json(name, &object(fields))? })
}

/// Reads 20 bytes of hex, with or without `0x`.
pub fn eth_address(text: &str) -> Result<[u8; 20]> {
    let digits = text.strip_prefix("0x").or_else(|| text.strip_prefix("0X")).unwrap_or(text);
    let mut address = [0; 20];
    hex::decode_to_slice(digits, &mut address).map_err(|_| {
        anyhow!("EIP55AddrError: input \"{text}\" is not an ERC55-compliant, 20 byte hex address")
    })?;
    Ok(address)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_contract_message_keeps_its_text() {
        let text = r#"{"b": "<&>",  "a": 1.0}"#;
        let message = any("cosmwasm.wasm.v1.MsgExecuteContract", &[("msg", text.into())]).unwrap();
        assert!(message.value.windows(text.len()).any(|w| w == text.as_bytes()));
    }
}
