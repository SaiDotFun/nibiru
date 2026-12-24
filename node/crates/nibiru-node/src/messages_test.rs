//! Messages of all modules but bank transfers, Wasm and the EVM, with the
//! codespace and code that Go gives them. `testdata/messages/main.go` wrote the answers.

use base64::{engine::general_purpose::STANDARD, Engine};
use nibiru_node_types::AnyMsg;
use nibiru_node_wasm_host as wasm;
use prost::encoding::bytes;

use crate::messages::validate;

/// A transaction with one message and nothing else.
fn transaction(msg: &AnyMsg) -> Vec<u8> {
    let field = |number, value: &[u8], out: &mut Vec<u8>| {
        bytes::encode(number, &value.to_vec(), out)
    };
    let (mut any, mut body, mut tx) = (vec![], vec![], vec![]);
    field(1, msg.type_url.as_bytes(), &mut any);
    field(2, &msg.value, &mut any);
    field(1, &any, &mut body);
    field(1, &body, &mut tx);
    field(2, &[], &mut tx);
    tx
}

pub(crate) fn check(msg: &AnyMsg) -> (String, u32) {
    if let Err(e) = nibiru_node_tx::decode(&transaction(msg)) {
        return (e.codespace.into(), e.code);
    }
    match validate(msg) {
        Ok(_) => (String::new(), 0),
        Err(wasm::Error::Abci {
            codespace, code, ..
        }) => (codespace, code),
        Err(e) => (e.to_string(), 0),
    }
}

#[test]
fn messages_are_refused_with_the_codes_of_go() {
    let cases: Vec<(String, String, String, u32)> =
        serde_json::from_str(include_str!("../testdata/messages.json")).unwrap();
    assert_eq!(cases.len(), 1286);
    let mut wrong = vec![];
    for (type_url, value, codespace, code) in cases {
        let value = STANDARD.decode(value).unwrap();
        let msg = AnyMsg { type_url, value };
        let got = check(&msg);
        if got != (codespace.clone(), code) {
            let text = String::from_utf8_lossy(&msg.value).into_owned();
            wrong.push(format!(
                "{} {text:?}: Go {codespace} {code}, here {got:?}",
                msg.type_url
            ));
        }
    }
    assert!(wrong.is_empty(), "{}:\n{}", wrong.len(), wrong.join("\n"));
}
