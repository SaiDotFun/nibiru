//! Query strings, split the way Go's `net/url` does it.

use std::borrow::Cow;
use std::fmt::Write;

use percent_encoding::percent_decode;

pub struct Query {
    /// In the order of the string. A pair that Go refuses is missing.
    pairs: Vec<(Vec<u8>, Vec<u8>)>,
    /// Whether all pairs could be read.
    pub clean: bool,
}

impl Query {
    pub fn parse(raw: &str) -> Self {
        let mut clean = true;
        let mut pairs = Vec::new();
        for pair in raw.split('&').filter(|p| !p.is_empty()) {
            let (key, value) = pair.split_once('=').unwrap_or((pair, ""));
            match (unescape(key), unescape(value)) {
                (Some(key), Some(value)) if !pair.contains(';') => {
                    pairs.push((key, value));
                }
                _ => clean = false,
            }
        }
        Self { pairs, clean }
    }

    /// The first value of a key.
    pub fn get(&self, key: &str) -> Option<Cow<'_, str>> {
        self.pairs
            .iter()
            .find(|(k, _)| k == key.as_bytes())
            .map(|(_, v)| String::from_utf8_lossy(v))
    }

    /// The pairs sorted by key, so that their order makes no difference.
    pub fn sorted(&self) -> String {
        let mut pairs: Vec<_> = self.pairs.iter().collect();
        pairs.sort_by(|a, b| a.0.cmp(&b.0));
        let mut out = String::new();
        for (key, value) in pairs {
            if !out.is_empty() {
                out.push('&');
            }
            escape(key, &mut out);
            out.push('=');
            escape(value, &mut out);
        }
        out
    }
}

fn escape(text: &[u8], out: &mut String) {
    for &byte in text {
        match byte {
            b'a'..=b'z' | b'A'..=b'Z' | b'0'..=b'9' => out.push(byte.into()),
            b'-' | b'_' | b'.' | b'~' => out.push(byte.into()),
            b' ' => out.push('+'),
            _ => write!(out, "%{byte:02X}").expect("strings take any text"),
        }
    }
}

fn unescape(text: &str) -> Option<Vec<u8>> {
    valid_escapes(text)
        .then(|| percent_decode(text.replace('+', " ").as_bytes()).collect())
}

/// Whether two hexadecimal digits follow every `%`.
pub fn valid_escapes(text: &str) -> bool {
    text.split('%').skip(1).all(|after| {
        let hex = after.as_bytes();
        hex.len() >= 2 && hex[..2].iter().all(u8::is_ascii_hexdigit)
    })
}

#[cfg(test)]
mod tests {
    use super::Query;

    #[test]
    fn reads_and_sorts_like_go() {
        let query = Query::parse("b=2&a=x+y%2F&b=1&&c&d=%zz&e=1;f=2");
        assert!(!query.clean);
        assert_eq!(query.get("b").as_deref(), Some("2"));
        assert_eq!(query.get("c").as_deref(), Some(""));
        assert!(query.get("d").is_none() && query.get("e").is_none());
        assert_eq!(query.sorted(), "a=x+y%2F&b=2&b=1&c=");
        assert!(Query::parse("").clean);
    }
}
