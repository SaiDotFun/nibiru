use nibiru_node_fees::{Error, Result};
use serde::de::IgnoredAny;

/// Checks a contract message: JSON syntax, valid Unicode, and unique keys in
/// each object. Contracts and Go disagree on what the other two mean, so the
/// chain refuses them. Does not recurse, because the depth is the sender's.
pub fn validate_contract_json(json: &[u8]) -> Result<()> {
    let text =
        std::str::from_utf8(json).map_err(|_| invalid("invalid utf-8"))?;
    serde_json::from_str::<IgnoredAny>(text).map_err(|_| invalid("json"))?;

    // One entry per open container: an object's decoded keys, or None.
    let mut open: Vec<Option<Vec<String>>> = vec![];
    let mut i = 0;
    while i < json.len() {
        match json[i] {
            b'{' => open.push(Some(vec![])),
            b'[' => open.push(None),
            b']' => drop(open.pop()),
            b'}' => {
                let mut keys = open.pop().flatten().unwrap_or_default();
                keys.sort_unstable();
                if keys.windows(2).any(|pair| pair[0] == pair[1]) {
                    return Err(invalid("duplicate object key"));
                }
            }
            b'"' => {
                let start = i;
                i += 1;
                while json[i] != b'"' {
                    i += if json[i] == b'\\' { 2 } else { 1 };
                }
                // Decoding fails on an unpaired UTF-16 surrogate escape.
                let string: String = serde_json::from_str(&text[start..=i])
                    .map_err(|_| invalid("unpaired utf-16 surrogate"))?;
                let next =
                    json[i + 1..].iter().find(|c| !c.is_ascii_whitespace());
                if next == Some(&b':') {
                    if let Some(Some(keys)) = open.last_mut() {
                        keys.push(string);
                    }
                }
            }
            _ => {}
        }
        i += 1;
    }
    Ok(())
}

fn invalid(why: &str) -> Error {
    Error::Abci {
        codespace: "wasm",
        code: 14,
        log: format!("{why}: invalid"),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn accepts_and_rejects_what_go_does() {
        let deep = [vec![b'['; 100_000], vec![b']'; 100_000]].concat();
        for ok in [
            r#"{"a":[{"label":"\ud83d\ude00"},{"label":"café"}]}"#.as_bytes(),
            br#"{"a":{"a":1},"b":["a","a"]}"#,
            br#" "a:" "#,
            br#"{"k":"\\","l":"\""}"#,
        ] {
            assert!(
                validate_contract_json(ok).is_ok(),
                "{}",
                String::from_utf8_lossy(ok)
            );
        }
        for bad in [
            &b""[..],
            br#"{"a":"#,
            b"\"\xff\"",
            br#""\ud800""#,
            br#"{"\udc00":1}"#,
            br#"{"a":1,"a":2}"#,
            br#"{"a":1, "\u0061" : 2}"#,
            b"{} {}",
            b"01",
        ] {
            assert!(
                validate_contract_json(bad).is_err(),
                "{}",
                String::from_utf8_lossy(bad)
            );
        }
        let _ = validate_contract_json(&deep); // must not overflow the stack
    }
}
