use nibiru_node_types::{KvRead, MemStore};

use super::*;
use crate::{module_address, Account, FEE_COLLECTOR};

const A: [u8; 20] = [1; 20];
const B: [u8; 20] = [2; 20];

fn unibi(n: u64) -> Vec<Coin> {
    vec![Coin::new(DENOM_UNIBI, U256::from(n))]
}

fn wei(n: u64) -> U256 {
    U256::from(n)
}

#[test]
fn wei_carries_and_borrows_at_one_micronibi() {
    let (bank, mut s) = (NativeBank, MemStore::default());
    bank.add_wei(&mut s, &A, WEI_PER_UNIBI - wei(1)).unwrap();
    assert_eq!(bank.balance(&s, &A, DENOM_UNIBI).unwrap(), U256::ZERO);
    bank.add_wei(&mut s, &A, wei(2)).unwrap();
    assert_eq!(bank.balance(&s, &A, DENOM_UNIBI).unwrap(), wei(1));
    assert_eq!(bank.wei_balance(&s, &A).unwrap(), WEI_PER_UNIBI + wei(1));

    bank.sub_wei(&mut s, &A, wei(2)).unwrap();
    assert_eq!(bank.balance(&s, &A, DENOM_UNIBI).unwrap(), U256::ZERO);
    assert_eq!(bank.wei_balance(&s, &A).unwrap(), WEI_PER_UNIBI - wei(1));

    assert!(bank.sub_wei(&mut s, &A, WEI_PER_UNIBI).is_err());
    assert_eq!(
        take_wei_block_delta(&mut s).unwrap(),
        (false, WEI_PER_UNIBI - wei(1))
    );
    bank.sub_wei(&mut s, &A, WEI_PER_UNIBI - wei(1)).unwrap();
    assert_eq!(
        take_wei_block_delta(&mut s).unwrap(),
        (true, WEI_PER_UNIBI - wei(1))
    );
    assert!(s.0.is_empty(), "zero balances leave no records: {:?}", s.0);
}

#[test]
fn records_use_the_go_layout() {
    let mut s = MemStore::default();
    NativeBank.mint(&mut s, &A, &unibi(7)).unwrap();
    NativeBank.add_wei(&mut s, &A, wei(5)).unwrap();
    let get = |key: &[u8]| s.get(&[b"bank\x00\x01", key].concat()).unwrap();
    assert_eq!(get(b"\x00unibi").unwrap(), b"7");
    assert_eq!(
        get(&[b"\x02\x14", &A[..], b"unibi"].concat()).unwrap(),
        b"7"
    );
    assert_eq!(get(&[b"\x03unibi\x00\x14", &A[..]].concat()).unwrap(), [0]);
    let text = bech32_address(&A);
    assert!(text.starts_with("nibi1"));
    let rest = get(&[&[15], text.as_bytes(), &[0]].concat()).unwrap();
    assert_eq!((rest.len(), rest[31]), (32, 5));
}

#[test]
fn send_moves_coins_and_creates_the_recipient() {
    let (bank, mut s) = (NativeBank, MemStore::default());
    bank.mint(&mut s, &A, &unibi(10)).unwrap();
    let events = bank.send(&mut s, &A, &B, &unibi(4)).unwrap();
    let kinds: Vec<_> = events.iter().map(|e| e.kind.as_str()).collect();
    assert_eq!(
        kinds,
        [
            "coin_spent",
            "coin_received",
            "transfer",
            "wei_change",
            "message"
        ]
    );
    assert_eq!(bank.balance(&s, &A, DENOM_UNIBI).unwrap(), wei(6));
    assert_eq!(bank.balance(&s, &B, DENOM_UNIBI).unwrap(), wei(4));
    assert_eq!(bank.supply(&s, DENOM_UNIBI).unwrap(), wei(10));
    assert!(matches!(
        Accounts::get(&s, &B).unwrap(),
        Some(Account::Eth(_))
    ));

    let err = bank.send(&mut s, &A, &B, &unibi(7)).unwrap_err();
    assert!(
        matches!(
            err,
            Error::Abci {
                codespace: "sdk",
                code: 5,
                ..
            }
        ),
        "{err}"
    );
    // Self-sends must not create coins.
    bank.send(&mut s, &A, &A, &unibi(6)).unwrap();
    assert_eq!(bank.balance(&s, &A, DENOM_UNIBI).unwrap(), wei(6));
    bank.burn(&mut s, &A, &unibi(6)).unwrap();
    assert_eq!(bank.supply(&s, DENOM_UNIBI).unwrap(), wei(4));
}

#[test]
fn unsorted_duplicate_and_zero_coins_are_rejected() {
    let (bank, mut s) = (NativeBank, MemStore::default());
    let c = |d: &str, n: u64| Coin::new(d, wei(n));
    for bad in [
        vec![c("bbb", 1), c("aaa", 1)],
        vec![c("aaa", 1), c("aaa", 1)],
        vec![c("aaa", 0)],
        vec![c("a", 1)],
        vec![c("1aa", 1)],
    ] {
        let err = bank.send(&mut s, &A, &B, &bad).unwrap_err();
        assert!(
            matches!(err, Error::Abci { code: 10, .. }),
            "{bad:?}: {err}"
        );
    }
}

#[test]
fn module_accounts_are_created_once() {
    let mut s = MemStore::default();
    Accounts::create(&mut s, &A).unwrap();
    let addr = Accounts::ensure_module(&mut s, FEE_COLLECTOR, &[]).unwrap();
    assert_eq!(addr, module_address(FEE_COLLECTOR));
    let before = s.0.clone();
    Accounts::ensure_module(&mut s, FEE_COLLECTOR, &[]).unwrap();
    assert_eq!(s.0, before);
    let mut removed = s.clone();
    Accounts::remove(&mut removed, &addr).unwrap();
    assert_eq!(s.0.len() - removed.0.len(), 2, "the account and its number");
    assert_eq!(
        Accounts::get(&s, &addr)
            .unwrap()
            .unwrap()
            .base()
            .account_number,
        1
    );
}

/// The bank ignores vesting locks, so an account type that could carry them
/// must stop the transfer instead.
#[test]
fn unknown_account_types_are_errors() {
    use nibiru_node_types::KvWrite;
    let mut s = MemStore::default();
    NativeBank.mint(&mut s, &A, &unibi(5)).unwrap();
    // Any { type_url, value: empty }
    let url = b"/cosmos.vesting.v1beta1.DelayedVestingAccount";
    let record = [&[0x0A, url.len() as u8][..], url].concat();
    s.set(
        &nibiru_node_store::store_key("acc", &[&[1][..], &A].concat()),
        &record,
    )
    .unwrap();
    assert!(matches!(Accounts::get(&s, &A), Err(Error::Node(_))));
    assert!(NativeBank.send(&mut s, &A, &B, &unibi(1)).is_err());
}

/// Replays `testdata/bank.json`, which the Go bank keeper produced.
mod go_vectors {
    use std::collections::BTreeMap;

    use nibiru_node_store::store_key;
    use nibiru_node_types::GasMeter;
    use serde::Deserialize;

    use super::*;
    use crate::testutil::{self, apply, Changes, JsonEvent};
    use crate::{GasKv, TxGas};

    #[derive(Deserialize)]
    struct File {
        initial: Changes,
        steps: Vec<Step>,
    }

    #[derive(Deserialize)]
    struct JsonCoin {
        denom: String,
        amount: String,
    }

    #[derive(Deserialize)]
    #[serde(default)]
    #[derive(Default)]
    struct Step {
        op: String,
        from: String,
        to: String,
        wei: String,
        coins: Vec<JsonCoin>,
        codespace: String,
        code: u32,
        log: String,
        events: Vec<JsonEvent>,
        changes: Changes,
        delta: String,
        gas: u64,
    }

    fn delta(s: &MemStore) -> String {
        let (negative, size) = take_wei_block_delta(&mut s.clone()).unwrap();
        format!("{}{size}", if negative { "-" } else { "" })
    }

    fn persistent(s: &MemStore) -> BTreeMap<Vec<u8>, Vec<u8>> {
        let transient = store_key(TRANSIENT_STORE, b"");
        s.0.clone()
            .into_iter()
            .filter(|(k, _)| !k.starts_with(&transient))
            .collect()
    }

    #[test]
    fn matches_the_go_bank_keeper() {
        let file: File =
            serde_json::from_str(include_str!("../testdata/bank.json")).unwrap();
        let mut state = MemStore::default();
        apply(&mut state, &file.initial);
        let bank = NativeBank;
        for (i, step) in file.steps.iter().enumerate() {
            let (from, to) = (
                hex::decode(&step.from).unwrap(),
                hex::decode(&step.to).unwrap(),
            );
            let coins: Vec<Coin> = step
                .coins
                .iter()
                .map(|c| {
                    Coin::new(c.denom.clone(), c.amount.parse::<U256>().unwrap())
                })
                .collect();
            let wei = || step.wei.parse::<U256>().unwrap();
            let mut s = state.clone();
            let mut gas = TxGas::unbounded(0);
            let mut kv = GasKv::new(&mut s, &mut gas);
            let result = match step.op.as_str() {
                "add_wei" => bank.add_wei(&mut kv, &from, wei()),
                "sub_wei" => bank.sub_wei(&mut kv, &from, wei()),
                "send" => bank.send(&mut kv, &from, &to, &coins),
                "mint" => bank.mint(&mut kv, &from, &coins),
                "burn" => bank.burn(&mut kv, &from, &coins),
                op => panic!("{op}"),
            };
            let label = format!("step {i} {} {}", step.op, step.from);
            // The block delta costs gas too, by the length of its text.
            if step.op.ends_with("_wei") {
                assert_eq!(gas.used(), step.gas, "{label}: gas");
            }
            match result {
                Err(Error::Abci {
                    codespace,
                    code,
                    log,
                }) => {
                    let want =
                        (step.codespace.as_str(), step.code, step.log.as_str());
                    assert_eq!((codespace, code, log.as_str()), want, "{label}");
                    s = state.clone();
                }
                Err(e) => panic!("{label}: {e}"),
                Ok(events) => {
                    assert_eq!(
                        step.code, 0,
                        "{label}: Go failed with {}",
                        step.log
                    );
                    assert_eq!(
                        events,
                        testutil::events(&step.events),
                        "{label}"
                    );
                }
            }
            let mut want = state.clone();
            apply(&mut want, &step.changes);
            assert!(
                persistent(&s) == persistent(&want),
                "{label}: state differs"
            );
            assert_eq!(delta(&s), step.delta, "{label}");
            state = s;
        }
    }
}
