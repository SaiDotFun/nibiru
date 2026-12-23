//! JSON as Go's `encoding/json` reads and writes it. Sign bytes go through
//! `sdk.SortJSON`, which parses into generic values and prints them again, so
//! numbers become 64-bit floats, keys are sorted and the last duplicate wins.

use std::collections::BTreeMap;

use crate::wire::Res;

const MAX_DEPTH: usize = 10_000;

/// Replaces each invalid UTF-8 byte with U+FFFD. The standard library replaces
/// longer runs at once, which Go does not.
pub(crate) fn lossy(mut b: &[u8]) -> String {
    let mut out = String::with_capacity(b.len());
    loop {
        match std::str::from_utf8(b) {
            Ok(s) => {
                out.push_str(s);
                return out;
            }
            Err(e) => {
                let (valid, rest) = b.split_at(e.valid_up_to());
                out.push_str(std::str::from_utf8(valid).expect("checked above"));
                out.push('\u{fffd}');
                b = &rest[1..];
            }
        }
    }
}

/// Appends a quoted string with Go's default HTML-safe escapes.
pub(crate) fn put_str(out: &mut Vec<u8>, s: &str) {
    out.push(b'"');
    for c in s.chars() {
        match c {
            '"' => out.extend(b"\\\""),
            '\\' => out.extend(b"\\\\"),
            '\n' => out.extend(b"\\n"),
            '\r' => out.extend(b"\\r"),
            '\t' => out.extend(b"\\t"),
            '\u{8}' => out.extend(b"\\b"),
            '\u{c}' => out.extend(b"\\f"),
            '\0'..='\u{1f}' | '<' | '>' | '&' | '\u{2028}' | '\u{2029}' => {
                out.extend(format!("\\u{:04x}", c as u32).bytes());
            }
            _ => out.extend(c.encode_utf8(&mut [0; 4]).bytes()),
        }
    }
    out.push(b'"');
}

fn put_number(out: &mut Vec<u8>, v: f64) {
    let abs = v.abs();
    let text = if abs != 0.0 && !(1e-6..1e21).contains(&abs) {
        let s = format!("{v:e}");
        // Go writes the sign of a positive exponent.
        if s.contains("e-") {
            s
        } else {
            s.replace('e', "e+")
        }
    } else {
        format!("{v}")
    };
    out.extend(text.bytes());
}

/// Values refer to their children by index, so that deep nesting uses no stack.
enum Node {
    /// Already printed.
    Leaf(Vec<u8>),
    Array(Vec<usize>),
    Object(BTreeMap<String, usize>),
}

struct Open {
    node: Node,
    /// The key waiting for its value, in an object.
    key: String,
}

struct Parser<'a> {
    b: &'a [u8],
    at: usize,
}

impl Parser<'_> {
    fn peek(&mut self) -> Option<u8> {
        while let Some(c) = self.b.get(self.at) {
            if !matches!(c, b' ' | b'\t' | b'\n' | b'\r') {
                return Some(*c);
            }
            self.at += 1;
        }
        None
    }

    fn eat(&mut self, c: u8) -> Res<()> {
        if self.peek() != Some(c) {
            return Err(format!("expected {:?} at byte {}", c as char, self.at));
        }
        self.at += 1;
        Ok(())
    }

    fn hex4(&mut self) -> Res<u32> {
        let digits = self
            .b
            .get(self.at..self.at + 4)
            .ok_or("unexpected end of JSON")?;
        let mut v = 0;
        for d in digits {
            v = v * 16
                + (*d as char).to_digit(16).ok_or("bad unicode escape")?;
        }
        self.at += 4;
        Ok(v)
    }

    fn string(&mut self) -> Res<String> {
        self.eat(b'"')?;
        let mut out = vec![];
        loop {
            let c = *self.b.get(self.at).ok_or("unexpected end of JSON")?;
            self.at += 1;
            match c {
                b'"' => return Ok(lossy(&out)),
                0..=0x1f => return Err("control character in string".into()),
                b'\\' => {
                    let c =
                        *self.b.get(self.at).ok_or("unexpected end of JSON")?;
                    self.at += 1;
                    out.push(match c {
                        b'"' | b'\\' | b'/' => c,
                        b'b' => 8,
                        b'f' => 12,
                        b'n' => b'\n',
                        b'r' => b'\r',
                        b't' => b'\t',
                        b'u' => {
                            let c = self.unicode()?;
                            out.extend(c.encode_utf8(&mut [0; 4]).bytes());
                            continue;
                        }
                        _ => return Err("bad escape".into()),
                    });
                }
                _ => out.push(c),
            }
        }
    }

    /// Reads the digits after `\u`, joining surrogate pairs. A surrogate
    /// without its partner becomes U+FFFD.
    fn unicode(&mut self) -> Res<char> {
        let first = self.hex4()?;
        if (0xd800..0xdc00).contains(&first)
            && self.b[self.at..].starts_with(b"\\u")
        {
            let start = self.at;
            self.at += 2;
            let second = self.hex4()?;
            if (0xdc00..0xe000).contains(&second) {
                let c = 0x10000 + ((first - 0xd800) << 10) + (second - 0xdc00);
                return Ok(char::from_u32(c).expect("in range"));
            }
            self.at = start;
        }
        Ok(char::from_u32(first).unwrap_or('\u{fffd}'))
    }

    fn number(&mut self) -> Res<f64> {
        let start = self.at;
        let mut take = |allowed: fn(u8) -> bool| {
            let from = self.at;
            while self.b.get(self.at).is_some_and(|c| allowed(*c)) {
                self.at += 1;
            }
            self.at - from
        };
        let digit = |c: u8| c.is_ascii_digit();
        let sign = take(|c| c == b'-');
        let whole_at = start + sign;
        let whole = take(digit);
        let mut ok =
            sign <= 1 && whole > 0 && (whole == 1 || self.b[whole_at] != b'0');
        if self.b.get(self.at) == Some(&b'.') {
            self.at += 1;
            let from = self.at;
            while self.b.get(self.at).is_some_and(|c| digit(*c)) {
                self.at += 1;
            }
            ok &= self.at > from;
        }
        if matches!(self.b.get(self.at), Some(b'e' | b'E')) {
            self.at += 1;
            if matches!(self.b.get(self.at), Some(b'+' | b'-')) {
                self.at += 1;
            }
            let from = self.at;
            while self.b.get(self.at).is_some_and(|c| digit(*c)) {
                self.at += 1;
            }
            ok &= self.at > from;
        }
        let text = std::str::from_utf8(&self.b[start..self.at]).expect("ASCII");
        let v: f64 = text.parse().map_err(|_| "bad number")?;
        if !ok || v.is_infinite() {
            return Err("bad number".into());
        }
        Ok(v)
    }

    fn leaf(&mut self) -> Res<Vec<u8>> {
        for word in ["null", "true", "false"] {
            if self.b[self.at..].starts_with(word.as_bytes()) {
                self.at += word.len();
                return Ok(word.into());
            }
        }
        let mut out = vec![];
        if self.b.get(self.at) == Some(&b'"') {
            put_str(&mut out, &self.string()?);
        } else {
            put_number(&mut out, self.number()?);
        }
        Ok(out)
    }
}

/// `sdk.SortJSON`.
pub(crate) fn sort(b: &[u8]) -> Res<Vec<u8>> {
    let mut p = Parser { b, at: 0 };
    let mut nodes: Vec<Node> = vec![];
    let mut open: Vec<Open> = vec![];
    'value: loop {
        // Here a value is expected.
        match p.peek().ok_or("unexpected end of JSON")? {
            c @ (b'[' | b'{') => {
                if open.len() >= MAX_DEPTH {
                    return Err("exceeded max depth".into());
                }
                p.at += 1;
                let array = c == b'[';
                let node = if array {
                    Node::Array(vec![])
                } else {
                    Node::Object(BTreeMap::new())
                };
                open.push(Open {
                    node,
                    key: String::new(),
                });
                let end = if array { b']' } else { b'}' };
                if p.peek() != Some(end) {
                    if !array {
                        open.last_mut().expect("just pushed").key = p.key()?;
                    }
                    continue 'value;
                }
                p.at += 1;
                nodes.push(open.pop().expect("just pushed").node);
            }
            _ => nodes.push(Node::Leaf(p.leaf()?)),
        }
        // Here a value has just ended.
        loop {
            let Some(parent) = open.last_mut() else {
                if p.peek().is_some() {
                    return Err("data after JSON value".into());
                }
                return Ok(print(nodes));
            };
            let child = nodes.len() - 1;
            let end = match &mut parent.node {
                Node::Array(items) => {
                    items.push(child);
                    b']'
                }
                Node::Object(items) => {
                    items.insert(std::mem::take(&mut parent.key), child);
                    b'}'
                }
                Node::Leaf(_) => unreachable!("leaves are never open"),
            };
            if p.peek() == Some(b',') {
                p.at += 1;
                if end == b'}' {
                    parent.key = p.key()?;
                }
                continue 'value;
            }
            p.eat(end)?;
            nodes.push(open.pop().expect("has a parent").node);
        }
    }
}

impl Parser<'_> {
    fn key(&mut self) -> Res<String> {
        self.peek();
        let key = self.string()?;
        self.eat(b':')?;
        Ok(key)
    }
}

/// Prints the last node, which is the root.
fn print(nodes: Vec<Node>) -> Vec<u8> {
    enum Step<'a> {
        Node(usize),
        Byte(u8),
        Key(&'a str),
    }
    let mut out = vec![];
    let mut steps = vec![Step::Node(nodes.len() - 1)];
    while let Some(step) = steps.pop() {
        match step {
            Step::Byte(b) => out.push(b),
            Step::Key(k) => {
                put_str(&mut out, k);
                out.push(b':');
            }
            // Steps run last to first, so push them in reverse.
            Step::Node(i) => match &nodes[i] {
                Node::Leaf(text) => out.extend(text),
                Node::Array(items) => {
                    out.push(b'[');
                    steps.push(Step::Byte(b']'));
                    for (n, item) in items.iter().enumerate().rev() {
                        steps.push(Step::Node(*item));
                        if n > 0 {
                            steps.push(Step::Byte(b','));
                        }
                    }
                }
                Node::Object(items) => {
                    out.push(b'{');
                    steps.push(Step::Byte(b'}'));
                    for (n, (key, item)) in items.iter().enumerate().rev() {
                        steps.push(Step::Node(*item));
                        steps.push(Step::Key(key));
                        if n > 0 {
                            steps.push(Step::Byte(b','));
                        }
                    }
                }
            },
        }
    }
    out
}

#[cfg(test)]
mod tests {
    use super::*;

    fn sorted(s: &str) -> Option<String> {
        sort(s.as_bytes())
            .ok()
            .map(|b| String::from_utf8(b).unwrap())
    }

    #[test]
    fn sorts_keys_and_keeps_the_last_duplicate() {
        assert_eq!(
            sorted(r#" {"b":[1, {"z":null}],"a":"<é\u00e9>","b":[]} "#).unwrap(),
            r#"{"a":"\u003céé\u003e","b":[]}"#
        );
        assert_eq!(sorted("[[],{},[1,2]]").unwrap(), "[[],{},[1,2]]");
    }

    #[test]
    fn prints_numbers_as_go_floats() {
        for (from, to) in [
            ("9007199254740993", "9007199254740992"),
            ("1.50", "1.5"),
            ("-0", "-0"),
            ("1e21", "1e+21"),
            ("100000000000000000000", "100000000000000000000"),
            ("0.0000001", "1e-7"),
            ("0.000001", "0.000001"),
        ] {
            assert_eq!(sorted(from).unwrap(), to);
        }
    }

    #[test]
    fn rejects_what_go_rejects() {
        for bad in [
            "",
            "01",
            "1.",
            ".5",
            "+1",
            "--1",
            "1e",
            "1e999",
            "[1,]",
            "{\"a\"}",
            "{a:1}",
            "\"\n\"",
            "\"\\x\"",
            "nul",
            "1 2",
            "[",
            "{\"a\":1,}",
        ] {
            assert_eq!(sorted(bad), None, "{bad}");
        }
        assert!(sorted(&("[".repeat(10_000) + &"]".repeat(10_000))).is_some());
        assert!(sorted(&("[".repeat(10_001) + &"]".repeat(10_001))).is_none());
    }
}
