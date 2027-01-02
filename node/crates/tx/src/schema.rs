//! The message types a Nibiru transaction can hold. `schema.json` is written
//! from the running Go app by `testdata/gen`, so it lists exactly the types
//! that app registers.

use std::collections::{BTreeMap, BTreeSet};
use std::sync::OnceLock;

use serde::Deserialize;

#[derive(Clone, Copy, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "lowercase")]
pub(crate) enum Kind {
    Double,
    Float,
    Int64,
    Uint64,
    Int32,
    Fixed64,
    Fixed32,
    Bool,
    String,
    Group,
    Message,
    Bytes,
    Uint32,
    Enum,
    Sfixed32,
    Sfixed64,
    Sint32,
    Sint64,
}

impl Kind {
    /// The wire type of a single value.
    pub fn wire(self) -> u8 {
        use crate::wire::*;
        match self {
            Self::Fixed64 | Self::Sfixed64 | Self::Double => FIXED64,
            Self::Fixed32 | Self::Sfixed32 | Self::Float => FIXED32,
            Self::String | Self::Bytes | Self::Message => BYTES,
            Self::Group => START_GROUP,
            _ => VARINT,
        }
    }
}

/// Go types with their own binary or JSON encoding.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "lowercase")]
pub(crate) enum Custom {
    Int,
    Dec,
    Time,
    Duration,
    Eip55,
    Pair,
    Raw,
    Access,
    P256,
    Coins,
    Hex,
    /// Has a Go JSON encoder that this crate does not write.
    Other,
}

#[derive(Debug, Deserialize)]
pub(crate) struct Field {
    #[serde(rename = "n")]
    pub num: u32,
    #[serde(rename = "t")]
    pub kind: Kind,
    #[serde(rename = "m", default)]
    pub message: String,
    #[serde(rename = "r", default)]
    pub repeated: bool,
    #[serde(rename = "p", default)]
    pub pointer: bool,
    /// Fields with the same nonzero group replace each other.
    #[serde(rename = "x", default)]
    pub oneof: u32,
    /// Go name of the oneof, which is also its amino JSON name.
    #[serde(rename = "g", default)]
    pub group: String,
    #[serde(rename = "c", default)]
    pub custom: Option<Custom>,
    #[serde(rename = "j")]
    pub name: String,
    #[serde(rename = "o", default)]
    pub omit_empty: bool,
    /// An `Any` that Go leaves packed.
    #[serde(rename = "u", default)]
    pub packed: bool,
}

#[derive(Debug, Deserialize)]
pub(crate) struct AnyPath {
    pub path: Vec<u32>,
    pub iface: String,
}

#[derive(Debug, Deserialize)]
pub(crate) struct Signer {
    pub path: Vec<u32>,
    #[serde(default)]
    pub validator: bool,
    #[serde(default)]
    pub panics: bool,
}

#[derive(Debug, Deserialize)]
pub(crate) struct MessageType {
    #[serde(skip)]
    pub name: String,
    pub fields: Vec<Field>,
    #[serde(default)]
    pub anys: Vec<AnyPath>,
    #[serde(default)]
    pub signers: Vec<Signer>,
    /// Amino names for `GetSignBytes`, "proto" for protobuf JSON, or empty
    /// when the message has no amino sign bytes.
    #[serde(default)]
    pub codec: String,
}

impl MessageType {
    pub fn field(&self, num: u32) -> Option<&Field> {
        self.fields.iter().find(|f| f.num == num)
    }
}

#[derive(Deserialize)]
pub(crate) struct Schema {
    pub interfaces: BTreeMap<String, BTreeSet<String>>,
    pub codecs: BTreeMap<String, BTreeMap<String, String>>,
    messages: BTreeMap<String, MessageType>,
}

pub(crate) fn schema() -> &'static Schema {
    static SCHEMA: OnceLock<Schema> = OnceLock::new();
    SCHEMA.get_or_init(|| {
        let mut s: Schema = serde_json::from_str(include_str!("schema.json"))
            .expect("schema.json is valid");
        for (name, ty) in &mut s.messages {
            ty.name.clone_from(name);
        }
        s
    })
}

impl Schema {
    pub fn find(&self, name: &str) -> Option<&MessageType> {
        self.messages.get(name)
    }

    /// Panics on a name missing from the schema, which only code can cause.
    pub fn message(&self, name: &str) -> &MessageType {
        self.find(name)
            .unwrap_or_else(|| panic!("no schema for {name}"))
    }

    /// Finds the type behind an `Any` URL, whatever interface it implements.
    pub fn resolve(&self, url: &str) -> Option<&MessageType> {
        let known = self.interfaces.values().any(|urls| urls.contains(url));
        known.then(|| self.message(&url[1..]))
    }
}
