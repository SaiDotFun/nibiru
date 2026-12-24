use super::*;

fn raw(json: &str) -> Box<RawValue> {
    RawValue::from_string(json.into()).unwrap()
}

#[test]
fn reads_single_calls_batches_and_notifications() {
    let body = br#" {"jsonrpc":"2.0","id":"a","method":"m","params":[1, 2]}"#;
    let Ok(Request::Single(call)) = Request::parse(body, 2) else {
        panic!()
    };
    assert_eq!(call.id.unwrap().get(), r#""a""#);
    assert_eq!(call.method, "m");
    assert_eq!(call.params.unwrap().get(), "[1, 2]");

    let body = br#"[{"id":1,"method":"m"},{"id":null,"method":"n"}]"#;
    let Ok(Request::Batch(calls)) = Request::parse(body, 2) else {
        panic!()
    };
    assert!(calls[0].id.is_some() && calls[1].id.is_none());

    let too_many = Request::parse(b"[{},{},{}]", 2).unwrap_err();
    assert_eq!(too_many, BadRequest::BatchTooLong);
    for bad in ["", "{", "[1]", "7", "[{}"] {
        let result = Request::parse(bad.as_bytes(), 2);
        assert!(matches!(result, Err(BadRequest::Json(_))), "{bad}");
    }
}

#[test]
fn writes_replies_as_go_does() {
    let id = raw("7");
    assert_eq!(
        reply(Some(&id), Ok(&raw(r#"{"log":"a<b"}"#))),
        r#"{"jsonrpc":"2.0","id":7,"result":{"log":"a\u003cb"}}"#
    );
    assert_eq!(
        reply(Some(&id), Err(&RpcError::method_not_found())),
        concat!(
            r#"{"jsonrpc":"2.0","id":7,"#,
            r#""error":{"code":-32601,"message":"Method not found"}}"#
        )
    );
    assert_eq!(
        reply(None, Err(&RpcError::parse("why"))),
        concat!(
            r#"{"jsonrpc":"2.0","error":{"code":-32700,"#,
            r#""message":"Parse error. Invalid JSON","data":"why"}}"#
        )
    );
}
