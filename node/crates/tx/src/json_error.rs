//! The error text of Go's `encoding/json` for JSON that does not parse. It is
//! part of consensus where a contract can read it.
//!
//! The rules and texts are those of Go 1.27 with its `jsonv2` reader behind the
//! v1 functions. Go checks a whole text like this before it decodes any of it,
//! so the target type does not matter.

/// How deep objects and lists may nest.
const MAX_DEPTH: usize = 10_000;

type Result<T> = std::result::Result<T, String>;

/// What `json.Unmarshal` says about `json`, or `None` if it parses. Bytes that
/// are not UTF-8 are fine inside strings.
pub fn syntax_error(json: &[u8]) -> Option<String> {
    Reader { json, at: 0 }.document().err()
}

struct Reader<'a> {
    json: &'a [u8],
    at: usize,
}

impl Reader<'_> {
    fn document(&mut self) -> Result<()> {
        // The closing bracket of each open object and list.
        let mut open: Vec<u8> = vec![];
        loop {
            let first = self.next()?;
            match first {
                b'{' | b'[' => {
                    if open.len() == MAX_DEPTH {
                        return Err("exceeded max depth".into());
                    }
                    self.at += 1;
                    let close = if first == b'{' { b'}' } else { b']' };
                    if self.next()? != close {
                        open.push(close);
                        if first == b'{' {
                            self.key()?;
                        }
                        continue;
                    }
                    self.at += 1;
                }
                b'"' => self.string()?,
                b'-' | b'0'..=b'9' => self.number()?,
                b'n' => self.literal("null")?,
                b't' => self.literal("true")?,
                b'f' => self.literal("false")?,
                _ => return self.invalid("looking for beginning of value"),
            }
            // A value has ended, and with it perhaps those around it.
            loop {
                let Some(&close) = open.last() else {
                    self.skip_space();
                    return match self.peek() {
                        None => Ok(()),
                        Some(_) => self.invalid("after top-level value"),
                    };
                };
                let next = self.next()?;
                if next == close {
                    self.at += 1;
                    open.pop();
                } else if next != b',' {
                    return self.invalid(if close == b'}' {
                        "after object key:value pair"
                    } else {
                        "after array element"
                    });
                } else {
                    self.at += 1;
                    if close == b'}' {
                        self.key()?;
                    }
                    break;
                }
            }
        }
    }

    fn peek(&self) -> Option<u8> {
        self.json.get(self.at).copied()
    }

    fn need(&self) -> Result<u8> {
        self.peek()
            .ok_or_else(|| "unexpected end of JSON input".into())
    }

    fn skip_space(&mut self) {
        while let Some(b' ' | b'\t' | b'\r' | b'\n') = self.peek() {
            self.at += 1;
        }
    }

    fn next(&mut self) -> Result<u8> {
        self.skip_space();
        self.need()
    }

    /// The error for the character at this place.
    fn invalid<T>(&self, place: &str) -> Result<T> {
        let rest = &self.json[self.at..];
        let rest = &rest[..rest.len().min(4)];
        let shown = match rest.utf8_chunks().next() {
            Some(chunk) if !chunk.valid().is_empty() => {
                let c = chunk.valid().chars().next().unwrap_or_default();
                escape(c, '\'')
            }
            _ => format!("\\x{:02x}", rest[0]),
        };
        Err(format!("invalid character '{shown}' {place}"))
    }

    fn key(&mut self) -> Result<()> {
        if self.next()? != b'"' {
            return self.invalid("looking for beginning of object key string");
        }
        self.string()?;
        if self.next()? != b':' {
            return self.invalid("after object key");
        }
        self.at += 1;
        Ok(())
    }

    fn literal(&mut self, word: &str) -> Result<()> {
        for want in word.chars() {
            if self.need()? != want as u8 {
                return self.invalid(&format!(
                    "in literal {word} (expecting '{want}')"
                ));
            }
            self.at += 1;
        }
        Ok(())
    }

    fn string(&mut self) -> Result<()> {
        self.at += 1;
        loop {
            match self.need()? {
                b'"' => {
                    self.at += 1;
                    return Ok(());
                }
                b'\\' => self.escape_sequence()?,
                0..=0x1f => return self.invalid("in string"),
                _ => self.at += 1,
            }
        }
    }

    fn escape_sequence(&mut self) -> Result<()> {
        let rest = &self.json[self.at..];
        let length = match rest.get(1) {
            None => return Err("unexpected end of JSON input".into()),
            Some(b'"' | b'\\' | b'/' | b'b' | b'f' | b'n' | b'r' | b't') => 2,
            Some(b'u') => {
                let digits = &rest[2..rest.len().min(6)];
                if !digits.iter().all(u8::is_ascii_hexdigit) {
                    return Err(invalid_escape(&rest[..2 + digits.len()]));
                }
                if digits.len() < 4 {
                    return Err("unexpected end of JSON input".into());
                }
                6
            }
            Some(_) => return Err(invalid_escape(&rest[..2])),
        };
        self.at += length;
        Ok(())
    }

    fn number(&mut self) -> Result<()> {
        if self.peek() == Some(b'-') {
            self.at += 1;
        }
        if self.need()? == b'0' {
            self.at += 1;
        } else {
            self.digits()?;
        }
        if self.peek() == Some(b'.') {
            self.at += 1;
            self.digits()?;
        }
        if let Some(b'e' | b'E') = self.peek() {
            self.at += 1;
            if let Some(b'-' | b'+') = self.peek() {
                self.at += 1;
            }
            self.digits()?;
        }
        Ok(())
    }

    /// At least one digit.
    fn digits(&mut self) -> Result<()> {
        if !self.need()?.is_ascii_digit() {
            return self.invalid("in numeric literal");
        }
        while self.peek().is_some_and(|b| b.is_ascii_digit()) {
            self.at += 1;
        }
        Ok(())
    }
}

fn invalid_escape(bytes: &[u8]) -> String {
    let plain = std::str::from_utf8(bytes).ok().filter(|text| {
        text.chars()
            .all(|c| !matches!(c, ' ' | '`' | '\u{fffd}') && is_printable(c))
    });
    let shown = match plain {
        Some(text) => format!("`{text}`"),
        None => {
            let mut out = String::from("\"");
            for chunk in bytes.utf8_chunks() {
                out.extend(chunk.valid().chars().map(|c| escape(c, '"')));
                for byte in chunk.invalid() {
                    out.push_str(&format!("\\x{byte:02x}"));
                }
            }
            out + "\""
        }
    };
    format!("invalid escape sequence {shown} in string")
}

/// `c` as Go's `strconv` writes it between two `quote`s.
fn escape(c: char, quote: char) -> String {
    match c {
        '\\' => "\\\\".into(),
        c if c == quote => format!("\\{c}"),
        '\u{7}' => "\\a".into(),
        '\u{8}' => "\\b".into(),
        '\u{b}' => "\\v".into(),
        '\u{c}' => "\\f".into(),
        '\n' => "\\n".into(),
        '\r' => "\\r".into(),
        '\t' => "\\t".into(),
        c if is_printable(c) => c.into(),
        '\0'..='\u{7f}' => format!("\\x{:02x}", c as u32),
        '\u{80}'..='\u{ffff}' => format!("\\u{:04x}", c as u32),
        c => format!("\\U{:08x}", c as u32),
    }
}

/// Go's `unicode.IsPrint`: Rust escapes the same characters in debug text,
/// other than spaces. After the `a`, a combining mark is not escaped.
fn is_printable(c: char) -> bool {
    let escaped = || format!("a{c}").escape_debug().to_string().contains("\\u{");
    c == ' ' || !(c.is_whitespace() || c.is_control() || escaped())
}

#[cfg(test)]
mod tests {
    use sha2::{Digest, Sha256};

    use super::*;

    /// Another Rust version can bring other Unicode tables than Go's, which
    /// would change texts. `gen_json printable` prints this hash.
    #[test]
    fn printable_characters_match_go() {
        let all: Vec<u8> = ('\0'..=char::MAX)
            .map(|c| u8::from(is_printable(c)))
            .collect();
        assert_eq!(
            hex::encode(Sha256::digest(all)),
            "e7ffd6a8217a5c864cd75d7e6ff0a52f972812dc7691421114fa50394ed874d7"
        );
    }

    #[test]
    fn nesting_stops_at_the_limit() {
        let list = |n| "[".repeat(n) + &"]".repeat(n);
        let object = |n| "{\"a\":".repeat(n) + "1" + &"}".repeat(n);
        let deep = Some("exceeded max depth".into());
        for nested in [list as fn(usize) -> String, object] {
            assert_eq!(syntax_error(nested(MAX_DEPTH).as_bytes()), None);
            assert_eq!(syntax_error(nested(MAX_DEPTH + 1).as_bytes()), deep);
        }
    }

    /// Texts that `testdata/gen_json` recorded from Go. `JSON_ERRORS` names a
    /// larger file to compare instead.
    #[test]
    fn texts_match_go() {
        let recorded = match std::env::var("JSON_ERRORS") {
            Ok(path) => std::fs::read_to_string(path).unwrap(),
            Err(_) => include_str!("../testdata/json_errors.json").into(),
        };
        let pairs: Vec<(String, String)> =
            serde_json::from_str(&recorded).unwrap();
        assert!(!pairs.is_empty());
        let mut wrong = vec![];
        for (json, want) in &pairs {
            let json = hex::decode(json).unwrap();
            let want = String::from_utf8(hex::decode(want).unwrap()).unwrap();
            let got = syntax_error(&json).unwrap_or_default();
            if got != want {
                let json = String::from_utf8_lossy(&json[..json.len().min(80)]);
                wrong.push(format!("{json:?}\n  rust {got}\n  go   {want}"));
            }
        }
        let first = wrong.iter().take(20).cloned().collect::<Vec<_>>();
        assert!(
            wrong.is_empty(),
            "{} of {} differ:\n{}",
            wrong.len(),
            pairs.len(),
            first.join("\n")
        );
    }
}
