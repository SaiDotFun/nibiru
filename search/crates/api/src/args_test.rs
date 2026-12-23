use super::*;

fn uri(text: &str) -> Args {
    Args::from_uri(HashMap::from([("v".into(), text.into())]))
}

/// A JSON-RPC call with one argument.
fn rpc(value: &str) -> Args {
    let params = RawValue::from_string(format!(r#"{{"v":{value}}}"#)).unwrap();
    Args::from_json(Some(&params), &[]).unwrap()
}

/// The cases of `TestParseURI` and `TestParseJSONRPC` in
/// `bft/rpc/jsonrpc/server/parse_test.go`.
#[test]
fn accepts_and_refuses_what_the_go_tests_do() {
    for (text, want) in [
        ("7", 7),
        ("22", 22),
        ("-10", -10),
        (r#""7""#, 7),
        (r#""-10""#, -10),
    ] {
        assert_eq!(uri(text).int("v"), Ok(Some(want)), "{text}");
    }
    assert_eq!(uri(r#""flew""#).string("v"), Ok(Some("flew".into())));
    assert!(uri("bob").string("v").is_err());

    let names = ["height", "name"];
    let parse = |text: &str| {
        Args::from_json(
            Some(&RawValue::from_string(text.into()).unwrap()),
            &names,
        )
    };
    for (text, height, name) in [
        (r#"["7", "flew"]"#, Some(7), "flew"),
        (r#"{"name": "john", "height": "22"}"#, Some(22), "john"),
        (r#"{"name": "solo", "unused": "stuff"}"#, None, "solo"),
    ] {
        let args = parse(text).unwrap();
        assert_eq!(args.int("height"), Ok(height), "{text}");
        assert_eq!(args.string("name"), Ok(Some(name.into())), "{text}");
    }
    assert!(parse(r#"["flew", "7"]"#).unwrap().int("height").is_err());
    let count = parse(r#"[7,"flew",100]"#).err().unwrap();
    assert_eq!(
        count,
        r#"expected 2 parameters ([height name]), got 3 ([7 "flew" 100])"#
    );
    let types = parse(r#"{"name": -12, "height": "fred"}"#).unwrap();
    assert!(types.int("height").is_err() && types.string("name").is_err());
    assert!(parse("7").is_err());
}

#[test]
fn a_missing_empty_or_null_argument_has_the_default() {
    let empty = Args::from_json(None, &["v"]).unwrap();
    for args in [empty, uri(""), uri("null"), rpc("null")] {
        assert_eq!(args.string("v"), Ok(None));
        assert_eq!(args.int("v"), Ok(None));
        assert_eq!(args.bool("v"), Ok(false));
        assert_eq!(args.bytes("v"), Ok(vec![]));
        assert!(args.tx_filter("v").unwrap().is_none());
        assert!(args.event_filter("v").unwrap().is_none());
    }
}

#[test]
fn integers_are_strings_except_bare_digits_in_a_url() {
    let wording = r#"invalid 64-bit integer encoding "5", expected string"#;
    assert_eq!(rpc("5").int("v"), Err(wording.into()));
    assert_eq!(rpc(r#""5""#).int("v"), Ok(Some(5)));
    let (max, min) = (i64::MAX.to_string(), i64::MIN.to_string());
    assert_eq!(uri(&max).int("v"), Ok(Some(i64::MAX)));
    assert_eq!(uri(&min).int("v"), Ok(Some(i64::MIN)));
    let over = "9223372036854775808";
    for args in [uri(over), rpc(&format!("{over:?}"))] {
        assert!(args.int("v").unwrap_err().contains(over));
    }
    for text in [
        "05", "+5", "1.5", "1e3", "-", " 5", "x", "true", r#""""#, r#""5 ""#,
        "0x05",
    ] {
        assert!(uri(text).int("v").is_err(), "{text}");
    }
}

#[test]
fn hex_is_for_strings_and_bytes_in_a_url() {
    assert_eq!(uri("0x616263").string("v"), Ok(Some("abc".into())));
    assert_eq!(uri("0X0aFF").bytes("v"), Ok(vec![10, 255]));
    assert_eq!(uri("0x").bytes("v"), Ok(vec![]));
    for text in ["0x1", "0xzz", "0x0é"] {
        assert!(uri(text).bytes("v").is_err(), "{text}");
        assert!(uri(text).string("v").is_err(), "{text}");
    }
    let wording = "got a hex string arg, but expected 'bool'";
    assert_eq!(uri("0x01").bool("v"), Err(wording.into()));
    assert!(uri("0x7b7d").tx_filter("v").is_err());
    assert!(uri("0x7b7d").event_filter("v").is_err());

    // A quoted URL value is raw bytes, a JSON-RPC value is base64.
    assert_eq!(uri(r#""AAEC""#).bytes("v"), Ok(b"AAEC".to_vec()));
    assert_eq!(rpc(r#""AAEC""#).bytes("v"), Ok(vec![0, 1, 2]));
    assert_eq!(rpc(r#""0x01""#).string("v"), Ok(Some("0x01".into())));
    for text in [r#""AA!C""#, r#""AAE""#, "5", "[0]"] {
        assert!(rpc(text).bytes("v").is_err(), "{text}");
    }
}

#[test]
fn filters_decode_every_field_and_check_types() {
    let text = r#"{"hash":"AB","min_height":"3","max_height":"9","events":[
        {"type":"t","attributes":[{"key":"k","eq":""},{"key":"j","json_string_eq":"x","exists":true},null]},
        null]}"#;
    let filter = rpc(text).tx_filter("v").unwrap().unwrap();
    assert_eq!(
        (&filter.hash[..], filter.min_height, filter.max_height),
        ("AB", 3, 9)
    );
    assert_eq!(filter.events.len(), 2);
    assert_eq!(
        (&filter.events[0].kind[..], &filter.events[1].kind[..]),
        ("t", "")
    );
    let [empty, json, null] = &filter.events[0].attributes[..] else {
        panic!("three")
    };
    // An empty value to compare with is not the same as none.
    assert_eq!(
        (&empty.eq, &empty.json_string_eq, empty.exists),
        (&Some("".into()), &None, false)
    );
    assert_eq!(
        (&json.eq, &json.json_string_eq, json.exists),
        (&None, &Some("x".into()), true)
    );
    assert_eq!((&null.key[..], &null.eq, null.exists), ("", &None, false));

    let text = r#"{"type":"t","phases":["tx"],"min_height":null,"max_height":"4","other":1}"#;
    let filter = uri(text).event_filter("v").unwrap().unwrap();
    let want = EventFilter {
        kind: "t".into(),
        phases: vec!["tx".into()],
        max_height: 4,
        ..EventFilter::default()
    };
    assert_eq!(filter, want);

    for bad in [
        "[]",
        r#""x""#,
        r#"{"min_height":3}"#,
        r#"{"phases":"tx"}"#,
        r#"{"type":7}"#,
        r#"{"attributes":{}}"#,
        r#"{"attributes":[{"key":1}]}"#,
        r#"{"attributes":[{"exists":"true"}]}"#,
    ] {
        assert!(rpc(bad).event_filter("v").is_err(), "{bad}");
    }
}
