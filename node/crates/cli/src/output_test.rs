use serde_json::Value;

use super::*;

#[test]
fn yaml_is_that_of_go() {
    let path = concat!(env!("CARGO_MANIFEST_DIR"), "/testdata/vectors.json");
    let vectors: Value = serde_json::from_str(&std::fs::read_to_string(path).unwrap()).unwrap();
    let cases = vectors["yaml"].as_array().expect("a list");
    let mut failed = 0;
    for case in cases {
        let (json, want) = (case["json"].as_str().unwrap(), case["yaml"].as_str().unwrap());
        let got = json_to_yaml(json).unwrap();
        if got != want {
            failed += 1;
            eprintln!("{json}\n got {got:?}\nwant {want:?}");
        }
    }
    assert!(!cases.is_empty() && failed == 0, "{failed} of {} differ", cases.len());
}

#[test]
fn indentation_is_that_of_go() {
    let json = r#"{"a":[],"b":{ },"c":[1,{"d":"x\"{,:<"}],"e":{"f":null}}"#;
    let want = "{\n  \"a\": [],\n  \"b\": {},\n  \"c\": [\n    1,\n    {\n      \"d\": \
                \"x\\\"{,:\\u003c\"\n    }\n  ],\n  \"e\": {\n    \"f\": null\n  }\n}";
    assert_eq!(indent(json), want);
}
