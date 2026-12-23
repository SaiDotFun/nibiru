use nibiru_node_fees::TxGas;
use nibiru_node_types::MemStore;

use super::*;

fn send(store: &mut MemStore, name: &str, msg: impl Message) -> (String, u32) {
    let msg = AnyMsg {
        type_url: format!("/cosmos.{name}"),
        value: msg.encode_to_vec(),
    };
    match run(store, &mut TxGas::unbounded(u64::MAX), &msg) {
        Ok(done) => {
            assert!(done.unwrap().gas_used > 0);
            (String::new(), 0)
        }
        Err(wasm::Error::Abci {
            codespace, code, ..
        }) => (codespace, code),
        Err(e) => panic!("{e}"),
    }
}

#[test]
fn only_governance_writes_parameters() {
    let gov = encode_address(&module_address("gov"));
    let mut store = MemStore::default();
    let entry = |denom: &str, enabled| bank::SendEnabled {
        denom: denom.into(),
        enabled,
    };
    let msg = bank::MsgSetSendEnabled {
        authority: gov.clone(),
        send_enabled: vec![entry("aaa", true), entry("bbb", false)],
        use_default_for: vec![],
    };
    let name = "bank.v1beta1.MsgSetSendEnabled";
    let ok = (String::new(), 0);
    assert_eq!(send(&mut store, name, msg.clone()), ok);
    let get =
        |store: &MemStore, denom| store.get(&send_enabled_key(denom)).unwrap();
    assert_eq!(get(&store, "aaa"), Some(vec![8, 1]));
    assert_eq!(get(&store, "bbb"), Some(vec![]));
    let back = bank::MsgSetSendEnabled {
        authority: gov.clone(),
        send_enabled: vec![],
        use_default_for: vec!["aaa".into()],
    };
    assert_eq!(send(&mut store, name, back), ok);
    assert_eq!(get(&store, "aaa"), None);
    let other = bank::MsgSetSendEnabled {
        authority: encode_address(&[1; 20]),
        ..msg
    };
    assert_eq!(send(&mut store, name, other), ("gov".into(), 13));
    assert_eq!(get(&store, "aaa"), None);

    let params = auth::Params {
        max_memo_characters: 1,
        tx_sig_limit: 2,
        tx_size_cost_per_byte: 3,
        sig_verify_cost_ed25519: 4,
        sig_verify_cost_secp256k1: 5,
    };
    let msg = auth::MsgUpdateParams {
        authority: gov,
        params: Some(params),
    };
    assert_eq!(send(&mut store, "auth.v1beta1.MsgUpdateParams", msg), ok);
    let record = store.get(&store_key("acc", &[0])).unwrap().unwrap();
    assert_eq!(record, [8, 1, 16, 2, 24, 3, 32, 4, 40, 5]);
}

#[test]
fn submitted_evidence_fails_as_in_go() {
    let equivocation = evidence::Equivocation {
        height: 1,
        time: Some(prost_types::Timestamp {
            seconds: 1,
            nanos: 0,
        }),
        power: 1,
        consensus_address: "a".into(),
    };
    let msg = evidence::MsgSubmitEvidence {
        submitter: encode_address(&[1; 20]),
        evidence: Some(prost_types::Any {
            type_url: "/cosmos.evidence.v1beta1.Equivocation".into(),
            value: equivocation.encode_to_vec(),
        }),
    };
    let name = "evidence.v1beta1.MsgSubmitEvidence";
    let mut store = MemStore::default();
    let panicked = ("undefined".into(), 111222);
    assert_eq!(send(&mut store, name, msg), panicked);
}
