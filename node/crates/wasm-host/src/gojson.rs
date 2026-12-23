//! Decodes JSON by the rules of Go's `encoding/json`, which decide what a
//! contract's answer means:
//!
//! - Object keys match a field in any letter case, and unknown keys are skipped.
//! - A repeated key decodes into the value that the earlier one left, so
//!   objects and list elements merge. A wrong type anywhere is an error, even if
//!   a later key would replace the value.
//! - `null` leaves strings and numbers alone and clears lists and options.
//! - Bytes are padded base64 or a list of numbers.
//! - Invalid UTF-8 and unpaired surrogates in strings become U+FFFD.
//!
//! Errors have Go's text, which contracts can read. It names the Go type and the
//! path to the value, with keys as the sender spelled them.

use std::borrow::Cow;

use base64::alphabet::STANDARD;
use base64::engine::{DecodePaddingMode, GeneralPurpose, GeneralPurposeConfig};
use base64::Engine;
use serde::de::IgnoredAny;

const MAX_DEPTH: usize = 10_000;
/// Go ignores the bits after the last whole byte.
const BASE64: GeneralPurpose = GeneralPurpose::new(
    &STANDARD,
    GeneralPurposeConfig::new()
        .with_decode_allow_trailing_bits(true)
        .with_decode_padding_mode(DecodePaddingMode::RequireCanonical),
);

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
            b']' | b'}' if !in_string => match depth {
                0 => return false,
                _ => depth -= 1,
            },
            _ => {}
        }
    }
    // serde_json skips values without recursion, so depth is safe here.
    deepest <= MAX_DEPTH
        && serde_json::from_str::<IgnoredAny>(&replace_invalid(json)).is_ok()
}

pub(crate) fn from_slice<T: Decode>(json: &[u8]) -> Result<T, String> {
    if !is_valid(json) {
        return Err("invalid JSON".into());
    }
    decode_root(replace_invalid(json).trim())
}

/// Go's `json.Unmarshal` of valid JSON, where the paths in errors begin.
pub(crate) fn decode_root<T: Decode>(json: &str) -> Result<T, String> {
    let mut value = T::default();
    value.decode(json).map_err(|e| e.text(&T::go_type()))?;
    Ok(value)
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

/// A type that reads JSON into the value it already has.
pub(crate) trait Decode: Default {
    /// `json` is one valid value without surrounding space.
    fn decode(&mut self, json: &str) -> Result<(), DecodeError>;

    /// The name of the Go type.
    fn go_type() -> String;
}

#[derive(Debug)]
pub(crate) enum DecodeError {
    /// Go's `UnmarshalTypeError`.
    Type {
        value: String,
        /// Keys and indexes, the innermost first.
        path: Vec<String>,
        go_type: String,
        cause: Option<String>,
    },
    /// The error of a Go type with a decoder of its own, which Go leaves as is.
    Custom(String),
}

impl DecodeError {
    fn new<T: Decode>(json: &str) -> Self {
        let value = match json.as_bytes()[0] {
            b'"' => "string",
            b'[' => "array",
            b'{' => "object",
            b't' | b'f' => "bool",
            _ => "number",
        };
        Self::Type {
            value: value.into(),
            path: vec![],
            go_type: T::go_type(),
            cause: None,
        }
    }

    /// Adds the key or index under which the value was found.
    fn at(mut self, token: String) -> Self {
        if let Self::Type { path, .. } = &mut self {
            path.push(token);
        }
        self
    }

    fn text(self, root: &str) -> String {
        let (value, path, go_type, cause) = match self {
            Self::Custom(text) => return text,
            Self::Type {
                value,
                path,
                go_type,
                cause,
            } => (value, path, go_type, cause),
        };
        let place = match path.first() {
            None => "Go value".into(),
            Some(last) => {
                let is_index = last.bytes().all(|b| b.is_ascii_digit());
                let kind = if is_index { "" } else { "Go struct field " };
                // A list has no name in Go.
                let root = match root.strip_prefix("[]") {
                    Some(_) => "",
                    None => root.rsplit('.').next().unwrap_or_default(),
                };
                let path: Vec<_> = path.into_iter().rev().collect();
                format!("{kind}{root}.{}", path.join("."))
            }
        };
        let cause = cause.map(|cause| format!(": {cause}")).unwrap_or_default();
        format!(
            "json: cannot unmarshal {value} into {place} of type {go_type}{cause}"
        )
    }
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

/// The fields of an object, for the `Decode` impls that [`object`] writes.
/// `null` has none.
pub(crate) fn decode_fields<T: Decode>(
    json: &str,
    names: &[&str],
    mut decode: impl FnMut(usize, &str) -> Result<(), DecodeError>,
) -> Result<(), DecodeError> {
    if json == "null" {
        return Ok(());
    }
    if !json.starts_with('{') {
        return Err(DecodeError::new::<T>(json));
    }
    let mut parts = parts(json);
    while let (Some(key), Some(value)) = (parts.next(), parts.next()) {
        let key = unquote(key);
        let folded = fold(&key);
        let field = names
            .iter()
            .position(|name| *name == key)
            .or_else(|| names.iter().position(|name| *name == folded));
        if let Some(field) = field {
            decode(field, value).map_err(|e| e.at(key))?;
        }
    }
    Ok(())
}

/// Declares structs that decode from objects. A field's JSON name is its own
/// unless `as` gives another, and a struct's name is that of its Go type in
/// package `wvm` unless `=` gives another type.
macro_rules! object {
    ($(
        $(#[$meta:meta])*
        $name:ident $(= $go:literal)? {
            $($(#[$note:meta])* $field:ident $(as $json:literal)?: $type:ty,)*
        }
    )*) => {$(
        $(#[$meta])*
        #[derive(Default)]
        pub struct $name {
            $($(#[$note])* pub $field: $type,)*
        }

        impl crate::gojson::Decode for $name {
            #[allow(unused_assignments, unused_mut, unused_variables)]
            fn decode(
                &mut self,
                json: &str,
            ) -> Result<(), crate::gojson::DecodeError> {
                let names: &[&str] = &[
                    $(crate::gojson::object!(@name $field $($json)?),)*
                ];
                crate::gojson::decode_fields::<Self>(json, names, |field, value| {
                    let mut index = 0;
                    $(
                        if field == index {
                            return crate::gojson::Decode::decode(
                                &mut self.$field,
                                value,
                            );
                        }
                        index += 1;
                    )*
                    Ok(())
                })
            }

            fn go_type() -> String {
                crate::gojson::object!(@type $name $($go)?).into()
            }
        }
    )*};
    (@type $name:ident) => { concat!("wvm.", stringify!($name)) };
    (@type $name:ident $go:literal) => { $go };
    (@name $field:ident) => { stringify!($field) };
    (@name $field:ident $json:literal) => { $json };
}
pub(crate) use object;

impl Decode for String {
    fn decode(&mut self, json: &str) -> Result<(), DecodeError> {
        match json.as_bytes()[0] {
            b'"' => *self = unquote(json),
            _ if json == "null" => {}
            _ => return Err(DecodeError::new::<Self>(json)),
        }
        Ok(())
    }

    fn go_type() -> String {
        "string".into()
    }
}

macro_rules! literal {
    ($($type:ty, $go:literal;)*) => {$(
        impl Decode for $type {
            fn decode(&mut self, json: &str) -> Result<(), DecodeError> {
                if json == "null" {
                    return Ok(());
                }
                *self = json.parse().map_err(|_| {
                    let mut error = DecodeError::new::<Self>(json);
                    if let DecodeError::Type { value, .. } = &mut error {
                        // Go shows a number that a number cannot hold.
                        if value == "number" && $go != "bool" {
                            *value = format!("number {json}");
                        }
                    }
                    error
                })?;
                Ok(())
            }

            fn go_type() -> String {
                $go.into()
            }
        }
    )*};
}
literal! { u8, "uint8"; u32, "uint32"; u64, "uint64"; bool, "bool"; }

/// A `uint64` that Go reads from a string only, tagged `json:",string"`.
#[derive(Default)]
pub struct QuotedU64(pub u64);

impl Decode for QuotedU64 {
    fn decode(&mut self, json: &str) -> Result<(), DecodeError> {
        if json == "null" {
            return Ok(());
        }
        let mut error = DecodeError::new::<Self>(json);
        if !json.starts_with('"') {
            return Err(error);
        }
        let text = unquote(json);
        let digits = text.bytes().all(|b| b.is_ascii_digit());
        match text.parse() {
            Ok(number) if digits => self.0 = number,
            _ if text == "null" => {}
            _ => {
                if let DecodeError::Type { value, .. } = &mut error {
                    *value = format!("number {text}");
                }
                return Err(error);
            }
        }
        Ok(())
    }

    fn go_type() -> String {
        u64::go_type()
    }
}

impl<T: Decode> Decode for Option<T> {
    fn decode(&mut self, json: &str) -> Result<(), DecodeError> {
        if json == "null" {
            *self = None;
            return Ok(());
        }
        self.get_or_insert_default().decode(json)
    }

    fn go_type() -> String {
        T::go_type()
    }
}

impl<T: Decode> Decode for Vec<T> {
    fn decode(&mut self, json: &str) -> Result<(), DecodeError> {
        if json == "null" {
            self.clear();
            return Ok(());
        }
        if !json.starts_with('[') {
            return Err(DecodeError::new::<Self>(json));
        }
        let mut len = 0;
        for item in parts(json) {
            if len == self.len() {
                self.push(T::default());
            }
            self[len].decode(item).map_err(|e| e.at(len.to_string()))?;
            len += 1;
        }
        self.truncate(len);
        Ok(())
    }

    fn go_type() -> String {
        format!("[]{}", T::go_type())
    }
}

/// Go's `[]byte`.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Bytes(pub Vec<u8>);

impl Decode for Bytes {
    fn decode(&mut self, json: &str) -> Result<(), DecodeError> {
        if !json.starts_with('"') {
            return self.0.decode(json);
        }
        let text = unquote(json);
        self.0 =
            BASE64.decode(text.replace(['\r', '\n'], "")).map_err(|_| {
                let mut error = DecodeError::new::<Self>(json);
                if let DecodeError::Type { cause, .. } = &mut error {
                    let offset = base64_error(text.as_bytes());
                    *cause = Some(format!(
                        "illegal base64 data at input byte {offset}"
                    ));
                }
                error
            })?;
        Ok(())
    }

    fn go_type() -> String {
        Vec::<u8>::go_type()
    }
}

/// Where Go's `base64.StdEncoding` stops reading bad text.
fn base64_error(text: &[u8]) -> usize {
    let skip_lines = |mut i: usize| {
        while matches!(text.get(i), Some(b'\r' | b'\n')) {
            i += 1;
        }
        i
    };
    let (mut i, mut digits) = (0, 0);
    loop {
        let Some(byte) = text.get(i) else {
            return i - digits;
        };
        i += 1;
        match byte {
            b'A'..=b'Z' | b'a'..=b'z' | b'0'..=b'9' | b'+' | b'/' => {
                digits = (digits + 1) % 4;
            }
            b'\r' | b'\n' => {}
            b'=' if digits == 2 => {
                i = skip_lines(i);
                return match text.get(i) {
                    None => i,
                    Some(b'=') => skip_lines(i + 1),
                    Some(_) => i - 1,
                };
            }
            b'=' if digits == 3 => return skip_lines(i),
            _ => return i - 1,
        }
    }
}

/// A list whose Go type has a decoder of its own: a repeated key replaces the
/// list, except that exactly `[]` or `null` leaves it alone.
#[derive(Clone, Debug, Default)]
pub struct Fresh<T>(pub Vec<T>);

impl<T> std::ops::Deref for Fresh<T> {
    type Target = Vec<T>;
    fn deref(&self) -> &Vec<T> {
        &self.0
    }
}

impl<T: Decode> Decode for Fresh<T> {
    fn decode(&mut self, json: &str) -> Result<(), DecodeError> {
        if json != "[]" && json != "null" {
            self.0 = decode_root(json).map_err(DecodeError::Custom)?;
        }
        Ok(())
    }

    fn go_type() -> String {
        Vec::<T>::go_type()
    }
}

/// Go's `json.RawMessage`: the text of a value, where even `null` counts.
#[derive(Default)]
pub struct Raw(pub Option<String>);

impl Decode for Raw {
    fn decode(&mut self, json: &str) -> Result<(), DecodeError> {
        self.0 = Some(json.into());
        Ok(())
    }

    fn go_type() -> String {
        "json.RawMessage".into()
    }
}

/// Declares an enum that decodes from its names. `error` begins Go's text for
/// another name. Unlike other strings, `null` is an error.
macro_rules! names {
    ($(#[$meta:meta])* $name:ident, $error:literal {
        $($json:literal => $variant:ident = $value:literal,)*
    }) => {
        $(#[$meta])*
        #[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
        pub enum $name {
            #[default]
            Unset = 0,
            $($variant = $value,)*
        }

        impl crate::gojson::Decode for $name {
            fn decode(
                &mut self,
                json: &str,
            ) -> Result<(), crate::gojson::DecodeError> {
                let name = crate::gojson::decode_root::<String>(json)
                    .map_err(crate::gojson::DecodeError::Custom)?;
                *self = match name.as_str() {
                    $($json => Self::$variant,)*
                    _ => {
                        return Err(crate::gojson::DecodeError::Custom(
                            format!("{} '{name}'", $error),
                        ))
                    }
                };
                Ok(())
            }

            fn go_type() -> String {
                stringify!($name).into()
            }
        }
    };
}
pub(crate) use names;

#[cfg(test)]
mod tests {
    use super::*;

    object! {
        #[derive(Debug, PartialEq)]
        Item { a: String, n as "num": u64, list: Vec<Item>, inner: Option<Bytes>, }
        Time { at: QuotedU64, }
    }

    #[test]
    fn repeated_keys_decode_into_the_earlier_value() {
        let read = |json: &str| from_slice::<Item>(json.as_bytes());
        let item = read(
            r#"{"A":"x","num":1,"LIST":[{"a":"1","num":2},{}],
            "list":[{"a":"3"}],"a":null,"other":[{"]":"}"}]}"#,
        )
        .unwrap();
        assert_eq!((item.a.as_str(), item.n), ("x", 1));
        assert_eq!(item.list.len(), 1);
        assert_eq!((item.list[0].a.as_str(), item.list[0].n), ("3", 2));

        assert_eq!(
            read(r#"{"inner":"AQ==","inner":null}"#).unwrap().inner,
            None
        );
        assert!(
            read(r#"{"inner":5,"inner":null}"#).is_err(),
            "checked anyway"
        );
        for bad in [
            r#"{"num":1.0}"#,
            r#"{"num":-1}"#,
            r#"{"a":1}"#,
            r#"{"inner":"AQ"}"#,
            "[]",
        ] {
            assert!(read(bad).is_err(), "{bad}");
        }
    }

    #[test]
    fn strings_and_bytes_read_like_go() {
        let text = |json: &[u8]| from_slice::<String>(json).unwrap();
        assert_eq!(
            text(br#""\ud83d\ude00 \ud800\u0041 \/""#),
            "\u{1F600} \u{FFFD}A /"
        );
        assert_eq!(text(b"\"\xe2\x82\""), "\u{FFFD}\u{FFFD}");
        let bytes = |json: &str| from_slice::<Bytes>(json.as_bytes()).unwrap().0;
        assert_eq!(bytes(r#""AB==""#), [0]);
        assert_eq!(bytes(r#""A\nQ==""#), [1]);
        assert_eq!(bytes("[1, 2]"), [1, 2]);
        let mut kept = Bytes(vec![88]);
        kept.decode("[null]").unwrap();
        assert_eq!(kept.0, [88]);
        assert!(!is_valid(b"]"));
    }

    #[test]
    fn errors_have_the_text_of_go() {
        let error = |json: &str| {
            let error = from_slice::<Item>(json.as_bytes()).err().unwrap();
            error
                .strip_prefix("json: cannot unmarshal ")
                .unwrap()
                .to_string()
        };
        for (json, want) in [
            ("[]", "array into Go value of type wvm.Item"),
            (r#"{"A":1}"#, "number into Go struct field Item.A of type string"),
            (
                r#"{"num":-1}"#,
                "number -1 into Go struct field Item.num of type uint64",
            ),
            (
                r#"{"list":[{},{"list":{}}]}"#,
                "object into Go struct field Item.list.1.list of type []wvm.Item",
            ),
            (
                r#"{"list":[true]}"#,
                "bool into Item.list.0 of type wvm.Item",
            ),
            (
                r#"{"inner":[1,256]}"#,
                "number 256 into Item.inner.1 of type uint8",
            ),
        ] {
            assert_eq!(error(json), want);
        }
        let time = |json: &str| {
            let time = from_slice::<Time>(json.as_bytes());
            time.map(|time| time.at.0).map_err(|e| e.to_string())
        };
        let refused = |value: &str| {
            Err(format!(
                "json: cannot unmarshal {value} into Go struct field Time.at \
                 of type uint64"
            ))
        };
        assert_eq!(time(r#"{"at":"07"}"#), Ok(7));
        assert_eq!(time(r#"{"at":"null"}"#), Ok(0));
        assert_eq!(time(r#"{"at":7}"#), refused("number"));
        assert_eq!(time(r#"{"at":"+7"}"#), refused("number +7"));
        // The offsets are those of Go's encoding/base64.
        for (text, offset) in [
            ("A", 0),
            ("AAAAA", 4),
            ("AAA", 0),
            ("A=", 1),
            ("AA=", 3),
            ("AA=A", 2),
            ("AA==A", 4),
            ("AAA=A", 4),
            ("AAAA-", 4),
            ("AA\n=", 4),
        ] {
            assert_eq!(base64_error(text.as_bytes()), offset, "{text:?}");
        }
    }
}
