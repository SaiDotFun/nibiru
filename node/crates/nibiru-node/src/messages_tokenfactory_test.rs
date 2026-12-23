use nibiru_node_fees::{Account, Accounts};
use nibiru_node_types::MemStore;
use serde_json::{json, Value};

use super::*;

const ALICE: [u8; 20] = [1; 20];
const BOB: [u8; 20] = [2; 20];

fn call(name: &str, msg: impl Message) -> Call {
    let msg = AnyMsg {
        type_url: format!("/nibiru.tokenfactory.v1.{name}"),
        value: msg.encode_to_vec(),
    };
    parse(&msg).unwrap().unwrap()
}

fn denom() -> String {
    format!("tf/{}/sub", bech32_address(&ALICE))
}

#[test]
fn a_message_becomes_the_call_that_go_makes() {
    let (alice, bob) = (bech32_address(&ALICE), bech32_address(&BOB));
    let denom = denom();
    let coin = Some(ProtoCoin {
        denom: denom.clone(),
        amount: "007".into(),
    });
    let c = call(
        "MsgMint",
        proto::MsgMint {
            sender: alice.clone(),
            coin: coin.clone(),
            mint_to: String::new(),
        },
    );
    let json = format!(
        r#"{{"mint":{{"amount":"7","denom":"{denom}","mint_to":"{alice}"}}}}"#
    );
    assert_eq!(c.json, json);
    let event = c.event.unwrap();
    assert_eq!(event.kind, "nibiru.tokenfactory.v1.EventMint");
    let coin_json = format!(r#"{{"denom":"{denom}","amount":"7"}}"#);
    assert_eq!(event.attributes[1], ("coin".into(), coin_json));

    // Go refuses a module account before it calls the contract.
    let c = call(
        "MsgBurn",
        proto::MsgBurn {
            sender: alice.clone(),
            coin,
            burn_from: bech32_address(&module_address("gov")),
        },
    );
    assert!(c.refusal.unwrap().to_string().contains("blocked address"));

    // The name of a denom has the creator in lower case.
    let c = call(
        "MsgCreateDenom",
        proto::MsgCreateDenom {
            sender: alice.to_uppercase(),
            subdenom: "sub".into(),
        },
    );
    assert_eq!(c.json, r#"{"create_denom":{"subdenom":"sub"}}"#);
    assert_eq!(c.data[2..], *denom.as_bytes());

    let params = proto::ModuleParams {
        denom_creation_gas_consume: 5,
    };
    let c = call(
        "MsgUpdateModuleParams",
        proto::MsgUpdateModuleParams {
            authority: bob,
            params: Some(params),
        },
    );
    let json =
        r#"{"update_params":{"params":{"denom_creation_gas_consume":"5"}}}"#;
    assert_eq!(c.json, json);
    let refusal = c.refusal.unwrap().to_string();
    assert!(refusal.contains("invalid authority"), "{refusal}");
}

#[test]
fn metadata_has_its_empty_fields_only_in_the_event() {
    let unit = |denom: &str, exponent| bank::DenomUnit {
        denom: denom.into(),
        exponent,
        aliases: vec![],
    };
    let c = call(
        "MsgSetDenomMetadata",
        proto::MsgSetDenomMetadata {
            sender: bech32_address(&ALICE),
            metadata: Some(bank::Metadata {
                denom_units: vec![unit("abc", 0), unit("ABC", 6)],
                base: "abc".into(),
                display: "ABC".into(),
                name: "a&b".into(),
                symbol: "S".into(),
                ..Default::default()
            }),
        },
    );
    let json = r#"{"set_denom_metadata":{"metadata":{"denom_units":[{"denom":"abc"},{"denom":"ABC","exponent":6}],"base":"abc","display":"ABC","name":"a\u0026b","symbol":"S"}}}"#;
    assert_eq!(c.json, json);
    let json = r#"{"description":"","denom_units":[{"denom":"abc","exponent":0,"aliases":[]},{"denom":"ABC","exponent":6,"aliases":[]}],"base":"abc","display":"ABC","name":"a\u0026b","symbol":"S","uri":"","uri_hash":""}"#;
    assert_eq!(c.event.unwrap().attributes[2].1, json);
}

fn state() -> MemStore {
    let mut state = MemStore::default();
    for address in [&ALICE, &BOB] {
        Accounts::create(&mut state, address).unwrap();
    }
    state
}

fn apply_as(
    signer: &[u8],
    state: &mut MemStore,
    msg: Value,
) -> wasm::Result<Vec<String>> {
    let msg = RawValue::from_string(msg.to_string()).unwrap();
    let gas = &mut TxGas::unbounded(u64::MAX);
    let mut events = vec![];
    apply_bank_message(signer, state, gas, &mut events, &msg)?;
    Ok(events.into_iter().map(|event| event.kind).collect())
}

#[test]
fn the_contract_mints_and_burns_only_what_go_allows() {
    let mut state = state();
    let mint = |denom: &str, to: &[u8]| {
        json!({ "mint": {
            "denom": denom, "amount": "10", "to": bech32_address(to),
        } })
    };
    let burn = |denom: &str, from: &[u8]| {
        json!({ "burn": {
            "denom": denom, "amount": "4", "from": bech32_address(from),
        } })
    };
    let tf = denom();
    let kinds = apply_as(&ALICE, &mut state, mint(&tf, &BOB)).unwrap();
    assert_eq!(
        kinds,
        [
            "coin_received",
            "coinbase",
            "coin_spent",
            "coin_received",
            "transfer",
            "message"
        ]
    );
    // The first token of a chain creates the module's account, as in Go.
    let account = Accounts::get(&state, &module_address(MODULE)).unwrap();
    let Some(Account::Module(module)) = account else {
        panic!("{account:?}");
    };
    assert_eq!(module.name, MODULE);
    assert_eq!(module.permissions, ["minter", "burner"]);
    assert_eq!(module.base_account.unwrap().account_number, 2);
    apply_as(&ALICE, &mut state, burn(&tf, &BOB)).unwrap();
    let amount = |state: &MemStore, denom: &str| {
        NativeBank.balance(state, &BOB, denom).unwrap()
    };
    assert_eq!(amount(&state, &tf), U256::from(6));
    assert_eq!(NativeBank.supply(&state, &tf).unwrap(), U256::from(6));

    let gov = module_address("gov");
    for msg in [mint("unibi", &BOB), mint(&tf, &gov), burn(&tf, &gov)] {
        assert!(apply_as(&ALICE, &mut state, msg).is_err());
    }

    // Other coins burn only from the signer.
    let coins = [Coin::new("unibi", U256::from(9))];
    NativeBank.mint(&mut state, &BOB, &coins).unwrap();
    let error = apply_as(&ALICE, &mut state, burn("unibi", &BOB));
    assert!(error.unwrap_err().to_string().contains("denom format"));
    apply_as(&BOB, &mut state, burn("unibi", &BOB)).unwrap();
    assert_eq!(amount(&state, "unibi"), U256::from(5));

    let set = json!({ "set_denom_metadata": { "metadata": { "base": tf } } });
    apply_as(&ALICE, &mut state, set).unwrap();
    let key = store_key("bank", &[&[1], tf.as_bytes()].concat());
    let record = state.get(&key).unwrap().unwrap();
    assert_eq!(bank::Metadata::decode(&record[..]).unwrap().base, tf);
}
