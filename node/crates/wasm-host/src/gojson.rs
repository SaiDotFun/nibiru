//! Decodes JSON by the rules of Go's `encoding/json`, which decide what a
//! contract's answer means:
//!
//! - Object keys match a field in any letter case, and unknown keys are skipped.
//! - A repeated key adds to what the earlier one set. Objects merge, and other
//!   values are replaced.
//! - `null` leaves strings and numbers alone and clears lists and options.
//! - Bytes are padded base64 or a list of numbers.
//! - Invalid UTF-8 and unpaired surrogates in strings become U+FFFD.

use std::borrow::Cow;

use base64::alphabet::STANDARD;
use base64::engine::{DecodePaddingMode, GeneralPurpose, GeneralPurposeConfig};
use base64::Engine;
use serde::de::value::{Error, StrDeserializer};
use serde::de::{self, DeserializeOwned, DeserializeSeed, IgnoredAny, Visitor};
use serde::{forward_to_deserialize_any, Deserialize, Deserializer};

const MAX_DEPTH: usize = 10_000;
/// Go ignores the bits after the last whole byte.
const BASE64: GeneralPurpose = GeneralPurpose::new(
    &STANDARD,
    GeneralPurposeConfig::new()
        .with_decode_allow_trailing_bits(true)
        .with_decode_padding_mode(DecodePaddingMode::RequireCanonical),
);

/// Name under which [`Last`] asks for a value that Go decodes afresh.
const LAST: &str = "Last";
/// Name under which [`raw`] asks for a value's text.
const RAW: &str = "Raw";

/// Go's `json.Valid`.
pub(crate) fn is_valid(json: &[u8]) -> bool {
    let (mut depth, mut deepest, mut in_string, mut escaped) =
        (0, 0, false, false);
    for byte in json {
        match byte {
            _ if escaped => escaped = false,
            b'\\' if in_string => escaped = true,
            b'"' => in_string = !in_string,
            b'[' | b'{' if !in_string => {
                depth += 1;
                deepest = deepest.max(depth);
            }
            b']' | b'}' if !in_string => depth -= 1,
            _ => {}
        }
    }
    // serde_json skips values without recursion, so depth is safe here.
    deepest <= MAX_DEPTH
        && serde_json::from_str::<IgnoredAny>(&replace_invalid(json)).is_ok()
}

pub(crate) fn from_slice<T: DeserializeOwned>(json: &[u8]) -> Result<T, String> {
    if !is_valid(json) {
        return Err("invalid JSON".into());
    }
    let text = replace_invalid(json);
    T::deserialize(Json(vec![text.trim()])).map_err(|error| error.to_string())
}

/// Replaces each byte that is not UTF-8. Such a byte is only valid in a string.
fn replace_invalid(mut bytes: &[u8]) -> Cow<'_, str> {
    if let Ok(text) = std::str::from_utf8(bytes) {
        return text.into();
    }
    let mut out = String::new();
    while let Err(error) = std::str::from_utf8(bytes) {
        let (valid, rest) = bytes.split_at(error.valid_up_to());
        out.push_str(&String::from_utf8_lossy(valid));
        out.push('\u{FFFD}');
        bytes = &rest[1..];
    }
    out.push_str(&String::from_utf8_lossy(bytes));
    out.into()
}

/// The value or values given for one field, in order. All text is valid JSON
/// without surrounding space.
struct Json<'a>(Vec<&'a str>);

fn mismatch(value: &str, want: &str) -> Error {
    let start: String = value.chars().take(20).collect();
    de::Error::custom(format!("cannot read {start} as {want}"))
}

/// Length of the string at the start of `text`, with its quotes.
fn string_len(text: &str) -> usize {
    let bytes = text.as_bytes();
    let mut i = 1;
    while bytes[i] != b'"' {
        i += if bytes[i] == b'\\' { 2 } else { 1 };
    }
    i + 1
}

/// Splits the value at the start of `text` from the rest.
fn split_value(text: &str) -> (&str, &str) {
    let bytes = text.as_bytes();
    let (mut i, mut depth) = (0, 0);
    loop {
        match bytes[i] {
            b'"' => i += string_len(&text[i..]) - 1,
            b'[' | b'{' => depth += 1,
            b']' | b'}' => depth -= 1,
            _ => {}
        }
        i += 1;
        let ends = |b: &u8| b",]}: \t\r\n".contains(b);
        if depth == 0
            && (b"\"[{".contains(&bytes[0]) || bytes.get(i).is_none_or(ends))
        {
            return text.split_at(i);
        }
    }
}

/// The values of a list, or the keys and values of an object in turn.
fn parts(container: &str) -> impl Iterator<Item = &str> {
    let mut rest = &container[1..container.len() - 1];
    std::iter::from_fn(move || {
        rest = rest.trim_start_matches([' ', '\t', '\r', '\n', ',', ':']);
        if rest.is_empty() {
            return None;
        }
        let (value, tail) = split_value(rest);
        rest = tail;
        Some(value)
    })
}

fn unquote(quoted: &str) -> String {
    let mut out = String::new();
    let mut chars = quoted[1..quoted.len() - 1].chars();
    let code = |rest: &str| -> Option<u32> {
        u32::from_str_radix(rest.strip_prefix("\\u")?.get(..4)?, 16).ok()
    };
    while let Some(c) = chars.next() {
        if c != '\\' {
            out.push(c);
            continue;
        }
        let escape = chars.next().unwrap_or('\\');
        out.push(match escape {
            'b' => '\u{8}',
            'f' => '\u{c}',
            'n' => '\n',
            'r' => '\r',
            't' => '\t',
            'u' => {
                let digits: String = chars.by_ref().take(4).collect();
                let first = u32::from_str_radix(&digits, 16).unwrap_or(0xFFFD);
                let low = code(chars.as_str())
                    .filter(|l| (0xDC00..0xE000).contains(l));
                match (first, low) {
                    (0xD800..0xDC00, Some(low)) => {
                        chars.by_ref().take(6).for_each(drop);
                        let pair =
                            0x10000 + ((first - 0xD800) << 10) + (low - 0xDC00);
                        char::from_u32(pair)
                    }
                    _ => char::from_u32(first),
                }
                .unwrap_or('\u{FFFD}')
            }
            other => other,
        });
    }
    out
}

/// Go's folding for a key that may match an ASCII field name.
fn fold(key: &str) -> String {
    key.chars()
        .map(|c| match c {
            'ſ' => 's',
            '\u{212A}' => 'k', // Kelvin sign
            c => c.to_ascii_lowercase(),
        })
        .collect()
}

impl<'a> Json<'a> {
    /// The values after the last `null`.
    fn after_null(self) -> Vec<&'a str> {
        let start = self
            .0
            .iter()
            .rposition(|v| *v == "null")
            .map_or(0, |i| i + 1);
        self.0[start..].to_vec()
    }

    /// The last value that is not `null`. Every value must pass `is`.
    fn last(
        &self,
        want: &str,
        is: impl Fn(&str) -> bool,
    ) -> Result<Option<&'a str>, Error> {
        let mut last = None;
        for value in self.0.iter().filter(|v| **v != "null") {
            if !is(value) {
                return Err(mismatch(value, want));
            }
            last = Some(*value);
        }
        Ok(last)
    }

    fn string(&self) -> Result<String, Error> {
        let last = self.last("a string", |v| v.starts_with('"'))?;
        Ok(last.map(unquote).unwrap_or_default())
    }

    fn number<T: std::str::FromStr + Default>(&self) -> Result<T, Error> {
        let last = self.last("a whole number", |v| v.parse::<T>().is_ok())?;
        Ok(last.and_then(|v| v.parse().ok()).unwrap_or_default())
    }
}

fn read_bytes(value: &str) -> Result<Vec<u8>, Error> {
    if value.starts_with('[') {
        return parts(value)
            .map(|item| Json(vec![item]).number::<u8>())
            .collect();
    }
    if !value.starts_with('"') {
        return Err(mismatch(value, "bytes"));
    }
    let text = unquote(value).replace(['\r', '\n'], "");
    BASE64.decode(text).map_err(de::Error::custom)
}

impl<'de> Deserializer<'de> for Json<'de> {
    type Error = Error;

    fn deserialize_any<V: Visitor<'de>>(self, _: V) -> Result<V::Value, Error> {
        Err(de::Error::custom("unsupported type"))
    }

    fn deserialize_option<V: Visitor<'de>>(
        self,
        visitor: V,
    ) -> Result<V::Value, Error> {
        let values = self.after_null();
        if values.is_empty() {
            visitor.visit_none()
        } else {
            visitor.visit_some(Json(values))
        }
    }

    fn deserialize_struct<V: Visitor<'de>>(
        self,
        _: &'static str,
        fields: &'static [&'static str],
        visitor: V,
    ) -> Result<V::Value, Error> {
        let mut found: Vec<(&'static str, Json)> = vec![];
        for object in self.0.into_iter().filter(|v| *v != "null") {
            if !object.starts_with('{') {
                return Err(mismatch(object, "an object"));
            }
            let mut parts = parts(object);
            while let (Some(key), Some(value)) = (parts.next(), parts.next()) {
                let key = unquote(key);
                let folded = fold(&key);
                let field = fields
                    .iter()
                    .find(|f| **f == key)
                    .or_else(|| fields.iter().find(|f| **f == folded));
                let Some(field) = field else { continue };
                match found.iter_mut().find(|(name, _)| name == field) {
                    Some((_, values)) => values.0.push(value),
                    None => found.push((field, Json(vec![value]))),
                }
            }
        }
        visitor.visit_map(Fields {
            left: found.into_iter(),
            value: None,
        })
    }

    /// Go decodes into the elements an earlier list left behind, so elements
    /// at the same position merge. The last list decides the length.
    fn deserialize_seq<V: Visitor<'de>>(
        self,
        visitor: V,
    ) -> Result<V::Value, Error> {
        let mut elements: Vec<Vec<&str>> = vec![];
        let mut len = 0;
        for list in self.after_null() {
            if !list.starts_with('[') {
                return Err(mismatch(list, "a list"));
            }
            len = 0;
            for item in parts(list) {
                match elements.get_mut(len) {
                    Some(earlier) => earlier.push(item),
                    None => elements.push(vec![item]),
                }
                len += 1;
            }
            if len == 0 {
                elements.clear();
            }
        }
        elements.truncate(len);
        visitor.visit_seq(Elements(elements.into_iter()))
    }

    fn deserialize_str<V: Visitor<'de>>(
        self,
        visitor: V,
    ) -> Result<V::Value, Error> {
        visitor.visit_string(self.string()?)
    }

    fn deserialize_string<V: Visitor<'de>>(
        self,
        visitor: V,
    ) -> Result<V::Value, Error> {
        self.deserialize_str(visitor)
    }

    fn deserialize_byte_buf<V: Visitor<'de>>(
        self,
        visitor: V,
    ) -> Result<V::Value, Error> {
        let mut bytes = vec![];
        for value in self.after_null() {
            bytes = read_bytes(value)?;
        }
        visitor.visit_byte_buf(bytes)
    }

    fn deserialize_u64<V: Visitor<'de>>(
        self,
        visitor: V,
    ) -> Result<V::Value, Error> {
        visitor.visit_u64(self.number()?)
    }

    fn deserialize_u32<V: Visitor<'de>>(
        self,
        visitor: V,
    ) -> Result<V::Value, Error> {
        visitor.visit_u32(self.number()?)
    }

    fn deserialize_bool<V: Visitor<'de>>(
        self,
        visitor: V,
    ) -> Result<V::Value, Error> {
        let last =
            self.last("true or false", |v| v == "true" || v == "false")?;
        visitor.visit_bool(last == Some("true"))
    }

    /// Go's enums are strings with a decoder of their own, which runs for
    /// every value and refuses `null`.
    fn deserialize_enum<V: Visitor<'de>>(
        self,
        _: &'static str,
        names: &'static [&'static str],
        visitor: V,
    ) -> Result<V::Value, Error> {
        let mut last = String::new();
        for value in self.0 {
            last = Json(vec![value]).string()?;
            if !names.contains(&last.as_str()) {
                return Err(mismatch(value, "one of the names"));
            }
        }
        visitor.visit_enum(StrDeserializer::new(&last))
    }

    fn deserialize_newtype_struct<V: Visitor<'de>>(
        self,
        name: &'static str,
        visitor: V,
    ) -> Result<V::Value, Error> {
        match name {
            RAW => visitor.visit_str(self.0.last().unwrap_or(&"")),
            LAST => {
                // These decoders return early on exactly `[]` and `null`, and
                // leave the earlier value.
                let kept = self.0.iter().rfind(|v| !["[]", "null"].contains(v));
                visitor.visit_newtype_struct(Json(
                    kept.copied().into_iter().collect(),
                ))
            }
            _ => visitor.visit_newtype_struct(self),
        }
    }

    forward_to_deserialize_any! {
        i8 i16 i32 i64 i128 u8 u16 u128 f32 f64 char bytes unit unit_struct
        tuple tuple_struct map identifier ignored_any
    }
}

struct Fields<'a> {
    left: std::vec::IntoIter<(&'static str, Json<'a>)>,
    value: Option<Json<'a>>,
}

impl<'de> de::MapAccess<'de> for Fields<'de> {
    type Error = Error;

    fn next_key_seed<K: DeserializeSeed<'de>>(
        &mut self,
        seed: K,
    ) -> Result<Option<K::Value>, Error> {
        let Some((name, value)) = self.left.next() else {
            return Ok(None);
        };
        self.value = Some(value);
        seed.deserialize(StrDeserializer::new(name)).map(Some)
    }

    fn next_value_seed<V: DeserializeSeed<'de>>(
        &mut self,
        seed: V,
    ) -> Result<V::Value, Error> {
        seed.deserialize(self.value.take().unwrap_or(Json(vec![])))
    }
}

struct Elements<'a>(std::vec::IntoIter<Vec<&'a str>>);

impl<'de> de::SeqAccess<'de> for Elements<'de> {
    type Error = Error;

    fn next_element_seed<T: DeserializeSeed<'de>>(
        &mut self,
        seed: T,
    ) -> Result<Option<T::Value>, Error> {
        self.0
            .next()
            .map(|values| seed.deserialize(Json(values)))
            .transpose()
    }
}

/// Go's `[]byte`.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Bytes(pub Vec<u8>);

impl<'de> Deserialize<'de> for Bytes {
    fn deserialize<D: Deserializer<'de>>(d: D) -> Result<Self, D::Error> {
        struct Visit;
        impl Visitor<'_> for Visit {
            type Value = Bytes;
            fn expecting(
                &self,
                f: &mut std::fmt::Formatter,
            ) -> std::fmt::Result {
                f.write_str("bytes")
            }
            fn visit_byte_buf<E>(self, bytes: Vec<u8>) -> Result<Bytes, E> {
                Ok(Bytes(bytes))
            }
        }
        d.deserialize_byte_buf(Visit)
    }
}

/// A list whose Go type has its own decoder, so repeated keys do not merge.
pub(crate) fn last<'de, D: Deserializer<'de>, T: Deserialize<'de>>(
    d: D,
) -> Result<Vec<T>, D::Error> {
    struct Visit<T>(std::marker::PhantomData<T>);
    impl<'de, T: Deserialize<'de>> Visitor<'de> for Visit<T> {
        type Value = Vec<T>;
        fn expecting(&self, f: &mut std::fmt::Formatter) -> std::fmt::Result {
            f.write_str("a list")
        }
        fn visit_newtype_struct<D: Deserializer<'de>>(
            self,
            d: D,
        ) -> Result<Vec<T>, D::Error> {
            Vec::deserialize(d)
        }
    }
    d.deserialize_newtype_struct(LAST, Visit(std::marker::PhantomData))
}

/// Go's `json.RawMessage`: the text of a value, where even `null` counts.
pub(crate) fn raw<'de, D: Deserializer<'de>>(
    d: D,
) -> Result<Option<String>, D::Error> {
    struct Visit;
    impl Visitor<'_> for Visit {
        type Value = Option<String>;
        fn expecting(&self, f: &mut std::fmt::Formatter) -> std::fmt::Result {
            f.write_str("a value")
        }
        fn visit_str<E>(self, text: &str) -> Result<Option<String>, E> {
            Ok(Some(text.into()))
        }
    }
    d.deserialize_newtype_struct(RAW, Visit)
}
