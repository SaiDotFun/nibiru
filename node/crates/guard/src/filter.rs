//! The `filter` of Nibiru's `subscribe`, in one form for the same meaning.

use serde::{Deserialize, Serialize};
use serde_json::Value;

/// Larger filters keep the form that the client chose.
const MAX: usize = 16 * 1024;

#[derive(Default, Deserialize, Serialize)]
#[serde(default, deny_unknown_fields)]
struct Filter {
    #[serde(skip_serializing_if = "is_false")]
    blocks: bool,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    any: Vec<Option<Event>>,
}

#[derive(Default, Deserialize, Serialize)]
#[serde(default, deny_unknown_fields)]
struct Event {
    #[serde(rename = "type", skip_serializing_if = "String::is_empty")]
    kind: String,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    phases: Vec<String>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    attributes: Vec<Attribute>,
}

#[derive(Default, Deserialize, Serialize)]
#[serde(default, deny_unknown_fields)]
struct Attribute {
    key: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    eq: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    json_string_eq: Option<String>,
    #[serde(skip_serializing_if = "is_false")]
    exists: bool,
}

fn is_false(value: &bool) -> bool {
    !value
}

/// What it does not understand stays, for the node to judge.
pub fn canonical(filter: &Value) -> Value {
    let known = filter.is_object() && filter.to_string().len() <= MAX;
    known
        .then(|| Filter::deserialize(filter).ok())
        .flatten()
        .and_then(|f| serde_json::to_value(f).ok())
        .unwrap_or_else(|| filter.clone())
}

#[cfg(test)]
mod tests {
    use serde_json::json;

    use super::*;

    #[test]
    fn the_same_meaning_has_one_form() {
        let text = include_str!(
            "../../../../lib/cosmoguard/pkg/cosmoguard/testdata/\
             nibiru_subscribe_params.json"
        );
        let fixture: Value = serde_json::from_str(text).unwrap();
        for group in fixture["equivalent"].as_array().unwrap() {
            let forms: Vec<Value> = group
                .as_array()
                .unwrap()
                .iter()
                .map(|p| canonical(&p["filter"]))
                .collect();
            assert!(forms.iter().all(|f| *f == forms[0] || f.is_null()));
        }
    }

    #[test]
    fn what_is_unknown_stays() {
        for filter in [
            json!(null),
            json!("text"),
            json!({"blocks": false, "new": 1}),
            json!({"blocks": 1}),
            json!({"any": [{"attributes": [{"key": 1}]}]}),
            json!({"blocks": false, "any": [{"type": "x".repeat(MAX)}]}),
        ] {
            assert_eq!(canonical(&filter), filter);
        }
        assert_eq!(canonical(&json!({"blocks": false})), json!({}));
    }
}
