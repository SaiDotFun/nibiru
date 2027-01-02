use std::collections::BTreeMap;

use super::*;

#[derive(Deserialize)]
struct Vector {
    a: String,
    b: String,
    n: String,
    text: String,
    results: BTreeMap<String, Option<String>>,
}

#[test]
fn matches_go() {
    let vectors: Vec<Vector> =
        serde_json::from_str(include_str!("../testdata/legacy_dec.json"))
            .unwrap();
    assert!(vectors.len() > 200);
    for v in vectors {
        let a = LegacyDec::from_atomics(&v.a).unwrap();
        let b = LegacyDec::from_atomics(&v.b).unwrap();
        let n: Uint256 = v.n.parse().unwrap();
        assert_eq!(a.atomics(), v.a);
        assert_eq!(a.to_string(), v.text);
        assert_eq!(v.text.parse::<LegacyDec>().unwrap(), a);
        for (op, expected) in v.results {
            let dec = |r: StdResult<LegacyDec>| r.ok().map(|d| d.to_string());
            let int = |r: StdResult<Uint256>| r.ok().map(|i| i.to_string());
            let got = match op.as_str() {
                "add" => dec(a.add(b)),
                "sub" => dec(a.sub(b)),
                "mul" => dec(a.mul(b)),
                "mul_truncate" => dec(a.mul_truncate(b)),
                "quo" => dec(a.quo(b)),
                "quo_truncate" => dec(a.quo_truncate(b)),
                "quo_round_up" => dec(a.quo_round_up(b)),
                "mul_int" => dec(a.mul_int(n)),
                "quo_int" => dec(a.quo_int(n)),
                "truncate_int" => int(a.truncate_int()),
                "round_int" => int(a.round_int()),
                other => panic!("unknown operation {other}"),
            };
            assert_eq!(got, expected, "{op} a={} b={} n={}", v.a, v.b, v.n);
        }
    }
}

#[test]
fn rejects_malformed_text() {
    for text in
        ["", "-", ".5", "1.", "1.2.3", "+1", "1e3", "0.1234567890123456789"]
    {
        assert!(text.parse::<LegacyDec>().is_err(), "{text}");
    }
    assert_eq!("-0.5".parse::<LegacyDec>().unwrap().to_string(), "-0.500000000000000000");
}
