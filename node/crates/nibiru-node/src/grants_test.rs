use nibiru_node_fees::{TxGas, U256};
use nibiru_node_types::MemStore;
use serde_json::{json, Value};

use super::*;

const ROLE: &str = "x/tokenfactory";
const CONTRACT: [u8; 32] = [7; 32];
const ALICE: [u8; 20] = [1; 20];
const BOB: [u8; 20] = [2; 20];

/// Go's `contractGrant` in `x/tokenfactory/keeper/contract.go`.
fn token_factory() -> Grant {
    let list = |denoms: &[&str]| denoms.iter().map(|d| d.to_string()).collect();
    Grant {
        module: "tokenfactory".into(),
        mint: list(&["tf/*"]),
        burn: list(&["tf/*"]),
        burn_from_any: list(&["tf/*"]),
        metadata: list(&["tf/*", "ibc/*"]),
        send_from_caller: true,
        ..Default::default()
    }
}

struct Chain(MemStore);

impl Chain {
    /// Alice, Bob, the contract and a module own 100 of two denoms each.
    fn new(grant: Option<Grant>) -> Self {
        let mut store = MemStore::default();
        let module = module_address("distribution");
        for address in [&ALICE[..], &BOB, &CONTRACT, &module] {
            Accounts::create(&mut store, address).unwrap();
            for denom in ["tf/a", "unibi"] {
                let coins = [Coin::new(denom, U256::from(100))];
                NativeBank.mint(&mut store, address, &coins).unwrap();
            }
        }
        if let Some(grant) = grant {
            store.set(&grant_key(ROLE), &grant.encode_to_vec()).unwrap();
        }
        Self(store)
    }

    /// Runs one message in a call that Alice signed, or that another contract
    /// made. Returns the codespace and code of a failure.
    fn run_as(
        &mut self,
        signer: Option<&[u8]>,
        msg: Value,
    ) -> Result<(), (String, u32)> {
        let caller = RoleCaller {
            contract: &CONTRACT,
            signer,
            from_module: false,
        };
        let msg = RawValue::from_string(msg.to_string()).unwrap();
        let mut store = self.0.clone();
        let gas = &mut TxGas::finite(1_000_000);
        match apply_grant(caller, &mut store, gas, &mut vec![], ROLE, &msg) {
            Ok(()) => {
                self.0 = store;
                Ok(())
            }
            Err(wasm::Error::Abci {
                codespace, code, ..
            }) => Err((codespace.to_string(), code)),
            Err(error) => panic!("{error}"),
        }
    }

    fn run(&mut self, msg: Value) -> Result<(), (String, u32)> {
        self.run_as(Some(&ALICE), msg)
    }

    fn balance(&self, address: &[u8], denom: &str) -> u64 {
        NativeBank.balance(&self.0, address, denom).unwrap().to()
    }

    fn supply(&self, denom: &str) -> u64 {
        NativeBank.supply(&self.0, denom).unwrap().to()
    }
}

fn unauthorized() -> Result<(), (String, u32)> {
    Err(("sdk".into(), 4))
}

fn mint(denom: &str, to: &[u8]) -> Value {
    let to = bech32_address(to);
    json!({ "mint": { "denom": denom, "amount": "5", "to": to } })
}

fn burn(denom: &str, from: &[u8]) -> Value {
    let from = bech32_address(from);
    json!({ "burn": { "denom": denom, "amount": "5", "from": from } })
}

fn send(kind: &str, from: Option<&[u8]>, to: &[u8]) -> Value {
    let amount = json!([{ "denom": "unibi", "amount": "5" }]);
    let mut body = json!({ "to": bech32_address(to), "amount": amount });
    if let Some(from) = from {
        body["from"] = bech32_address(from).into();
    }
    json!({ kind: body })
}

fn metadata(base: &str, name: &str) -> Value {
    json!({ "set_denom_metadata": { "metadata": {
        "base": base, "display": base, "name": name, "symbol": "A",
        "denom_units": [{ "denom": base, "exponent": 0 }],
    } } })
}

#[test]
fn a_role_without_a_grant_may_do_nothing() {
    let mut chain = Chain::new(None);
    for msg in [
        mint("tf/a", &BOB),
        burn("tf/a", &ALICE),
        burn("tf/a", &CONTRACT),
        send("send_from_module", None, &BOB),
        send("send_from_caller", Some(&ALICE), &BOB),
        metadata("tf/a", "A"),
        json!({ "as_module": { "msg": {} } }),
    ] {
        assert_eq!(chain.run(msg.clone()), unauthorized(), "{msg}");
    }
}

#[test]
fn only_granted_denoms_are_minted_and_only_to_users() {
    let mut chain = Chain::new(Some(token_factory()));
    let supply = chain.supply("tf/a");
    chain.run_as(None, mint("tf/a", &BOB)).unwrap();
    assert_eq!(chain.balance(&BOB, "tf/a"), 105);
    assert_eq!(chain.supply("tf/a"), supply + 5);
    assert_eq!(chain.run(mint("unibi", &BOB)), unauthorized());
    for module in ["tokenfactory", "gov", "distribution"] {
        let to = module_address(module);
        // Gov is refused as a module account, once it exists.
        Accounts::ensure_module(&mut chain.0, "gov", &[BURNER]).unwrap();
        assert_eq!(chain.run(mint("tf/a", &to)), unauthorized(), "{module}");
    }
    for amount in ["0", "-1", ""] {
        let mut msg = mint("tf/a", &BOB);
        msg["mint"]["amount"] = amount.into();
        assert_eq!(chain.run(msg), Err(("sdk".into(), 10)), "{amount:?}");
    }

    // A module that may not mint.
    let grant = Grant {
        module: "distribution".into(),
        ..token_factory()
    };
    let mut chain = Chain::new(Some(grant));
    assert_eq!(chain.run(mint("tf/a", &BOB)), unauthorized());
}

#[test]
fn burn_takes_granted_denoms_and_the_signers_own_coins() {
    let mut chain = Chain::new(Some(token_factory()));
    let supply = chain.supply("tf/a");
    // From the contract itself, named or not, and from any account.
    chain.run_as(None, burn("tf/a", &CONTRACT)).unwrap();
    let own = json!({ "burn": { "denom": "tf/a", "amount": "5" } });
    chain.run_as(None, own).unwrap();
    chain.run_as(None, burn("tf/a", &BOB)).unwrap();
    assert_eq!(chain.balance(&CONTRACT, "tf/a"), 90);
    assert_eq!(chain.balance(&BOB, "tf/a"), 95);
    assert_eq!(chain.supply("tf/a"), supply - 15);

    // Other denoms only from the account that signed this very call.
    chain.run(burn("unibi", &ALICE)).unwrap();
    assert_eq!(chain.balance(&ALICE, "unibi"), 95);
    assert_eq!(chain.run(burn("unibi", &BOB)), unauthorized());
    assert_eq!(chain.run(burn("unibi", &CONTRACT)), unauthorized());
    assert_eq!(chain.run_as(None, burn("unibi", &ALICE)), unauthorized());
    let module = module_address("distribution");
    assert_eq!(chain.run(burn("tf/a", &module)), unauthorized());

    // `burn` covers only the contract's own coins.
    let grant = Grant {
        burn_from_any: vec![],
        send_from_caller: false,
        ..token_factory()
    };
    let mut chain = Chain::new(Some(grant));
    chain.run(burn("tf/a", &CONTRACT)).unwrap();
    assert_eq!(chain.run(burn("tf/a", &ALICE)), unauthorized());
}

#[test]
fn a_caller_pays_only_if_it_signed_the_call() {
    let mut chain = Chain::new(Some(token_factory()));
    let pay = send("send_from_caller", Some(&ALICE), &BOB);
    chain.run(pay.clone()).unwrap();
    assert_eq!(chain.balance(&ALICE, "unibi"), 95);
    assert_eq!(chain.balance(&BOB, "unibi"), 105);
    assert_eq!(chain.run_as(Some(&BOB), pay.clone()), unauthorized());
    assert_eq!(chain.run_as(None, pay.clone()), unauthorized());
    // The token factory's grant leaves its module account alone.
    let module = send("send_from_module", None, &BOB);
    assert_eq!(chain.run(module), unauthorized());
}

#[test]
fn a_role_spends_its_module_account_only_with_a_grant() {
    let grant = |module: &str| Grant {
        module: module.into(),
        send_from_module: true,
        ..Default::default()
    };
    let mut chain = Chain::new(Some(grant("distribution")));
    let pay = send("send_from_module", None, &BOB);
    chain.run_as(None, pay.clone()).unwrap();
    assert_eq!(chain.balance(&BOB, "unibi"), 105);
    let blocked = send("send_from_module", None, &module_address("evm"));
    assert_eq!(chain.run(blocked), unauthorized());
    let caller = send("send_from_caller", Some(&ALICE), &BOB);
    assert_eq!(chain.run(caller), unauthorized());
    let mut chain = Chain::new(Some(grant("no_such_module")));
    assert_eq!(chain.run(pay), unauthorized());
}

#[test]
fn metadata_is_set_only_for_granted_denoms() {
    let mut chain = Chain::new(Some(token_factory()));
    for base in ["tf/a", "ibc/B"] {
        chain.run_as(None, metadata(base, "A")).unwrap();
        let key = store_key("bank", &[&[1], base.as_bytes()].concat());
        assert!(chain.0.get(&key).unwrap().is_some());
    }
    assert_eq!(chain.run(metadata("unibi", "A")), unauthorized());
    let blank = chain.run(metadata("tf/a", " "));
    assert_eq!(blank, Err(("wasm".into(), 14)));
}

#[test]
fn every_other_message_is_unknown() {
    let mut chain = Chain::new(Some(token_factory()));
    let mut both = mint("tf/a", &BOB);
    both["burn"] = burn("tf/a", &BOB)["burn"].clone();
    let mut more = mint("tf/a", &BOB);
    more["mint"]["memo"] = "x".into();
    for msg in [
        both,
        more,
        json!({}),
        json!({ "unknown": {} }),
        json!("mint"),
    ] {
        let error = chain.run(msg.clone());
        assert_eq!(error, Err(("wasm".into(), 20)), "{msg}");
    }
}
