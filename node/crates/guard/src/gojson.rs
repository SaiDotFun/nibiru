//! JSON text as Go's `encoding/json` writes it.

use std::fmt::Write;

use serde_json::Value;

/// Object keys come out sorted, because `serde_json` keeps them that way.
pub fn write(value: &Value, out: &mut String) {
    match value {
        Value::Null => out.push_str("null"),
        Value::Bool(b) => out.push_str(if *b { "true" } else { "false" }),
        Value::Number(n) => match n.as_f64() {
            // Go holds every number as a float, so 1.0 and 1 are the same.
            Some(f) if n.is_f64() && f.fract() == 0.0 && f.abs() < 1e21 => {
                write!(out, "{f}").expect("strings take any text");
            }
            _ => write!(out, "{n}").expect("strings take any text"),
        },
        Value::String(s) => write_str(s, out),
        Value::Array(list) => {
            out.push('[');
            for (i, item) in list.iter().enumerate() {
                if i > 0 {
                    out.push(',');
                }
                write(item, out);
            }
            out.push(']');
        }
        Value::Object(map) => {
            out.push('{');
            for (i, (key, item)) in map.iter().enumerate() {
                if i > 0 {
                    out.push(',');
                }
                write_str(key, out);
                out.push(':');
                write(item, out);
            }
            out.push('}');
        }
    }
}

/// Also escapes what is special in HTML.
pub fn write_str(text: &str, out: &mut String) {
    out.push('"');
    for c in text.chars() {
        match c {
            '"' => out.push_str("\\\""),
            '\\' => out.push_str("\\\\"),
            '\n' => out.push_str("\\n"),
            '\r' => out.push_str("\\r"),
            '\t' => out.push_str("\\t"),
            '\0'..='\x1f' | '<' | '>' | '&' | '\u{2028}' | '\u{2029}' => {
                write!(out, "\\u{:04x}", u32::from(c))
                    .expect("strings take any text");
            }
            c => out.push(c),
        }
    }
    out.push('"');
}

pub fn to_string(value: &Value) -> String {
    let mut out = String::new();
    write(value, &mut out);
    out
}

#[cfg(test)]
mod tests {
    use serde_json::json;

    #[test]
    fn escapes_and_sorts() {
        let value =
            json!({"b": [1.0, 2, 0.5, null], "a": "<\u{1}\n&\"\u{2028}é"});
        assert_eq!(
            super::to_string(&value),
            r#"{"a":"\u003c\u0001\n\u0026\"\u2028é","b":[1,2,0.5,null]}"#
        );
    }
}
