use nibiru_node_fees::{Error, Result};
use serde::de::IgnoredAny;

/// The deepest nesting that Go's JSON parser accepts.
const MAX_DEPTH: usize = 10_000;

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
        if open.len() > MAX_DEPTH {
            return Err(invalid("exceeded max depth"));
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

    use base64::prelude::{Engine, BASE64_STANDARD};

    #[derive(serde::Deserialize)]
    struct Document {
        json: String,
        ok: bool,
    }

    /// `CONTRACT_JSON` names another file to compare, such as random cases.
    #[test]
    fn accepts_and_rejects_what_go_does() {
        let text = match std::env::var("CONTRACT_JSON") {
            Ok(path) => std::fs::read_to_string(path).unwrap(),
            Err(_) => include_str!("../testdata/contract_json.json").into(),
        };
        let documents: Vec<Document> = serde_json::from_str(&text).unwrap();
        let mut wrong = vec![];
        for d in &documents {
            let json = BASE64_STANDARD.decode(&d.json).unwrap();
            if validate_contract_json(&json).is_ok() != d.ok {
                let start = &json[..json.len().min(200)];
                let text = String::from_utf8_lossy(start);
                wrong.push(format!("{} bytes, Go {}: {text}", json.len(), d.ok));
            }
        }
        let list = wrong.join("\n");
        assert!(wrong.is_empty(), "{} differences\n{list}", wrong.len());
    }

    #[test]
    fn nests_as_deep_as_go() {
        let nested = |n| [vec![b'['; n], vec![b']'; n]].concat();
        assert!(validate_contract_json(&nested(10_000)).is_ok());
        assert!(validate_contract_json(&nested(10_001)).is_err());
        // Must not overflow the stack.
        assert!(validate_contract_json(&nested(1_000_000)).is_err());
    }
}
