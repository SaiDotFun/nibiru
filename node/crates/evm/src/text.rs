//! Go strings hold any bytes, and Rust strings do not. Precompile arguments and
//! error texts are part of consensus, so no byte may get lost on the way.
//!
//! A byte that is not part of valid UTF-8 travels as one character from the
//! last 256 code points. Real text that has such a character travels as its
//! bytes, so the mapping is one to one.

const FIRST: u32 = 0x10_FF00;

fn marker(byte: u8) -> char {
    char::from_u32(FIRST + u32::from(byte)).expect("below 0x110000")
}

/// The byte that `c` stands for, if it is a marker.
fn marked(c: char) -> Option<u8> {
    u32::from(c).checked_sub(FIRST).map(|b| b as u8)
}

pub(crate) fn from_bytes(bytes: &[u8]) -> String {
    let mut out = String::with_capacity(bytes.len());
    for chunk in bytes.utf8_chunks() {
        for c in chunk.valid().chars() {
            if marked(c).is_some() {
                let mut raw = [0; 4];
                out.extend(c.encode_utf8(&mut raw).bytes().map(marker));
            } else {
                out.push(c);
            }
        }
        out.extend(chunk.invalid().iter().copied().map(marker));
    }
    out
}

/// The bytes of a text that a Go node would hold, such as `vm_error`.
pub fn to_bytes(text: &str) -> Vec<u8> {
    let mut out = Vec::with_capacity(text.len());
    for c in text.chars() {
        match marked(c) {
            Some(byte) => out.push(byte),
            None => out.extend(c.encode_utf8(&mut [0; 4]).bytes()),
        }
    }
    out
}

/// Go's `%q`.
pub(crate) fn quote(text: &str) -> String {
    let mut out = String::from("\"");
    for chunk in to_bytes(text).utf8_chunks() {
        for c in chunk.valid().chars() {
            quote_char(c, &mut out);
        }
        for byte in chunk.invalid() {
            out.push_str(&format!("\\x{byte:02x}"));
        }
    }
    out.push('"');
    out
}

fn quote_char(c: char, out: &mut String) {
    match c {
        '"' | '\\' => out.extend(['\\', c]),
        '\u{7}' => out.push_str("\\a"),
        '\u{8}' => out.push_str("\\b"),
        '\u{b}' => out.push_str("\\v"),
        '\u{c}' => out.push_str("\\f"),
        '\n' => out.push_str("\\n"),
        '\r' => out.push_str("\\r"),
        '\t' => out.push_str("\\t"),
        c if is_printable(c) => out.push(c),
        '\0'..='\u{7f}' => out.push_str(&format!("\\x{:02x}", c as u32)),
        '\u{80}'..='\u{ffff}' => out.push_str(&format!("\\u{:04x}", c as u32)),
        c => out.push_str(&format!("\\U{:08x}", c as u32)),
    }
}

/// Go's `unicode.IsPrint`: Rust escapes the same characters in debug text,
/// other than spaces. After the `a`, a combining mark is not escaped.
fn is_printable(c: char) -> bool {
    let escaped = || format!("a{c}").escape_debug().to_string().contains("\\u{");
    c == ' ' || !(c.is_whitespace() || c.is_control() || escaped())
}

/// `json.Marshal` of a string, which also escapes HTML.
pub(crate) fn json_string(s: &str) -> String {
    let mut out = String::with_capacity(s.len() + 2);
    out.push('"');
    for chunk in to_bytes(s).utf8_chunks() {
        for c in chunk.valid().chars() {
            json_char(c, &mut out);
        }
        out.extend(chunk.invalid().iter().map(|_| "\\ufffd"));
    }
    out.push('"');
    out
}

fn json_char(c: char, out: &mut String) {
    match c {
        '"' => out.push_str("\\\""),
        '\\' => out.push_str("\\\\"),
        '\n' => out.push_str("\\n"),
        '\r' => out.push_str("\\r"),
        '\t' => out.push_str("\\t"),
        '\u{8}' => out.push_str("\\b"),
        '\u{c}' => out.push_str("\\f"),
        '<' | '>' | '&' | '\u{2028}' | '\u{2029}' | '\0'..='\u{1f}' => {
            out.push_str(&format!("\\u{:04x}", c as u32))
        }
        c => out.push(c),
    }
}

/// Reads JSON as Go does: each byte that is not UTF-8 becomes U+FFFD.
pub(crate) fn replace_invalid(bytes: &[u8]) -> String {
    let mut out = String::with_capacity(bytes.len());
    for chunk in bytes.utf8_chunks() {
        out.push_str(chunk.valid());
        out.extend(chunk.invalid().iter().map(|_| '\u{fffd}'));
    }
    out
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn every_byte_survives() {
        let all: Vec<u8> = (0..=255).collect();
        let marker_text = "a\u{10ffff}b\u{10ff00}é".as_bytes().to_vec();
        for bytes in [
            all,
            marker_text,
            b"\xf0\x9f\x92".to_vec(),
            b"ok\xffok".to_vec(),
        ] {
            assert_eq!(to_bytes(&from_bytes(&bytes)), bytes);
        }
    }

    #[test]
    fn quotes_like_go() {
        let text = from_bytes(
            b"a\"'\\\x00\x07\x7f\xff\xc3\xa9\xe2\x80\x8b\n\xf4\x8f\xbf\xbf",
        );
        assert_eq!(
            quote(&text),
            "\"a\\\"'\\\\\\x00\\a\\x7f\\xffé\\u200b\\n\\U0010ffff\""
        );
    }
}
