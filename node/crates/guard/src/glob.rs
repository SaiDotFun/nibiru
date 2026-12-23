//! The globs of the rules, with the syntax of `github.com/gobwas/glob`.

use regex::Regex;

use crate::config::{Error, Result};

const MAX_BYTES: usize = 256;

/// `*` and `?` stop at the separators, `**` does not. Also `[abc]`, `[!a-z]`,
/// `{one,two}` and `\` to escape.
#[derive(Clone, Debug)]
pub enum Glob {
    Exact(String),
    Pattern(Regex),
}

impl Glob {
    pub fn new(pattern: &str, separators: &str) -> Result<Self> {
        if pattern.len() > MAX_BYTES {
            return Err(Error::new(format!(
                "glob pattern too long ({} bytes; max {MAX_BYTES})",
                pattern.len()
            )));
        }
        if !pattern.contains(['*', '?', '\\', '[', '{']) {
            return Ok(Self::Exact(pattern.into()));
        }
        let bad = |why: &str| Error::new(format!("glob {pattern:?}: {why}"));
        let one = match separators {
            "" => ".".to_string(),
            s => format!("[^{}]", regex::escape(s)),
        };
        let mut out = String::from("(?s)^(?:");
        let mut depth = 0;
        let mut chars = pattern.chars().peekable();
        while let Some(c) = chars.next() {
            match c {
                '*' if chars.next_if_eq(&'*').is_some() => out.push_str(".*"),
                '*' => out.push_str(&format!("{one}*")),
                '?' => out.push_str(&one),
                '{' => {
                    depth += 1;
                    out.push_str("(?:");
                }
                ',' if depth > 0 => out.push('|'),
                '}' if depth > 0 => {
                    depth -= 1;
                    out.push(')');
                }
                '[' => {
                    let not = chars.next_if_eq(&'!').is_some();
                    out.push_str(if not { "[^" } else { "[" });
                    let first = chars.next().ok_or_else(|| bad("open ["))?;
                    if chars.next_if_eq(&'-').is_some() {
                        let last = chars.next().ok_or_else(|| bad("open ["))?;
                        if last < first {
                            return Err(bad("a range must go up"));
                        }
                        let edge = |c: char| regex::escape(&c.to_string());
                        out.push_str(&format!("{}-{}", edge(first), edge(last)));
                        if chars.next() != Some(']') {
                            return Err(bad("expected ] after a range"));
                        }
                    } else {
                        let mut next = Some(first);
                        let mut empty = true;
                        loop {
                            let c = match next.ok_or_else(|| bad("open ["))? {
                                ']' => break,
                                '\\' => {
                                    chars.next().ok_or_else(|| bad("open ["))?
                                }
                                c => c,
                            };
                            out.push_str(&regex::escape(&c.to_string()));
                            empty = false;
                            next = chars.next();
                        }
                        if empty {
                            return Err(bad("empty []"));
                        }
                    }
                    out.push(']');
                }
                '\\' => {
                    if let Some(c) = chars.next() {
                        out.push_str(&regex::escape(&c.to_string()));
                    }
                }
                c => out.push_str(&regex::escape(&c.to_string())),
            }
        }
        // As in Go, the end of the pattern also ends an open group.
        out.push_str(&")".repeat(depth));
        out.push_str(")$");
        Regex::new(&out)
            .map(Self::Pattern)
            .map_err(|e| bad(&e.to_string()))
    }

    pub fn matches(&self, text: &str) -> bool {
        match self {
            Self::Exact(exact) => exact == text,
            Self::Pattern(pattern) => pattern.is_match(text),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::Glob;

    #[test]
    fn separators_stop_a_single_star() {
        let matches = |pattern, separators, text| {
            Glob::new(pattern, separators).unwrap().matches(text)
        };
        assert!(matches("/cosmos/*/v1", "/", "/cosmos/bank/v1"));
        assert!(!matches("/cosmos/*/v1", "/", "/cosmos/bank/x/v1"));
        assert!(matches("/cosmos/**", "/", "/cosmos/bank/x/v1"));
        assert!(!matches("/a?c", "/", "/a/c"));
        assert!(matches("eth_*", "", "eth_a/b\nc"));
        assert!(matches("{eth,net}_[a-c]*", "", "net_bx"));
        assert!(!matches("{eth,net}_[!a-c]*", "", "net_bx"));
        assert!(matches(r"a\*[.\]]", "", "a*]"));
        assert!(matches("a.c", "", "a.c") && !matches("a.*", "", "abc"));
        assert!(matches("a,b", "", "a,b") && matches("{a,b", "", "b"));
        for bad in ["[", "[]", "[z-a]", "[a-z0-9]", "[!]", "[a-]"] {
            Glob::new(bad, "").unwrap_err();
        }
    }
}
